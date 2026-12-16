package s3fs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

func TestBackendStreamingSeekListAndPrefixIsolation(t *testing.T) {
	api := newFakeAPI()
	api.put("tenant/dir/file.txt", []byte("hello-range-world"), "text/plain")
	api.put("tenant/root.txt", []byte("root"), "text/plain")
	api.put("other/private.txt", []byte("private"), "text/plain")
	b := newBackend(api, "bucket", "tenant/", vfs.BackendOptions{FileMode: 0o640, DirMode: 0o750})

	entries, err := b.ReadDir(context.Background(), ".")
	if err != nil {
		t.Fatalf("读取根目录: %v", err)
	}
	if len(entries) != 2 || !hasEntry(entries, "dir", true) || !hasEntry(entries, "root.txt", false) {
		t.Fatalf("根目录列表错误: %#v", entries)
	}
	reader, err := b.Open(context.Background(), "dir/file.txt")
	if err != nil {
		t.Fatalf("打开对象: %v", err)
	}
	if _, err := reader.Seek(6, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("读取 Seeker: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("关闭读取器: %v", err)
	}
	if string(got) != "range-world" {
		t.Fatalf("Seek 后内容 = %q", got)
	}

	writer, err := b.OpenWriter(context.Background(), "dir/stream.bin", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatalf("创建流式写入器: %v", err)
	}
	if _, err := writer.Write([]byte("streaming-")); err != nil {
		t.Fatalf("写入第一段: %v", err)
	}
	if _, exists := api.get("tenant/dir/stream.bin"); exists {
		t.Fatal("PutObject 完成前不应发布半成品对象")
	}
	if _, err := writer.Write([]byte("writer")); err != nil {
		t.Fatalf("写入第二段: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("完成流式写入: %v", err)
	}
	object, exists := api.get("tenant/dir/stream.bin")
	if !exists || string(object.data) != "streaming-writer" {
		t.Fatalf("流式对象内容错误: exists=%v data=%q", exists, object.data)
	}
	if _, exists := api.get("other/private.txt"); !exists {
		t.Fatal("prefix 外对象不应被修改")
	}
}

func TestPublishNoReplaceCleanupFailureKeepsPublishedObject(t *testing.T) {
	api := newFakeAPI()
	api.put("tenant/stage.bin", []byte("published-data"), "application/octet-stream")
	api.failRemove("tenant/stage.bin", errors.New("simulated cleanup failure"))
	b := newBackend(api, "bucket", "tenant/", vfs.BackendOptions{})
	const token = "test-publication"
	ctx := vfs.WithPublicationReceipt(context.Background(), token, nil)
	if err := b.PublishNoReplace(ctx, "stage.bin", "target.bin"); err != nil {
		t.Fatalf("已发布对象不能因暂存清理失败而报错: %v", err)
	}
	object, ok := api.get("tenant/target.bin")
	if !ok || string(object.data) != "published-data" {
		t.Fatalf("发布目标不存在或内容错误: ok=%v data=%q", ok, object.data)
	}
	info, err := b.Stat(context.Background(), "target.bin")
	if err != nil || info.PublicationID != token {
		t.Fatalf("目标发布凭证未保留: %v", err)
	}
}

func TestBackendDirectoryMarkerRemoveAndRename(t *testing.T) {
	api := newFakeAPI()
	b := newBackend(api, "bucket", "tenant/", vfs.BackendOptions{})
	ctx := context.Background()

	if err := b.Mkdir(ctx, "empty"); err != nil {
		t.Fatalf("创建空目录: %v", err)
	}
	info, err := b.Stat(ctx, "empty")
	if err != nil || !info.IsDir {
		t.Fatalf("目录标记 Stat: info=%#v err=%v", info, err)
	}
	if err := b.Mkdir(ctx, "dir"); err != nil {
		t.Fatalf("创建目录: %v", err)
	}
	w, err := b.OpenWriter(ctx, "dir/item.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatalf("创建子文件: %v", err)
	}
	if _, err := w.Write([]byte("rename-me")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Remove(ctx, "dir"); !errs.IsCode(err, errs.CodeConflict) {
		t.Fatalf("非空目录删除必须冲突: %v", err)
	}
	if err := b.Rename(ctx, "dir", "moved"); err != nil {
		t.Fatalf("目录重命名: %v", err)
	}
	if _, err := b.Stat(ctx, "dir"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("旧目录仍存在: %v", err)
	}
	moved, err := b.Open(ctx, "moved/item.txt")
	if err != nil {
		t.Fatalf("打开移动后文件: %v", err)
	}
	data, err := io.ReadAll(moved)
	_ = moved.Close()
	if err != nil || string(data) != "rename-me" {
		t.Fatalf("移动后内容错误: %q %v", data, err)
	}
	if err := b.RemoveAll(ctx, "moved"); err != nil {
		t.Fatalf("递归删除目录: %v", err)
	}
	if _, err := b.Stat(ctx, "moved"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("递归删除后仍可见: %v", err)
	}
}

func TestBackendRejectsPathEscape(t *testing.T) {
	api := newFakeAPI()
	b := newBackend(api, "bucket", "tenant/", vfs.BackendOptions{})
	for _, name := range []string{"../outside", "/absolute", "a/../b", "a//b", `a\b`, "dir/"} {
		if _, err := b.Stat(context.Background(), name); !errs.IsCode(err, errs.CodePathEscape) {
			t.Fatalf("路径 %q 必须拒绝，得到 %v", name, err)
		}
	}
	if err := b.Chown(context.Background(), "file.txt", 1000, 1000); !errs.IsCode(err, errs.CodeNotSupported) {
		t.Fatalf("Chown 必须明确返回不支持: %v", err)
	}
	if caps := b.Capabilities(); caps.Chown || caps.RandomWrite || caps.Rename {
		t.Fatalf("S3 能力声明错误: %#v", caps)
	}
}

func TestDecodeConfigRequiresEncryptedRefs(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	const storageID = uint(42)
	accessRef := fmt.Sprintf("storage.%d.%s", storageID, "access_key")
	secretRef := fmt.Sprintf("storage.%d.%s", storageID, "secret_key")
	sessionRef := fmt.Sprintf("storage.%d.%s", storageID, "session_token")
	if err := app.Settings.SetSecret(ctx, accessRef, "access-value"); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.SetSecret(ctx, secretRef, "secret-value"); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.SetSecret(ctx, sessionRef, "session-value"); err != nil {
		t.Fatal(err)
	}
	raw := store.MustJSON(map[string]any{
		"endpoint": "s3.example.com", "bucket": "files", "region": "cn-east-1",
		"prefix": "team/data", "use_ssl": true,
		"access_key_ref": accessRef, "secret_key_ref": secretRef,
		"session_token_ref": sessionRef,
	})
	cfg, err := decodeConfig(raw, app.Settings, storageID)
	if err != nil {
		t.Fatalf("解码有效密文配置: %v", err)
	}
	if cfg.accessKey != "access-value" || cfg.secretKey != "secret-value" || cfg.sessionToken != "session-value" {
		t.Fatalf("密文解析错误: %#v", cfg)
	}
	if cfg.prefix != "team/data/" || !cfg.useSSL {
		t.Fatalf("普通配置解析错误: %#v", cfg)
	}

	plaintext := store.MustJSON(map[string]any{
		"endpoint": "s3.example.com", "bucket": "files",
		"secret_key":     "must-not-be-stored",
		"access_key_ref": accessRef, "secret_key_ref": secretRef,
	})
	if _, err := decodeConfig(plaintext, app.Settings, storageID); err == nil {
		t.Fatal("必须拒绝明文 secret_key 字段")
	}
	if err := app.Settings.Set(ctx, secretRef, "plain"); err != nil {
		t.Fatal(err)
	}
	nonsecret := store.MustJSON(map[string]any{
		"endpoint": "s3.example.com", "bucket": "files",
		"access_key_ref": accessRef, "secret_key_ref": secretRef,
	})
	if _, err := decodeConfig(nonsecret, app.Settings, storageID); err == nil {
		t.Fatal("必须拒绝非 AES-GCM 引用")
	}
}

func TestModuleRegistersFactory(t *testing.T) {
	app := coretest.New(t)
	if err := New().Init(app); err != nil {
		t.Fatalf("初始化 S3 模块: %v", err)
	}
	found := false
	for _, typ := range app.VFS.BackendTypes() {
		if typ == store.StorageS3 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("未注册 S3 工厂: %v", app.VFS.BackendTypes())
	}
}

type fakeObject struct {
	data        []byte
	modified    time.Time
	contentType string
	metadata    http.Header
}

type fakeAPI struct {
	lock         chan struct{}
	objects      map[string]fakeObject
	removeErrors map[string]error
}

func newFakeAPI() *fakeAPI {
	f := &fakeAPI{lock: make(chan struct{}, 1), objects: map[string]fakeObject{}, removeErrors: map[string]error{}}
	f.lock <- struct{}{}
	return f
}

func (f *fakeAPI) failRemove(key string, err error) {
	f.guard()
	defer f.release()
	f.removeErrors[key] = err
}

func (f *fakeAPI) guard() {
	<-f.lock
}

func (f *fakeAPI) release() {
	f.lock <- struct{}{}
}

func (f *fakeAPI) put(key string, data []byte, contentType string) {
	f.putWithMetadata(key, data, contentType, nil)
}

func (f *fakeAPI) putWithMetadata(key string, data []byte, contentType string, metadata http.Header) {
	f.guard()
	defer f.release()
	f.objects[key] = fakeObject{
		data: append([]byte(nil), data...), modified: time.Unix(1700000000, 0).UTC(),
		contentType: contentType, metadata: metadata,
	}
}

func (f *fakeAPI) get(key string) (fakeObject, bool) {
	f.guard()
	defer f.release()
	obj, ok := f.objects[key]
	obj.data = append([]byte(nil), obj.data...)
	return obj, ok
}

func (f *fakeAPI) StatObject(_ context.Context, _ string, object string, _ minio.StatObjectOptions) (minio.ObjectInfo, error) {
	f.guard()
	defer f.release()
	obj, ok := f.objects[object]
	if !ok {
		return minio.ObjectInfo{}, minio.ErrorResponse{StatusCode: http.StatusNotFound, Code: minio.NoSuchKey}
	}
	return minio.ObjectInfo{
		Key: object, Size: int64(len(obj.data)), LastModified: obj.modified, ContentType: obj.contentType, Metadata: obj.metadata,
	}, nil
}

func (f *fakeAPI) ListObjects(ctx context.Context, _ string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	out := make(chan minio.ObjectInfo)
	go func() {
		defer close(out)
		f.guard()
		keys := make([]string, 0, len(f.objects))
		for key := range f.objects {
			if strings.HasPrefix(key, opts.Prefix) {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		objects := make([]minio.ObjectInfo, 0, len(keys))
		for _, key := range keys {
			obj := f.objects[key]
			objects = append(objects, minio.ObjectInfo{
				Key: key, Size: int64(len(obj.data)), LastModified: obj.modified, ContentType: obj.contentType,
			})
		}
		f.release()
		for _, object := range objects {
			select {
			case out <- object:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func (f *fakeAPI) OpenObject(_ context.Context, _ string, object string, _ minio.GetObjectOptions) (io.ReadSeekCloser, error) {
	obj, ok := f.get(object)
	if !ok {
		return nil, minio.ErrorResponse{StatusCode: http.StatusNotFound, Code: minio.NoSuchKey}
	}
	return &readSeekNopCloser{Reader: bytes.NewReader(obj.data)}, nil
}

func (f *fakeAPI) PutObject(_ context.Context, _ string, object string, reader io.Reader, size int64, opts minio.PutObjectOptions) (minio.UploadInfo, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return minio.UploadInfo{}, err
	}
	if size >= 0 && int64(len(data)) != size {
		return minio.UploadInfo{}, errors.New("size mismatch")
	}
	metadata := make(http.Header)
	for key, value := range opts.UserMetadata {
		metadata.Set("X-Amz-Meta-"+key, value)
	}
	f.putWithMetadata(object, data, opts.ContentType, metadata)
	return minio.UploadInfo{Bucket: "bucket", Key: object, Size: int64(len(data))}, nil
}

func (f *fakeAPI) RemoveObject(_ context.Context, _ string, object string, _ minio.RemoveObjectOptions) error {
	f.guard()
	defer f.release()
	if err := f.removeErrors[object]; err != nil {
		return err
	}
	delete(f.objects, object)
	return nil
}

func (f *fakeAPI) ComposeObject(_ context.Context, dst minio.CopyDestOptions, src ...minio.CopySrcOptions) (minio.UploadInfo, error) {
	if len(src) != 1 {
		return minio.UploadInfo{}, errors.New("fake backend expects one source")
	}
	obj, ok := f.get(src[0].Object)
	if !ok {
		return minio.UploadInfo{}, minio.ErrorResponse{StatusCode: http.StatusNotFound, Code: minio.NoSuchKey}
	}
	f.put(dst.Object, obj.data, obj.contentType)
	return minio.UploadInfo{Bucket: dst.Bucket, Key: dst.Object, Size: int64(len(obj.data))}, nil
}

type readSeekNopCloser struct {
	*bytes.Reader
}

func (readSeekNopCloser) Close() error { return nil }

func hasEntry(entries []vfs.FileInfo, name string, dir bool) bool {
	for _, entry := range entries {
		if entry.Name == name && entry.IsDir == dir {
			return true
		}
	}
	return false
}
