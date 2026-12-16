package vfs

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
)

const uploadStagePrefix = ".filebrowser-upload-"

type stagingAccessKey struct{}

func withStagingAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, stagingAccessKey{}, true)
}

func canAccessStaging(ctx context.Context) bool {
	v, _ := ctx.Value(stagingAccessKey{}).(bool)
	return v
}

func hasUploadStageSegment(name string) bool {
	c := path.Clean(name)
	if c == "." {
		return false
	}
	for _, part := range strings.Split(c, "/") {
		lower := strings.ToLower(part)
		if strings.HasPrefix(lower, uploadStagePrefix) {
			return true
		}
	}
	return false
}

func guardStagingPath(ctx context.Context, name string) error {
	if hasUploadStageSegment(name) && !canAccessStaging(ctx) {
		return errs.Forbidden("上传暂存路径不可访问")
	}
	return nil
}

func rebaseBackendPath(root, name string) (string, error) {
	r, err := cleanBackendPath(root)
	if err != nil {
		return "", err
	}
	n, err := cleanBackendPath(name)
	if err != nil {
		return "", err
	}
	if r == "." {
		return n, nil
	}
	if n == r {
		return ".", nil
	}
	if strings.HasPrefix(r, n+"/") {
		return "", errs.New(http.StatusForbidden, errs.CodePathEscape, "不能访问挂载边界根目录的上级")
	}
	if !strings.HasPrefix(n, r+"/") {
		return "", errs.New(http.StatusForbidden, errs.CodePathEscape, "路径越出挂载根目录")
	}
	return strings.TrimPrefix(n, r+"/"), nil
}

// ScopedLocal 将完整存储路径重定位到固定子目录，并在每次操作时打开独立的 os.Root。
// 根路径逐级打开并用 inode 校验，避免静态路径检查后替换目录造成的 TOCTOU。
type ScopedLocal struct {
	local *Local
	bound string
}

// NewScopedLocal 创建限定到 root 的 Local 后端包装。root 使用存储后端的完整相对路径。
func NewScopedLocal(local *Local, root string) (*ScopedLocal, error) {
	if local == nil {
		return nil, fmt.Errorf("Local 后端为空")
	}
	clean, err := cleanBackendPath(root)
	if err != nil {
		return nil, err
	}
	return &ScopedLocal{local: local, bound: clean}, nil
}

// Capabilities 实现 Backend。
func (s *ScopedLocal) Capabilities() Caps {
	caps := s.local.Capabilities()
	caps.RealPath = false
	return caps
}

// Close 不关闭共享的存储根；生命周期由 Manager 管理。
func (s *ScopedLocal) Close() error { return nil }

func (s *ScopedLocal) localPath(name string) (string, error) {
	return rebaseBackendPath(s.bound, name)
}

func (s *ScopedLocal) withRoot(ctx context.Context, fn func(*os.Root) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := s.local.openBoundRoot(s.bound)
	if err != nil {
		return err
	}
	defer root.Close()
	return fn(root)
}

// Stat 实现 Backend。
func (s *ScopedLocal) Stat(ctx context.Context, name string) (FileInfo, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return FileInfo{}, err
	}
	full, err := cleanBackendPath(name)
	if err != nil {
		return FileInfo{}, err
	}
	rel, err := s.localPath(full)
	if err != nil {
		return FileInfo{}, err
	}
	var info FileInfo
	err = s.withRoot(ctx, func(root *os.Root) error {
		info, err = statRoot(root, rel, full)
		return err
	})
	return info, err
}

// ReadDir 实现 Backend。
func (s *ScopedLocal) ReadDir(ctx context.Context, name string) ([]FileInfo, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return nil, err
	}
	full, err := cleanBackendPath(name)
	if err != nil {
		return nil, err
	}
	rel, err := s.localPath(full)
	if err != nil {
		return nil, err
	}
	var out []FileInfo
	err = s.withRoot(ctx, func(root *os.Root) error {
		out, err = readDirRoot(ctx, root, rel, full)
		return err
	})
	return out, err
}

// Open 实现 Backend。
func (s *ScopedLocal) Open(ctx context.Context, name string) (io.ReadSeekCloser, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return nil, err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return nil, err
	}
	var file io.ReadSeekCloser
	err = s.withRoot(ctx, func(root *os.Root) error {
		file, err = openRootFile(root, rel)
		return err
	})
	if err != nil {
		return nil, err
	}
	return file, nil
}

