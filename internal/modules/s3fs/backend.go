package s3fs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

type objectAPI interface {
	StatObject(context.Context, string, string, minio.StatObjectOptions) (minio.ObjectInfo, error)
	ListObjects(context.Context, string, minio.ListObjectsOptions) <-chan minio.ObjectInfo
	OpenObject(context.Context, string, string, minio.GetObjectOptions) (io.ReadSeekCloser, error)
	PutObject(context.Context, string, string, io.Reader, int64, minio.PutObjectOptions) (minio.UploadInfo, error)
	RemoveObject(context.Context, string, string, minio.RemoveObjectOptions) error
	ComposeObject(context.Context, minio.CopyDestOptions, ...minio.CopySrcOptions) (minio.UploadInfo, error)
}

type minioAPI struct {
	client *minio.Client
}

func (m *minioAPI) StatObject(ctx context.Context, bucket, object string, opts minio.StatObjectOptions) (minio.ObjectInfo, error) {
	return m.client.StatObject(ctx, bucket, object, opts)
}

func (m *minioAPI) ListObjects(ctx context.Context, bucket string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	return m.client.ListObjects(ctx, bucket, opts)
}

func (m *minioAPI) OpenObject(ctx context.Context, bucket, object string, opts minio.GetObjectOptions) (io.ReadSeekCloser, error) {
	return m.client.GetObject(ctx, bucket, object, opts)
}

func (m *minioAPI) PutObject(ctx context.Context, bucket, object string, reader io.Reader, size int64, opts minio.PutObjectOptions) (minio.UploadInfo, error) {
	return m.client.PutObject(ctx, bucket, object, reader, size, opts)
}

func (m *minioAPI) RemoveObject(ctx context.Context, bucket, object string, opts minio.RemoveObjectOptions) error {
	return m.client.RemoveObject(ctx, bucket, object, opts)
}

func (m *minioAPI) ComposeObject(ctx context.Context, dst minio.CopyDestOptions, src ...minio.CopySrcOptions) (minio.UploadInfo, error) {
	return m.client.ComposeObject(ctx, dst, src...)
}

// Backend 将对象前缀映射为只包含普通文件与目录的虚拟文件系统。
type Backend struct {
	api    objectAPI
	bucket string
	prefix string

	fileMode fs.FileMode
	dirMode  fs.FileMode

	renameMu sync.Mutex
	closed   atomic.Bool
}

func newBackend(api objectAPI, bucket, prefix string, opts vfs.BackendOptions) *Backend {
	fileMode := opts.FileMode
	if fileMode == 0 {
		fileMode = 0o640
	}
	dirMode := opts.DirMode
	if dirMode == 0 {
		dirMode = 0o750
	}
	return &Backend{api: api, bucket: bucket, prefix: prefix, fileMode: fileMode, dirMode: dirMode}
}

// Stat 返回文件或目录信息。
func (b *Backend) Stat(ctx context.Context, name string) (vfs.FileInfo, error) {
	if err := b.available(); err != nil {
		return vfs.FileInfo{}, err
	}
	rel, key, err := b.pathFor(name)
	if err != nil {
		return vfs.FileInfo{}, err
	}
	if rel == "." {
		return b.directoryInfo("", time.Time{}), nil
	}
	info, err := b.api.StatObject(ctx, b.bucket, key, minio.StatObjectOptions{})
	if err == nil {
		if strings.HasSuffix(key, "/") {
			return b.directoryInfo(rel, info.LastModified), nil
		}
		return b.fileInfo(rel, info), nil
	}
	if !isS3NotFound(err) {
		return vfs.FileInfo{}, mapS3Error("读取对象", err)
	}
	hasChildren, listErr := b.hasPrefix(ctx, key+"/")
	if listErr != nil {
		return vfs.FileInfo{}, listErr
	}
	if hasChildren {
		return b.directoryInfo(rel, time.Time{}), nil
	}
	return vfs.FileInfo{}, errs.NotFound("对象不存在")
}

