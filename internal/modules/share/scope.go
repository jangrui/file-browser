package share

import (
	"context"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	shareScopePathKey = "share.path"
	shareScopeLinkKey = "share.link_id"
)

func shareScopeRoot(linkID string) string {
	return "/.fb-share/" + linkID
}

// resolveScopeMount gives a public link its own VFS mount rooted at the shared
// backend path. Keeping the mount root and scope root aligned lets UserFS retain
// the original Mount.Root/BackendPath contract while all file operations still
// pass through UserFS permission, staging, quota and event handling.
func (m *Module) resolveScopeMount(ctx context.Context, p *vfs.Principal) ([]vfs.MountView, error) {
	if p == nil || p.Scope == nil || p.Scope.Extra == nil {
		return nil, nil
	}
	linkID, _ := p.Scope.Extra[shareScopeLinkKey].(string)
	rawPath, _ := p.Scope.Extra[shareScopePathKey].(string)
	if linkID == "" || rawPath == "" || p.Scope.Root != shareScopeRoot(linkID) {
		return nil, nil
	}
	sharePath, err := vfs.CleanPath(rawPath)
	if err != nil {
		return nil, err
	}

	ownerPrincipal := *p
	ownerPrincipal.Scope = nil
	ownerPrincipal.Role = store.RoleUser
	mounts, err := m.app.VFS.ResolveMounts(ctx, &ownerPrincipal)
	if err != nil {
		return nil, err
	}
	var selected *vfs.MountView
	for i := range mounts {
		if vfs.IsPathUnder(sharePath, mounts[i].Path) &&
			(selected == nil || len(mounts[i].Path) > len(selected.Path)) {
			v := mounts[i]
			selected = &v
		}
	}
	if selected == nil {
		return nil, errs.NotFound("分享路径所在挂载不存在")
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(sharePath, selected.Path), "/")
	backendPath := path.Join(strings.TrimPrefix(selected.Root, "/"), rel)
	backendPath = strings.TrimLeft(backendPath, "/")
	if backendPath == "" {
		backendPath = "."
	}
	storageBackend := selected.StorageBackend
	if storageBackend == nil {
		storageBackend = selected.Backend
	}
	info, err := storageBackend.Stat(ctx, backendPath)
	if err != nil {
		return nil, err
	}
	if info.IsSymlink {
		return nil, errs.Forbidden("不能通过公开链接访问符号链接")
	}

	view := vfs.MountView{
		Key: strings.TrimPrefix(p.Scope.Root, "/"), Path: p.Scope.Root,
		Kind: "share", Name: path.Base(sharePath), Source: "share",
		MountID: selected.MountID, StorageID: selected.StorageID, StorageName: selected.StorageName,
		ReadOnly: selected.ReadOnly || p.Scope.ReadOnly,
		OwnerUID: selected.OwnerUID, OwnerGID: selected.OwnerGID,
		NewDirMode: selected.NewDirMode, NewFileMode: selected.NewFileMode,
	}
	if info.IsDir {
		if storageBackend.Capabilities().Symlink {
			switch storageBackend.(type) {
			case *vfs.Local, *vfs.ScopedLocal:
			default:
				return nil, errs.NotSupported("该存储无法安全隔离分享目录中的符号链接")
			}
		}
		view.Backend = storageBackend
		view.Root = backendPath
		return []vfs.MountView{view}, nil
	}

	fileBackend, err := singleFileMount(storageBackend, backendPath)
	if err != nil {
		return nil, err
	}
	view.Backend = fileBackend
	view.Root = ""
	view.ReadOnly = true
	return []vfs.MountView{view}, nil
}

func singleFileMount(backend vfs.Backend, backendPath string) (vfs.Backend, error) {
	switch b := backend.(type) {
	case *vfs.Local:
		parent, err := vfs.NewScopedLocal(b, path.Dir(backendPath))
		if err != nil {
			return nil, err
		}
		return &singleFileBackend{
			inner: &parentScopedBackend{Backend: parent, base: path.Dir(backendPath)},
			name:  path.Base(backendPath),
		}, nil
	case *vfs.ScopedLocal:
		return &singleFileBackend{
			inner: &parentScopedBackend{Backend: b, base: path.Dir(backendPath)},
			name:  path.Base(backendPath),
		}, nil
	}
	return &singleFileBackend{inner: backend, name: backendPath}, nil
}

// parentScopedBackend exposes the parent of a scoped local backend while
// retaining the scope's os.Root isolation.
type parentScopedBackend struct {
	vfs.Backend
	base string
}

