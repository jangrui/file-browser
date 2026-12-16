package s3fs

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// TestRealEndpoint 需要显式设置 FB_TEST_S3_ENABLED=1。脚本负责创建和清理临时服务、
// 随机 bucket 与凭据，测试本身只访问随机 bucket 内的随机 prefix。
func TestRealEndpoint(t *testing.T) {
	if os.Getenv("FB_TEST_S3_ENABLED") != "1" {
		t.Skip("未设置 FB_TEST_S3_ENABLED=1，跳过真实 S3 端点测试")
	}
	endpoint := requiredEnv(t, "FB_TEST_S3_ENDPOINT")
	accessKey := requiredEnv(t, "FB_TEST_S3_ACCESS_KEY")
	secretKey := requiredEnv(t, "FB_TEST_S3_SECRET_KEY")
	bucket := requiredEnv(t, "FB_TEST_S3_BUCKET")
	region := strings.TrimSpace(os.Getenv("FB_TEST_S3_REGION"))
	useSSL, err := strconv.ParseBool(defaultString(os.Getenv("FB_TEST_S3_USE_SSL"), "false"))
	if err != nil {
		t.Fatalf("FB_TEST_S3_USE_SSL 无效: %v", err)
	}
	nonce := strings.ToLower(hex.EncodeToString(randomBytes(t, 8)))
	prefix := "tenant/" + nonce
	foreignPrefix := "foreign/" + nonce

	client, err := minio.New(endpoint, &minio.Options{
		Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Secure: useSSL, Region: region,
	})
	if err != nil {
		t.Fatalf("创建管理客户端: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: region}); err != nil {
		if resp := minio.ToErrorResponse(err); resp.Code != "BucketAlreadyOwnedByYou" && resp.Code != "BucketAlreadyExists" {
			t.Fatalf("创建临时 bucket: %v", err)
		}
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cleanupCancel()
		cleanupPrefix(t, cleanupCtx, client, bucket, prefix+"/")
		cleanupPrefix(t, cleanupCtx, client, bucket, foreignPrefix+"/")
	})

	backend, err := OpenEndpoint(EndpointConfig{
		Endpoint: endpoint, Bucket: bucket, Region: region, Prefix: prefix,
		UseSSL: useSSL, AccessKey: accessKey, SecretKey: secretKey,
	}, vfs.BackendOptions{FileMode: 0o640, DirMode: 0o750})
	if err != nil {
		t.Fatalf("创建真实端点后端: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })

	if err := backend.MkdirAll(ctx, "data/nested"); err != nil {
		t.Fatalf("创建目录: %v", err)
	}
	if err := backend.Mkdir(ctx, "empty"); err != nil {
		t.Fatalf("创建空目录标记: %v", err)
	}
	payload := randomBytes(t, 9<<20)
	payloadHash := sha256.Sum256(payload)
	writer, err := backend.OpenWriter(ctx, "data/nested/payload.bin", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatalf("打开流式写入器: %v", err)
	}
	for off := 0; off < len(payload); {
		end := off + 256<<10
		if end > len(payload) {
			end = len(payload)
		}
		if _, err := writer.Write(payload[off:end]); err != nil {
			t.Fatalf("流式写入偏移 %d: %v", off, err)
		}
		off = end
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("完成流式写入: %v", err)
	}
	assertDownloadHash(t, ctx, backend, "data/nested/payload.bin", payloadHash)

	reader, err := backend.Open(ctx, "data/nested/payload.bin")
	if err != nil {
		t.Fatalf("打开对象: %v", err)
	}
	seekOffset := int64(3<<20 + 123)
	if pos, err := reader.Seek(seekOffset, io.SeekStart); err != nil || pos != seekOffset {
		t.Fatalf("Seek 到 %d: pos=%d err=%v", seekOffset, pos, err)
	}
	seekChunk := make([]byte, 1024*1024+37)
	if _, err := io.ReadFull(reader, seekChunk); err != nil {
		t.Fatalf("Seek 后读取: %v", err)
	}
	if !bytes.Equal(seekChunk, payload[seekOffset:seekOffset+int64(len(seekChunk))]) {
		t.Fatal("Seek 后读取内容与原始数据不一致")
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("关闭对象: %v", err)
	}

	info, err := backend.Stat(ctx, "data/nested/payload.bin")
	if err != nil {
		t.Fatalf("Stat 大对象: %v", err)
	}
	if info.Size != int64(len(payload)) || info.IsDir {
		t.Fatalf("Stat 大对象信息错误: %#v", info)
	}
	entries, err := backend.ReadDir(ctx, ".")
	if err != nil {
		t.Fatalf("列出根目录: %v", err)
	}
	if !containsEntry(entries, "data", true) || !containsEntry(entries, "empty", true) {
		t.Fatalf("根目录列表错误: %#v", entries)
	}
	children, err := backend.ReadDir(ctx, "data/nested")
	if err != nil {
		t.Fatalf("列出嵌套目录: %v", err)
	}
	if !containsEntry(children, "payload.bin", false) {
		t.Fatalf("嵌套目录缺少大对象: %#v", children)
	}

	putRawObject(t, ctx, client, bucket, foreignPrefix+"/keep.txt", []byte("must survive"))
	if err := backend.Rename(ctx, "data", "renamed"); err != nil {
		t.Fatalf("重命名目录: %v", err)
	}
	if _, err := backend.Stat(ctx, "data"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("重命名后旧目录仍存在: %v", err)
	}
	assertDownloadHash(t, ctx, backend, "renamed/nested/payload.bin", payloadHash)
	assertRawObject(t, ctx, client, bucket, foreignPrefix+"/keep.txt", []byte("must survive"))
	assertNoPrefix(t, ctx, client, bucket, prefix+"/data/")

	if err := backend.Remove(ctx, "empty"); err != nil {
		t.Fatalf("删除空目录: %v", err)
	}
	if _, err := backend.Stat(ctx, "empty"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("空目录删除后仍可见: %v", err)
	}
	if err := backend.RemoveAll(ctx, "renamed"); err != nil {
		t.Fatalf("递归删除重命名目录: %v", err)
	}
	if _, err := backend.Stat(ctx, "renamed"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("递归删除后仍可见: %v", err)
	}
	assertRawObject(t, ctx, client, bucket, foreignPrefix+"/keep.txt", []byte("must survive"))
	assertNoPrefix(t, ctx, client, bucket, prefix+"/")

	assertManagerUserFSNoReplace(t, ctx, endpoint, accessKey, secretKey, bucket, region, useSSL, prefix, nonce, client, foreignPrefix)
	t.Logf("真实 S3 测试通过: endpoint=%s bucket=%s bytes=%d sha256=%x", endpoint, bucket, len(payload), payloadHash)
}

func assertManagerUserFSNoReplace(
	t *testing.T,
	ctx context.Context,
	endpoint, accessKey, secretKey, bucket, region string,
	useSSL bool,
	prefix, nonce string,
	client *minio.Client,
	foreignPrefix string,
) {
	t.Helper()
	app := coretest.New(t)
	if err := New().Init(app); err != nil {
		t.Fatalf("初始化 S3 模块: %v", err)
	}
	storage := &store.Storage{
		Name: "s3-vfs-" + nonce, Type: store.StorageS3, Enabled: true, Config: store.MustJSON(map[string]any{}),
	}
	if err := app.Store.CreateStorage(ctx, storage); err != nil {
		t.Fatalf("创建 S3 存储记录: %v", err)
	}
	accessRef := fmt.Sprintf("storage.%d.access_key", storage.ID)
	secretRef := fmt.Sprintf("storage.%d.secret_key", storage.ID)
	if err := app.Settings.SetSecret(ctx, accessRef, accessKey); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.SetSecret(ctx, secretRef, secretKey); err != nil {
		t.Fatal(err)
	}
	storage.Config = store.MustJSON(map[string]any{
		"endpoint": endpoint, "bucket": bucket, "region": region, "prefix": prefix,
		"use_ssl": useSSL, "access_key_ref": accessRef, "secret_key_ref": secretRef,
	})
	if err := app.Store.SaveStorage(ctx, storage); err != nil {
		t.Fatalf("保存 S3 存储记录: %v", err)
	}
	if err := app.Store.CreateMount(ctx, &store.Mount{
		Key: "s3-it", Kind: store.MountCustom, Name: "S3 IT", StorageID: storage.ID,
		PathTemplate: "vfs", Enabled: true, SortOrder: 900,
	}); err != nil {
		t.Fatalf("创建 S3 挂载: %v", err)
	}
	if err := app.VFS.Reload(ctx); err != nil {
		t.Fatalf("重载 VFS: %v", err)
	}
	user := &store.User{
		Username: "s3-user-" + nonce, Role: store.RoleAdmin, Status: store.StatusActive, Permissions: "*",
	}
	if err := app.Store.CreateUser(ctx, user); err != nil {
		t.Fatalf("创建 S3 测试用户: %v", err)
	}
	userFS, err := app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoSystem})
	if err != nil {
		t.Fatalf("创建 UserFS: %v", err)
	}

	newPath := "/s3-it/new.txt"
	const content = "vfs-created"
	receipt := hex.EncodeToString(randomBytes(t, 16))
	writeCtx := vfs.WithPublicationReceipt(ctx, receipt, func(_ context.Context, stored string) error {
		if stored != receipt {
			return fmt.Errorf("暂存对象发布凭证不一致")
		}
		return nil
	})
	writer, err := userFS.Create(writeCtx, newPath, vfs.CreateOptions{Overwrite: false, Size: int64(len(content))})
	if err != nil {
		t.Fatalf("UserFS.Create 新建: %v", err)
	}
	if _, err := writer.Write([]byte("vfs-created")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("UserFS.Create+Close 新建发布: %v", err)
	}
	assertUserFSText(t, ctx, userFS, newPath, content)
	digest := sha256.Sum256([]byte(content))
	if matched, err := vfs.VerifyPublication(ctx, userFS, newPath, receipt, hex.EncodeToString(digest[:]), int64(len(content))); err != nil || !matched {
		t.Fatalf("目标对象发布凭证核验失败: %v", err)
	}

	if _, err := userFS.Create(ctx, newPath, vfs.CreateOptions{Overwrite: false}); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("默认 Overwrite=false 必须拒绝已存在目标: %v", err)
	}

	racePath := "/s3-it/race.txt"
	writer, err = userFS.Create(ctx, racePath, vfs.CreateOptions{Overwrite: false, Size: int64(len("loser"))})
	if err != nil {
		t.Fatalf("UserFS 创建竞态上传: %v", err)
	}
	if _, err := writer.Write([]byte("loser")); err != nil {
		t.Fatal(err)
	}
	putRawObject(t, ctx, client, bucket, prefix+"/race.txt", []byte("winner"))
	if err := writer.Close(); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("条件发布必须返回 already_exists/409: %v", err)
	}
	assertUserFSText(t, ctx, userFS, racePath, "winner")
	assertNoStageObjects(t, ctx, client, bucket, prefix+"/")
	assertRawObject(t, ctx, client, bucket, foreignPrefix+"/keep.txt", []byte("must survive"))
	if _, err := userFS.Stat(ctx, "/s3-it/../foreign"); !errs.IsCode(err, errs.CodeInvalidPath) {
		t.Fatalf("UserFS 必须拒绝跨 prefix 路径: %v", err)
	}
}