// ReadDir 列出当前目录的直接子项。
func (b *Backend) ReadDir(ctx context.Context, name string) ([]vfs.FileInfo, error) {
	if err := b.available(); err != nil {
		return nil, err
	}
	info, err := b.Stat(ctx, name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir {
		return nil, errs.BadRequest("路径不是目录")
	}
	rel, key, err := b.pathFor(name)
	if err != nil {
		return nil, err
	}
	listPrefix := b.prefix
	if rel != "." {
		listPrefix = b.listPrefix(key)
	}
	objects, err := b.collectObjects(ctx, minio.ListObjectsOptions{Prefix: listPrefix, Recursive: false}, 0)
	if err != nil {
		return nil, err
	}
	entries := map[string]vfs.FileInfo{}
	for _, object := range objects {
		if !strings.HasPrefix(object.Key, listPrefix) {
			return nil, errs.Internal(fmt.Errorf("S3 返回了 prefix 之外的键"))
		}
		rest := strings.TrimPrefix(object.Key, listPrefix)
		if rest == "" {
			continue
		}
		parts := strings.SplitN(rest, "/", 2)
		child := parts[0]
		if err := vfs.ValidateName(child); err != nil {
			return nil, errs.Internal(fmt.Errorf("S3 对象名 %q 对文件浏览器无效", child))
		}
		childRel := path.Join(rel, child)
		isDir := len(parts) == 2
		var childInfo vfs.FileInfo
		if isDir {
			childInfo = b.directoryInfo(childRel, object.LastModified)
		} else {
			childInfo = b.fileInfo(childRel, object)
		}
		prior, exists := entries[child]
		if exists && prior.IsDir != childInfo.IsDir {
			return nil, errs.Conflict("S3 中同名文件和目录同时存在: %s", child)
		}
		if !exists || childInfo.ModTime.After(entries[child].ModTime) {
			entries[child] = childInfo
		}
	}
	out := make([]vfs.FileInfo, 0, len(entries))
	for _, item := range entries {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Open 返回支持 Seek 的对象读取器；MinIO Object 会在 Seek 后使用 HTTP Range。
func (b *Backend) Open(ctx context.Context, name string) (io.ReadSeekCloser, error) {
	if err := b.available(); err != nil {
		return nil, err
	}
	info, err := b.Stat(ctx, name)
	if err != nil {
		return nil, err
	}
	if info.IsDir {
		return nil, errs.BadRequest("不能打开目录")
	}
	_, key, err := b.pathFor(name)
	if err != nil {
		return nil, err
	}
	reader, err := b.api.OpenObject(ctx, b.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, mapS3Error("打开对象", err)
	}
	return &mappingReader{ReadSeekCloser: reader}, nil
}

// OpenWriter 返回把字节流直接写入 S3 的写入器。对象存储不支持原地随机写。
func (b *Backend) OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error) {
	if err := b.available(); err != nil {
		return nil, err
	}
	if offset != 0 {
		return nil, errs.NotSupported("S3 后端不支持从非零偏移写入")
	}
	if flag&os.O_APPEND != 0 {
		return nil, errs.NotSupported("S3 后端不支持追加写入")
	}
	if flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return nil, errs.BadRequest("写入必须指定 O_WRONLY 或 O_RDWR")
	}
	rel, key, err := b.pathFor(name)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return nil, errs.Forbidden("不能写入存储根目录")
	}
	info, statErr := b.Stat(ctx, rel)
	exists := statErr == nil
	if statErr != nil && !errs.IsCode(statErr, errs.CodeNotFound) {
		return nil, statErr
	}
	if exists {
		if info.IsDir {
			return nil, errs.Conflict("目标是一个目录")
		}
		if flag&os.O_EXCL != 0 {
			return nil, errs.AlreadyExists("对象已存在")
		}
		if flag&os.O_TRUNC == 0 {
			return nil, errs.NotSupported("S3 对象必须整体替换，不支持无截断写入")
		}
	} else {
		if flag&os.O_CREATE == 0 {
			return nil, errs.NotFound("对象不存在")
		}
		parent, err := b.Stat(ctx, path.Dir(rel))
		if err != nil {
			return nil, err
		}
		if !parent.IsDir {
			return nil, errs.Conflict("父路径不是目录")
		}
	}
	contentType := mime.TypeByExtension(path.Ext(rel))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return newStreamingWriter(ctx, b.api, b.bucket, key, contentType), nil
}

