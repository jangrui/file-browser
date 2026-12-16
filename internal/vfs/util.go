package vfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
)

// CopyStream 流式复制（256KB 缓冲），支持 ctx 取消与进度回调（增量字节数）。
func CopyStream(ctx context.Context, dst io.Writer, src io.Reader, progress func(n int64)) (int64, error) {
	buf := make([]byte, 256<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			w, werr := dst.Write(buf[:n])
			total += int64(w)
			if progress != nil && w > 0 {
				progress(int64(w))
			}
			if werr != nil {
				return total, werr
			}
			if w != n {
				return total, io.ErrShortWrite
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

// WalkBackend 深度优先遍历后端目录树（含 root 自身）。不跟随符号链接目录。
// fn 返回 fs.SkipDir 跳过该目录，fs.SkipAll 终止遍历。
func WalkBackend(ctx context.Context, b Backend, root string, fn func(name string, info FileInfo, err error) error) error {
	info, err := b.Stat(ctx, root)
	if err != nil {
		return fn(root, FileInfo{}, err)
	}
	err = walkBackend(ctx, b, root, info, fn)
	if errors.Is(err, fs.SkipAll) || errors.Is(err, fs.SkipDir) {
		return nil
	}
	return err
}

func walkBackend(ctx context.Context, b Backend, name string, info FileInfo, fn func(string, FileInfo, error) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(name, info, nil); err != nil {
		return err
	}
	if !info.IsDir || info.IsSymlink {
		return nil
	}
	list, err := b.ReadDir(ctx, name)
	if err != nil {
		if e := fn(name, info, err); e != nil && !errors.Is(e, fs.SkipDir) {
			return e
		}
		return nil
	}
	for _, c := range list {
		if err := walkBackend(ctx, b, path.Join(name, c.Name), c, fn); err != nil {
			if errors.Is(err, fs.SkipDir) {
				continue
			}
			return err
		}
	}
	return nil
}

// Walk 经 UserFS 深度优先遍历（含 root 自身，权限检查照常生效）。路径为主体可见的虚拟路径。
func Walk(ctx context.Context, fsys UserFS, root string, fn WalkFunc) error {
	info, err := fsys.Stat(ctx, root)
	if err != nil {
		return fn(root, FileInfo{}, err)
	}
	err = walkUser(ctx, fsys, info.Path, info, fn)
	if errors.Is(err, fs.SkipAll) || errors.Is(err, fs.SkipDir) {
		return nil
	}
	return err
}

func walkUser(ctx context.Context, fsys UserFS, p string, info FileInfo, fn WalkFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(p, info, nil); err != nil {
		return err
	}
	if !info.IsDir || info.IsSymlink {
		return nil
	}
	list, err := fsys.ReadDir(ctx, p)
	if err != nil {
		if e := fn(p, info, err); e != nil && !errors.Is(e, fs.SkipDir) {
			return e
		}
		return nil
	}
	for _, c := range list {
		if err := walkUser(ctx, fsys, c.Path, c, fn); err != nil {
			if errors.Is(err, fs.SkipDir) {
				continue
			}
			return err
		}
	}
	return nil
}

// Usage 目录用量统计。
type Usage struct {
	Bytes int64 `json:"bytes"`
	Files int64 `json:"files"`
	Dirs  int64 `json:"dirs"`
}

// DirSize 经 UserFS 统计目录大小（root 为文件时返回该文件大小）。
func DirSize(ctx context.Context, fsys UserFS, root string) (Usage, error) {
	var u Usage
	err := Walk(ctx, fsys, root, func(_ string, info FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir {
			u.Dirs++
		} else {
			u.Files++
			u.Bytes += info.Size
		}
		return nil
	})
	return u, err
}

// BackendDirSize 直接在后端统计目录大小（quota 模块重算用，不经权限检查）。不可读子目录会被跳过。
func BackendDirSize(ctx context.Context, b Backend, root string) (Usage, error) {
	var u Usage
	err := WalkBackend(ctx, b, root, func(_ string, info FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir {
			u.Dirs++
		} else {
			u.Files++
			u.Bytes += info.Size
		}
		return nil
	})
	return u, err
}