func assertUserFSText(t *testing.T, ctx context.Context, userFS vfs.UserFS, name, want string) {
	t.Helper()
	reader, err := userFS.Open(ctx, name)
	if err != nil {
		t.Fatalf("UserFS 打开 %s: %v", name, err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(data) != want {
		t.Fatalf("UserFS 内容 %s = %q, err=%v", name, data, err)
	}
}

func assertNoStageObjects(t *testing.T, ctx context.Context, client *minio.Client, bucket, prefix string) {
	t.Helper()
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			t.Fatalf("检查暂存清理: %v", object.Err)
		}
		if strings.Contains(object.Key, ".filebrowser-upload-") {
			t.Fatalf("上传暂存未清理: %s", object.Key)
		}
	}
}

func requiredEnv(t *testing.T, name string) string {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		t.Fatalf("缺少环境变量 %s", name)
	}
	return value
}

func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("生成随机测试数据: %v", err)
	}
	return buf
}

func assertDownloadHash(t *testing.T, ctx context.Context, backend vfs.Backend, name string, want [32]byte) {
	t.Helper()
	reader, err := backend.Open(ctx, name)
	if err != nil {
		t.Fatalf("打开 %s: %v", name, err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, reader); err != nil {
		_ = reader.Close()
		t.Fatalf("下载 %s: %v", name, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("关闭 %s: %v", name, err)
	}
	got := hash.Sum(nil)
	if !bytes.Equal(got, want[:]) {
		t.Fatalf("%s SHA256 不一致: %x != %x", name, got, want)
	}
}

func containsEntry(entries []vfs.FileInfo, name string, isDir bool) bool {
	for _, entry := range entries {
		if entry.Name == name && entry.IsDir == isDir {
			return true
		}
	}
	return false
}

func putRawObject(t *testing.T, ctx context.Context, client *minio.Client, bucket, key string, data []byte) {
	t.Helper()
	_, err := client.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatalf("写入对照对象 %s: %v", key, err)
	}
}

func assertRawObject(t *testing.T, ctx context.Context, client *minio.Client, bucket, key string, want []byte) {
	t.Helper()
	object, err := client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		t.Fatalf("读取对照对象 %s: %v", key, err)
	}
	got, err := io.ReadAll(object)
	_ = object.Close()
	if err != nil {
		t.Fatalf("下载对照对象 %s: %v", key, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("prefix 外对象被修改: %s=%q", key, got)
	}
}

func assertNoPrefix(t *testing.T, ctx context.Context, client *minio.Client, bucket, prefix string) {
	t.Helper()
	var keys []string
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			t.Fatalf("检查 prefix %s: %v", prefix, object.Err)
		}
		keys = append(keys, object.Key)
	}
	if len(keys) != 0 {
		t.Fatalf("prefix %s 仍有对象: %v", prefix, keys)
	}
}

func cleanupPrefix(t *testing.T, ctx context.Context, client *minio.Client, bucket, prefix string) {
	t.Helper()
	var objects []minio.ObjectInfo
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			t.Logf("清理时列举 %s 失败: %v", prefix, object.Err)
			return
		}
		objects = append(objects, object)
	}
	if len(objects) == 0 {
		return
	}
	ch := make(chan minio.ObjectInfo, len(objects))
	for _, object := range objects {
		ch <- object
	}
	close(ch)
	for removeErr := range client.RemoveObjects(ctx, bucket, ch, minio.RemoveObjectsOptions{}) {
		if removeErr.Err != nil {
			t.Logf("清理对象 %s 失败: %v", removeErr.ObjectName, removeErr.Err)
		}
	}
}