// Mkdir 创建目录标记对象。
func (b *Backend) Mkdir(ctx context.Context, name string) error {
	if err := b.available(); err != nil {
		return err
	}
	rel, _, err := b.pathFor(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.AlreadyExists("目录已存在")
	}
	if _, err := b.Stat(ctx, rel); err == nil {
		return errs.AlreadyExists("目录已存在")
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		return err
	}
	parent, err := b.Stat(ctx, path.Dir(rel))
	if err != nil {
		return err
	}
	if !parent.IsDir {
		return errs.Conflict("父路径不是目录")
	}
	return b.putDirectoryMarker(ctx, rel)
}

// MkdirAll 逐级创建目录标记。
func (b *Backend) MkdirAll(ctx context.Context, name string) error {
	if err := b.available(); err != nil {
		return err
	}
	rel, _, err := b.pathFor(name)
	if err != nil || rel == "." {
		return err
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		cur := strings.Join(parts[:i+1], "/")
		info, statErr := b.Stat(ctx, cur)
		if statErr == nil {
			if !info.IsDir {
				return errs.Conflict("路径 %s 已存在且不是目录", cur)
			}
			continue
		}
		if !errs.IsCode(statErr, errs.CodeNotFound) {
			return statErr
		}
		if err := b.putDirectoryMarker(ctx, cur); err != nil {
			return err
		}
	}
	return nil
}

// Remove 删除文件或空目录。
func (b *Backend) Remove(ctx context.Context, name string) error {
	if err := b.available(); err != nil {
		return err
	}
	rel, key, err := b.pathFor(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.Forbidden("不能删除存储根目录")
	}
	info, err := b.Stat(ctx, rel)
	if err != nil {
		return err
	}
	if info.IsDir {
		empty, err := b.directoryEmpty(ctx, key)
		if err != nil {
			return err
		}
		if !empty {
			return errs.Conflict("目录非空")
		}
		key += "/"
	}
	if err := b.api.RemoveObject(ctx, b.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return mapS3Error("删除对象", err)
	}
	return nil
}

// RemoveAll 递归删除文件以及同名前缀下的全部对象。
func (b *Backend) RemoveAll(ctx context.Context, name string) error {
	if err := b.available(); err != nil {
		return err
	}
	rel, key, err := b.pathFor(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.Forbidden("不能删除存储根目录")
	}
	if _, err := b.Stat(ctx, rel); err != nil {
		return err
	}

	if _, err := b.api.StatObject(ctx, b.bucket, key, minio.StatObjectOptions{}); err == nil {
		if err := b.api.RemoveObject(ctx, b.bucket, key, minio.RemoveObjectOptions{}); err != nil {
			return mapS3Error("删除对象", err)
		}
	} else if !isS3NotFound(err) {
		return mapS3Error("读取对象", err)
	}

	listCtx, cancel := context.WithCancel(ctx)
	objects := b.api.ListObjects(listCtx, b.bucket, minio.ListObjectsOptions{Prefix: key + "/", Recursive: true})
	defer func() {
		cancel()
		for range objects {
		}
	}()
	for object := range objects {
		if object.Err != nil {
			cancel()
			return mapS3Error("列出对象", object.Err)
		}
		if err := b.api.RemoveObject(listCtx, b.bucket, object.Key, minio.RemoveObjectOptions{}); err != nil {
			cancel()
			return mapS3Error("删除对象", err)
		}
	}
	return nil
}