// OpenWriter 实现 Backend。
func (s *ScopedLocal) OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return nil, err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return nil, err
	}
	var file io.WriteCloser
	err = s.withRoot(ctx, func(root *os.Root) error {
		file, err = openRootWriter(root, rel, flag, offset, s.local.opts.FileMode)
		return err
	})
	if err != nil {
		return nil, err
	}
	return file, nil
}

// Mkdir 实现 Backend。
func (s *ScopedLocal) Mkdir(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.Mkdir(rel, s.local.opts.DirMode))
	})
}

// MkdirAll 实现 Backend。
func (s *ScopedLocal) MkdirAll(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.MkdirAll(rel, s.local.opts.DirMode))
	})
}

// Remove 实现 Backend。
func (s *ScopedLocal) Remove(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.Forbidden("不能删除后端边界根目录")
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.Remove(rel))
	})
}

// RemoveAll 实现 Backend。
func (s *ScopedLocal) RemoveAll(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.Forbidden("不能删除后端边界根目录")
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.RemoveAll(rel))
	})
}

// Rename 实现 Backend。
func (s *ScopedLocal) Rename(ctx context.Context, oldname, newname string) error {
	if err := guardStagingPath(ctx, oldname); err != nil {
		return err
	}
	if err := guardStagingPath(ctx, newname); err != nil {
		return err
	}
	oldrel, err := s.localPath(oldname)
	if err != nil {
		return err
	}
	newrel, err := s.localPath(newname)
	if err != nil {
		return err
	}
	if oldrel == "." || newrel == "." {
		return errs.Forbidden("不能重命名后端边界根目录")
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.Rename(oldrel, newrel))
	})
}

// renameNoReplace 用同目录硬链接发布暂存文件，避免“先检查不存在、再 rename”的竞态。
func (s *ScopedLocal) renameNoReplace(ctx context.Context, oldname, newname string) error {
	if err := guardStagingPath(ctx, oldname); err != nil {
		return err
	}
	if err := guardStagingPath(ctx, newname); err != nil {
		return err
	}
	oldrel, err := s.localPath(oldname)
	if err != nil {
		return err
	}
	newrel, err := s.localPath(newname)
	if err != nil {
		return err
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		if err := mapErr(root.Link(oldrel, newrel)); err != nil {
			return err
		}
		if err := mapErr(root.Remove(oldrel)); err != nil {
			_ = root.Remove(newrel)
			return err
		}
		return nil
	})
}

// Chmod 实现 Chmodder。通过已打开的文件描述符修改权限，避免路径替换竞态。
func (s *ScopedLocal) Chmod(ctx context.Context, name string, mode fs.FileMode) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return chmodRoot(root, rel, mode)
	})
}

// Chown 实现 Backend。
func (s *ScopedLocal) Chown(ctx context.Context, name string, uid, gid int) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.Lchown(rel, uid, gid))
	})
}

// Chtimes 实现 Backend。
func (s *ScopedLocal) Chtimes(ctx context.Context, name string, atime, mtime time.Time) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := s.localPath(name)
	if err != nil {
		return err
	}
	return s.withRoot(ctx, func(root *os.Root) error {
		return mapErr(root.Chtimes(rel, atime, mtime))
	})
}

// RebasedBackend 为其他后端提供路径前缀隔离。它不能提供 Local 的 OS inode 边界，
// 但会确保完整 BackendPath 不能通过 ../ 或相邻前缀逃出挂载根。
type RebasedBackend struct {
	inner Backend
	bound string
}

func newRebasedBackend(inner Backend, root string) (*RebasedBackend, error) {
	if inner == nil {
		return nil, fmt.Errorf("后端为空")
	}
	clean, err := cleanBackendPath(root)
	if err != nil {
		return nil, err
	}
	return &RebasedBackend{inner: inner, bound: clean}, nil
}

func newBoundedBackend(inner Backend, root string) (Backend, error) {
	switch b := inner.(type) {
	case *ScopedLocal:
		return NewScopedLocal(b.local, root)
	case *Local:
		return NewScopedLocal(b, root)
	default:
		return newRebasedBackend(inner, root)
	}
}

func (v *MountView) accessBackend() (Backend, error) {
	if v == nil || v.Backend == nil {
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "挂载后端不可用")
	}
	if v.boundBackend != nil {
		return v.boundBackend, nil
	}
	return newBoundedBackend(v.Backend, v.Root)
}

func (v *MountView) backendBasePath() string {
	if v != nil && v.backendBase != "" {
		return v.backendBase
	}
	if v == nil {
		return "."
	}
	return v.Root
}

func (b *RebasedBackend) rebase(name string) (string, error) {
	return rebaseBackendPath(b.bound, name)
}