func (b *parentScopedBackend) name(value string) string {
	clean := strings.TrimPrefix(path.Clean("/"+value), "/")
	if clean == "" || clean == "." {
		return b.base
	}
	return path.Join(b.base, clean)
}

func (b *parentScopedBackend) Stat(ctx context.Context, name string) (vfs.FileInfo, error) {
	return b.Backend.Stat(ctx, b.name(name))
}

func (b *parentScopedBackend) ReadDir(ctx context.Context, name string) ([]vfs.FileInfo, error) {
	return b.Backend.ReadDir(ctx, b.name(name))
}

func (b *parentScopedBackend) Open(ctx context.Context, name string) (io.ReadSeekCloser, error) {
	return b.Backend.Open(ctx, b.name(name))
}

func (b *parentScopedBackend) OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error) {
	return b.Backend.OpenWriter(ctx, b.name(name), flag, offset)
}

func (b *parentScopedBackend) Mkdir(ctx context.Context, name string) error {
	return b.Backend.Mkdir(ctx, b.name(name))
}

func (b *parentScopedBackend) MkdirAll(ctx context.Context, name string) error {
	return b.Backend.MkdirAll(ctx, b.name(name))
}

func (b *parentScopedBackend) Remove(ctx context.Context, name string) error {
	return b.Backend.Remove(ctx, b.name(name))
}

func (b *parentScopedBackend) RemoveAll(ctx context.Context, name string) error {
	return b.Backend.RemoveAll(ctx, b.name(name))
}

func (b *parentScopedBackend) Rename(ctx context.Context, oldName, newName string) error {
	return b.Backend.Rename(ctx, b.name(oldName), b.name(newName))
}

func (b *parentScopedBackend) Chown(ctx context.Context, name string, uid, gid int) error {
	return b.Backend.Chown(ctx, b.name(name), uid, gid)
}

func (b *parentScopedBackend) Chtimes(ctx context.Context, name string, atime, mtime time.Time) error {
	return b.Backend.Chtimes(ctx, b.name(name), atime, mtime)
}

// singleFileBackend exposes exactly one backend object at the virtual share
// root. It prevents sibling names from becoming reachable through a file link.
type singleFileBackend struct {
	inner vfs.Backend
	name  string
}

func (b *singleFileBackend) target(name string) (string, error) {
	clean, err := vfs.CleanPath(name)
	if err != nil {
		return "", err
	}
	if clean != "/" {
		return "", errs.NotFound("文件分享不存在该路径")
	}
	return b.name, nil
}

func readOnly() error {
	return errs.New(http.StatusForbidden, errs.CodeReadOnly, "单文件分享为只读")
}

func (b *singleFileBackend) Stat(ctx context.Context, name string) (vfs.FileInfo, error) {
	target, err := b.target(name)
	if err != nil {
		return vfs.FileInfo{}, err
	}
	return b.inner.Stat(ctx, target)
}

func (b *singleFileBackend) ReadDir(ctx context.Context, name string) ([]vfs.FileInfo, error) {
	target, err := b.target(name)
	if err != nil {
		return nil, err
	}
	return b.inner.ReadDir(ctx, target)
}

func (b *singleFileBackend) Open(ctx context.Context, name string) (io.ReadSeekCloser, error) {
	target, err := b.target(name)
	if err != nil {
		return nil, err
	}
	return b.inner.Open(ctx, target)
}

func (*singleFileBackend) OpenWriter(context.Context, string, int, int64) (io.WriteCloser, error) {
	return nil, readOnly()
}

func (*singleFileBackend) Mkdir(context.Context, string) error { return readOnly() }

func (*singleFileBackend) MkdirAll(context.Context, string) error { return readOnly() }

func (*singleFileBackend) Remove(context.Context, string) error { return readOnly() }

func (*singleFileBackend) RemoveAll(context.Context, string) error { return readOnly() }

func (*singleFileBackend) Rename(context.Context, string, string) error { return readOnly() }

func (*singleFileBackend) Chown(context.Context, string, int, int) error { return readOnly() }

func (*singleFileBackend) Chtimes(context.Context, string, time.Time, time.Time) error {
	return readOnly()
}

func (b *singleFileBackend) Capabilities() vfs.Caps {
	return vfs.Caps{}
}

func (*singleFileBackend) Close() error { return nil }

var _ vfs.Backend = (*singleFileBackend)(nil)