// PublishNoReplace 从隐藏暂存对象流式写入目标，并以 If-None-Match: * 保证
// 目标已存在时返回 409。成功发布后暂存清理失败只保留隐藏垃圾，不能把已发布
// 对象误报为未提交。
func (b *Backend) PublishNoReplace(ctx context.Context, oldname, newname string) error {
	if err := b.available(); err != nil {
		return err
	}
	oldRel, oldKey, err := b.pathFor(oldname)
	if err != nil {
		return err
	}
	newRel, newKey, err := b.pathFor(newname)
	if err != nil {
		return err
	}
	if oldRel == "." || newRel == "." || oldKey == newKey {
		return errs.BadRequest("暂存发布路径无效")
	}
	info, err := b.api.StatObject(ctx, b.bucket, oldKey, minio.StatObjectOptions{})
	if err != nil {
		return mapS3Error("读取暂存对象", err)
	}
	if strings.HasSuffix(oldKey, "/") {
		return errs.BadRequest("目录不能作为文件暂存发布")
	}
	reader, err := b.api.OpenObject(ctx, b.bucket, oldKey, minio.GetObjectOptions{})
	if err != nil {
		return mapS3Error("打开暂存对象", err)
	}
	defer reader.Close()
	contentType := info.ContentType
	if contentType == "" {
		contentType = mime.TypeByExtension(path.Ext(newRel))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	opts := uploadOptions(ctx, contentType)
	opts.SetMatchETagExcept("*")
	if _, err := b.api.PutObject(ctx, b.bucket, newKey, reader, info.Size, opts); err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == minio.PreconditionFailed || resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
			return errs.AlreadyExists("目标已存在").Wrap(err)
		}
		return mapS3Error("发布对象", err)
	}
	// 发布已经成功；暂存对象只是隐藏垃圾，清理失败不能改变发布结果。
	_ = b.api.RemoveObject(context.WithoutCancel(ctx), b.bucket, oldKey, minio.RemoveObjectOptions{})
	return nil
}

// Rename 通过服务端复制后删除旧对象实现；Capabilities.Rename 保持 false。
func (b *Backend) Rename(ctx context.Context, oldname, newname string) error {
	if err := b.available(); err != nil {
		return err
	}
	b.renameMu.Lock()
	defer b.renameMu.Unlock()

	oldRel, oldKey, err := b.pathFor(oldname)
	if err != nil {
		return err
	}
	newRel, newKey, err := b.pathFor(newname)
	if err != nil {
		return err
	}
	if oldRel == "." || newRel == "." {
		return errs.Forbidden("不能在存储根目录上执行重命名")
	}
	if oldKey == newKey {
		return nil
	}
	if strings.HasPrefix(newKey, oldKey+"/") || strings.HasPrefix(oldKey, newKey+"/") {
		return errs.Conflict("不能把目录移动进自身或覆盖其父路径")
	}
	if _, err := b.Stat(ctx, newRel); err == nil {
		return errs.AlreadyExists("目标已存在")
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		return err
	}
	info, err := b.Stat(ctx, oldRel)
	if err != nil {
		return err
	}
	hasChildren, err := b.hasPrefix(ctx, oldKey+"/")
	if err != nil {
		return err
	}
	if !info.IsDir && hasChildren {
		return errs.Conflict("S3 中同名文件和目录同时存在，无法安全重命名")
	}

	var copied []string
	if info.IsDir {
		listCtx, cancel := context.WithCancel(ctx)
		objects := b.api.ListObjects(listCtx, b.bucket, minio.ListObjectsOptions{Prefix: oldKey + "/", Recursive: true})
		for object := range objects {
			if object.Err != nil {
				cancel()
				for range objects {
				}
				b.cleanupKeys(context.Background(), copied)
				return mapS3Error("列出对象", object.Err)
			}
			suffix := strings.TrimPrefix(object.Key, oldKey+"/")
			dstKey := newKey + "/" + suffix
			if err := b.copyObject(ctx, object.Key, dstKey); err != nil {
				cancel()
				for range objects {
				}
				b.cleanupKeys(context.Background(), copied)
				return err
			}
			copied = append(copied, dstKey)
		}
		cancel()
	} else {
		if err := b.copyObject(ctx, oldKey, newKey); err != nil {
			return err
		}
		copied = append(copied, newKey)
	}

	var removeErr error
	if info.IsDir {
		for _, sourceKey := range copied {
			suffix := strings.TrimPrefix(sourceKey, newKey)
			if err := b.api.RemoveObject(ctx, b.bucket, oldKey+suffix, minio.RemoveObjectOptions{}); err != nil {
				removeErr = mapS3Error("删除源对象", err)
				break
			}
		}
	} else if err := b.api.RemoveObject(ctx, b.bucket, oldKey, minio.RemoveObjectOptions{}); err != nil {
		removeErr = mapS3Error("删除源对象", err)
	}
	if removeErr != nil {
		b.cleanupKeys(context.Background(), copied)
		return removeErr
	}
	return nil
}