func (b *RebasedBackend) Capabilities() Caps {
	caps := b.inner.Capabilities()
	caps.RealPath = false
	if _, ok := b.inner.(Chmodder); ok {
		caps.Chmod = true
	}
	return caps
}

func (b *RebasedBackend) Close() error { return nil }

func (b *RebasedBackend) Stat(ctx context.Context, name string) (FileInfo, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return FileInfo{}, err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return FileInfo{}, err
	}
	return b.inner.Stat(ctx, rel)
}

func (b *RebasedBackend) ReadDir(ctx context.Context, name string) ([]FileInfo, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return nil, err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return nil, err
	}
	list, err := b.inner.ReadDir(ctx, rel)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, info := range list {
		if !hasUploadStageSegment(info.Name) {
			out = append(out, info)
		}
	}
	return out, nil
}

func (b *RebasedBackend) Open(ctx context.Context, name string) (io.ReadSeekCloser, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return nil, err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return nil, err
	}
	return b.inner.Open(ctx, rel)
}

func (b *RebasedBackend) OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error) {
	if err := guardStagingPath(ctx, name); err != nil {
		return nil, err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return nil, err
	}
	return b.inner.OpenWriter(ctx, rel, flag, offset)
}

func (b *RebasedBackend) Mkdir(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	return b.inner.Mkdir(ctx, rel)
}

func (b *RebasedBackend) MkdirAll(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	return b.inner.MkdirAll(ctx, rel)
}

func (b *RebasedBackend) Remove(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.Forbidden("不能删除后端边界根目录")
	}
	return b.inner.Remove(ctx, rel)
}

func (b *RebasedBackend) RemoveAll(ctx context.Context, name string) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return errs.Forbidden("不能删除后端边界根目录")
	}
	return b.inner.RemoveAll(ctx, rel)
}

func (b *RebasedBackend) Rename(ctx context.Context, oldname, newname string) error {
	if err := guardStagingPath(ctx, oldname); err != nil {
		return err
	}
	if err := guardStagingPath(ctx, newname); err != nil {
		return err
	}
	oldrel, err := b.rebase(oldname)
	if err != nil {
		return err
	}
	newrel, err := b.rebase(newname)
	if err != nil {
		return err
	}
	if oldrel == "." || newrel == "." {
		return errs.Forbidden("不能重命名后端边界根目录")
	}
	return b.inner.Rename(ctx, oldrel, newrel)
}

func (b *RebasedBackend) PublishNoReplace(ctx context.Context, oldname, newname string) error {
	if err := guardStagingPath(ctx, oldname); err != nil {
		return err
	}
	if err := guardStagingPath(ctx, newname); err != nil {
		return err
	}
	oldrel, err := b.rebase(oldname)
	if err != nil {
		return err
	}
	newrel, err := b.rebase(newname)
	if err != nil {
		return err
	}
	publishCtx := withStagingAccess(ctx)
	if publisher, ok := b.inner.(NoReplacePublisher); ok {
		return publisher.PublishNoReplace(publishCtx, oldrel, newrel)
	}
	if publisher, ok := b.inner.(noReplaceRenamer); ok {
		return publisher.renameNoReplace(publishCtx, oldrel, newrel)
	}
	return errs.NotSupported("该存储不支持无覆盖发布")
}

func (b *RebasedBackend) renameNoReplace(ctx context.Context, oldname, newname string) error {
	return b.PublishNoReplace(ctx, oldname, newname)
}

func supportsNoReplacePublish(backend Backend) bool {
	if rebased, ok := backend.(*RebasedBackend); ok {
		backend = rebased.inner
	}
	if _, ok := backend.(NoReplacePublisher); ok {
		return true
	}
	_, ok := backend.(noReplaceRenamer)
	return ok
}

func (b *RebasedBackend) Chmod(ctx context.Context, name string, mode fs.FileMode) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	chmod, ok := b.inner.(Chmodder)
	if !ok {
		return errs.NotSupported("该存储不支持修改权限")
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	return chmod.Chmod(ctx, rel, mode)
}

func (b *RebasedBackend) Chown(ctx context.Context, name string, uid, gid int) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	return b.inner.Chown(ctx, rel, uid, gid)
}

func (b *RebasedBackend) Chtimes(ctx context.Context, name string, atime, mtime time.Time) error {
	if err := guardStagingPath(ctx, name); err != nil {
		return err
	}
	rel, err := b.rebase(name)
	if err != nil {
		return err
	}
	return b.inner.Chtimes(ctx, rel, atime, mtime)
}

type noReplaceRenamer interface {
	renameNoReplace(ctx context.Context, oldname, newname string) error
}