func (b *Backend) copyObject(ctx context.Context, source, destination string) error {
	_, err := b.api.ComposeObject(ctx,
		minio.CopyDestOptions{Bucket: b.bucket, Object: destination},
		minio.CopySrcOptions{Bucket: b.bucket, Object: source},
	)
	return mapS3Error("复制对象", err)
}

func (b *Backend) cleanupKeys(ctx context.Context, keys []string) {
	for _, key := range keys {
		_ = b.api.RemoveObject(ctx, b.bucket, key, minio.RemoveObjectOptions{})
	}
}

// Chown 对 S3 对象没有意义。
func (*Backend) Chown(context.Context, string, int, int) error {
	return errs.NotSupported("S3 存储不支持修改属主")
}

// Chtimes 对不可变对象没有修改接口。
func (*Backend) Chtimes(context.Context, string, time.Time, time.Time) error {
	return errs.NotSupported("S3 存储不支持修改对象时间")
}

// Capabilities 返回后端能力。
func (*Backend) Capabilities() vfs.Caps {
	return vfs.Caps{}
}

// Close 关闭后端句柄。
func (b *Backend) Close() error {
	b.closed.Store(true)
	return nil
}

func (b *Backend) available() error {
	if b == nil || b.api == nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "S3 后端不可用")
	}
	if b.closed.Load() {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "S3 后端已关闭")
	}
	return nil
}

func (b *Backend) pathFor(name string) (string, string, error) {
	if len(name) > vfs.MaxPathLen || strings.ContainsAny(name, "\\\x00") {
		return "", "", errs.New(http.StatusForbidden, errs.CodePathEscape, "S3 后端路径非法")
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return "", "", errs.New(http.StatusForbidden, errs.CodePathEscape, "S3 后端路径越界")
	}
	if strings.Contains(name, "//") {
		return "", "", errs.New(http.StatusForbidden, errs.CodePathEscape, "S3 后端路径包含空段")
	}
	if name == "" || name == "." {
		return ".", b.prefix, nil
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." {
			return "", "", errs.New(http.StatusForbidden, errs.CodePathEscape, "S3 后端路径越界")
		}
		if err := vfs.ValidateName(part); err != nil {
			return "", "", err
		}
	}
	rel := path.Clean(name)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", "", errs.New(http.StatusForbidden, errs.CodePathEscape, "S3 后端路径越界")
	}
	return rel, b.prefix + rel, nil
}

func (b *Backend) listPrefix(key string) string {
	if key == "" {
		return b.prefix
	}
	return key + "/"
}

func (b *Backend) hasPrefix(ctx context.Context, prefix string) (bool, error) {
	objects, err := b.collectObjects(ctx, minio.ListObjectsOptions{Prefix: prefix, MaxKeys: 1}, 1)
	if err != nil {
		return false, err
	}
	return len(objects) > 0, nil
}

func (b *Backend) directoryEmpty(ctx context.Context, key string) (bool, error) {
	marker := key + "/"
	objects, err := b.collectObjects(ctx, minio.ListObjectsOptions{Prefix: marker, MaxKeys: 2}, 2)
	if err != nil {
		return false, err
	}
	for _, object := range objects {
		if object.Key != marker {
			return false, nil
		}
	}
	return true, nil
}

func (b *Backend) collectObjects(ctx context.Context, opts minio.ListObjectsOptions, limit int) ([]minio.ObjectInfo, error) {
	listCtx, cancel := context.WithCancel(ctx)
	objects := b.api.ListObjects(listCtx, b.bucket, opts)
	defer func() {
		cancel()
		for range objects {
		}
	}()
	var out []minio.ObjectInfo
	for object := range objects {
		if object.Err != nil {
			return nil, mapS3Error("列出对象", object.Err)
		}
		out = append(out, object)
		if limit > 0 && len(out) >= limit {
			return out, nil
		}
	}
	return out, nil
}

func (b *Backend) putDirectoryMarker(ctx context.Context, rel string) error {
	key := b.prefix + rel + "/"
	_, err := b.api.PutObject(ctx, b.bucket, key, bytes.NewReader(nil), 0, minio.PutObjectOptions{ContentType: "application/x-directory"})
	return mapS3Error("创建目录", err)
}

func (b *Backend) fileInfo(rel string, object minio.ObjectInfo) vfs.FileInfo {
	contentType := object.ContentType
	if contentType == "" {
		contentType = mime.TypeByExtension(path.Ext(rel))
	}
	mode := b.fileMode
	return vfs.FileInfo{
		Name: path.Base(rel), Path: rel, Size: object.Size, ModTime: object.LastModified,
		Mode: mode, MIME: contentType, PublicationID: object.Metadata.Get("X-Amz-Meta-Fb-Publication"),
	}
}

func (b *Backend) directoryInfo(rel string, modTime time.Time) vfs.FileInfo {
	name := ""
	if rel != "" && rel != "." {
		name = path.Base(rel)
	}
	return vfs.FileInfo{
		Name: name, Path: rel, IsDir: true, ModTime: modTime,
		Mode: fs.ModeDir | b.dirMode,
	}
}

type mappingReader struct {
	io.ReadSeekCloser
}

func (r *mappingReader) Read(p []byte) (int, error) {
	n, err := r.ReadSeekCloser.Read(p)
	if err == nil || errors.Is(err, io.EOF) {
		return n, err
	}
	return n, mapS3Error("读取对象", err)
}

func (r *mappingReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := r.ReadSeekCloser.Seek(offset, whence)
	if err != nil {
		return pos, mapS3Error("定位对象", err)
	}
	return pos, nil
}

func isS3NotFound(err error) bool {
	resp := minio.ToErrorResponse(err)
	return resp.Code == minio.NoSuchKey || resp.Code == "NoSuchObject" || resp.Code == "NoSuchVersion" || resp.StatusCode == http.StatusNotFound
}

func mapS3Error(operation string, err error) error {
	if err == nil {
		return nil
	}
	var appErr *errs.Error
	if errors.As(err, &appErr) {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return errs.New(499, "canceled", "S3 操作已取消").Wrap(err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errs.New(http.StatusGatewayTimeout, "timeout", "S3 操作超时").Wrap(err)
	}
	resp := minio.ToErrorResponse(err)
	switch resp.Code {
	case minio.NoSuchKey, "NoSuchObject", "NoSuchVersion":
		return errs.NotFound("S3 对象不存在").Wrap(err)
	case minio.NoSuchBucket:
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "S3 bucket 不存在").Wrap(err)
	case minio.AccessDenied:
		return errs.PermissionDenied("S3 拒绝访问").Wrap(err)
	case minio.InvalidBucketName, minio.XMinioInvalidObjectName:
		return errs.BadRequest("S3 bucket 或对象名无效").Wrap(err)
	case minio.PreconditionFailed:
		return errs.PreconditionFailed("S3 前置条件失败").Wrap(err)
	case minio.EntityTooLarge:
		return errs.TooLarge("S3 对象超过服务端限制").Wrap(err)
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return errs.NotFound("S3 资源不存在").Wrap(err)
	case http.StatusForbidden:
		return errs.PermissionDenied("S3 拒绝访问").Wrap(err)
	case http.StatusConflict:
		return errs.Conflict("S3 资源状态冲突").Wrap(err)
	case http.StatusPreconditionFailed:
		return errs.PreconditionFailed("S3 前置条件失败").Wrap(err)
	}
	return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "S3 %s失败", operation).Wrap(err)
}
