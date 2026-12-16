package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
)

// Local 基于 os.Root 的本地/NFS 后端：所有访问都限制在根目录内，拒绝 ".." 与指向根外的符号链接。
type Local struct {
	dir  string
	root *os.Root
	opts BackendOptions
}

// NewLocal 打开本地后端（目录不存在时创建）。
func NewLocal(dir string, opts BackendOptions) (*Local, error) {
	if opts.FileMode == 0 {
		opts.FileMode = 0o640
	}
	if opts.DirMode == 0 {
		opts.DirMode = 0o750
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, opts.DirMode); err != nil {
		return nil, fmt.Errorf("创建存储根目录失败: %w", err)
	}
	r, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("打开存储根目录失败: %w", err)
	}
	return &Local{dir: abs, root: r, opts: opts}, nil
}

// LocalFactory 是 "local" 类型的 BackendFactory，Storage.Config 形如 {"root": "/data"}。
func LocalFactory(_ context.Context, st store.Storage, opts BackendOptions) (Backend, error) {
	var c struct {
		Root string `json:"root"`
	}
	if err := st.Config.Decode(&c); err != nil {
		return nil, fmt.Errorf("存储 %s 配置错误: %w", st.Name, err)
	}
	if c.Root == "" {
		return nil, fmt.Errorf("存储 %s 未配置 root", st.Name)
	}
	return NewLocal(c.Root, opts)
}

// Dir 返回根目录绝对路径。
func (l *Local) Dir() string { return l.dir }

// Capabilities 实现 Backend。
func (l *Local) Capabilities() Caps {
	return Caps{RandomWrite: true, Chown: true, Chmod: true, RealPath: true, Symlink: true, Rename: true}
}

// Close 实现 Backend。
func (l *Local) Close() error { return l.root.Close() }

// RealPath 实现 RealPather（会解析符号链接并确认仍在根内）。
func (l *Local) RealPath(name string) (string, error) {
	n, err := cleanBackendPath(name)
	if err != nil {
		return "", err
	}
	if hasUploadStageSegment(n) {
		return "", errs.Forbidden("上传暂存路径不可访问")
	}
	if _, err := l.root.Lstat(n); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", mapErr(err)
	}
	return filepath.Join(l.dir, filepath.FromSlash(n)), nil
}

func (l *Local) name(name string) (string, error) { return cleanBackendPath(name) }

// Stat 实现 Backend（跟随根内符号链接）。
func (l *Local) Stat(ctx context.Context, name string) (FileInfo, error) {
	n, err := l.name(name)
	if err != nil {
		return FileInfo{}, err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return FileInfo{}, err
	}
	return statRoot(l.root, n, n)
}

// ReadDir 实现 Backend。指向根外或失效的符号链接以 IsSymlink=true、Size=0 列出，但无法打开。
func (l *Local) ReadDir(ctx context.Context, name string) ([]FileInfo, error) {
	n, err := l.name(name)
	if err != nil {
		return nil, err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return nil, err
	}
	return readDirRoot(ctx, l.root, n, n)
}

// Open 实现 Backend。
func (l *Local) Open(ctx context.Context, name string) (io.ReadSeekCloser, error) {
	n, err := l.name(name)
	if err != nil {
		return nil, err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return nil, err
	}
	return openRootFile(l.root, n)
}

// OpenWriter 实现 Backend。
func (l *Local) OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error) {
	n, err := l.name(name)
	if err != nil {
		return nil, err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return nil, err
	}
	return openRootWriter(l.root, n, flag, offset, l.opts.FileMode)
}

// Mkdir 实现 Backend。
func (l *Local) Mkdir(ctx context.Context, name string) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	return mapErr(l.root.Mkdir(n, l.opts.DirMode))
}

// MkdirAll 实现 Backend。
func (l *Local) MkdirAll(ctx context.Context, name string) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	if n == "." {
		return nil
	}
	return mapErr(l.root.MkdirAll(n, l.opts.DirMode))
}

// Remove 实现 Backend。
func (l *Local) Remove(ctx context.Context, name string) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	if n == "." {
		return errs.Forbidden("不能删除存储根目录")
	}
	return mapErr(l.root.Remove(n))
}

// RemoveAll 实现 Backend。
func (l *Local) RemoveAll(ctx context.Context, name string) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	if n == "." {
		return errs.Forbidden("不能删除存储根目录")
	}
	return mapErr(l.root.RemoveAll(n))
}

// Rename 实现 Backend。
func (l *Local) Rename(ctx context.Context, oldname, newname string) error {
	o, err := l.name(oldname)
	if err != nil {
		return err
	}
	n, err := l.name(newname)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, o); err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	if o == "." || n == "." {
		return errs.Forbidden("不能重命名存储根目录")
	}
	return mapErr(l.root.Rename(o, n))
}

// Chown 实现 Backend（不跟随符号链接）。
func (l *Local) Chown(ctx context.Context, name string, uid, gid int) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	return mapErr(l.root.Lchown(n, uid, gid))
}

// Chmod 实现 Chmodder。通过已打开的文件描述符修改权限，避免 Root.Chmod 的路径替换竞态。
func (l *Local) Chmod(ctx context.Context, name string, mode fs.FileMode) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	return chmodRoot(l.root, n, mode)
}

// Chtimes 实现 Backend。
func (l *Local) Chtimes(ctx context.Context, name string, atime, mtime time.Time) error {
	n, err := l.name(name)
	if err != nil {
		return err
	}
	if err := guardStagingPath(ctx, n); err != nil {
		return err
	}
	return mapErr(l.root.Chtimes(n, atime, mtime))
}

func (l *Local) openBoundRoot(bound string) (*os.Root, error) {
	n, err := cleanBackendPath(bound)
	if err != nil {
		return nil, err
	}
	if n == "." {
		expected, err := l.root.Stat(".")
		if err != nil {
			return nil, mapErr(err)
		}
		root, err := l.root.OpenRoot(".")
		if err != nil {
			return nil, mapErr(err)
		}
		actual, err := root.Stat(".")
		if err != nil || !os.SameFile(expected, actual) {
			_ = root.Close()
			return nil, errs.New(http.StatusForbidden, errs.CodePathEscape, "存储根目录在打开期间发生变化").Wrap(err)
		}
		return root, nil
	}

	current := l.root
	currentOwned := false
	for _, component := range strings.Split(n, "/") {
		before, err := current.Lstat(component)
		if err != nil {
			if currentOwned {
				_ = current.Close()
			}
			return nil, mapErr(err)
		}
		if before.Mode()&fs.ModeSymlink != 0 {
			if currentOwned {
				_ = current.Close()
			}
			return nil, errs.New(http.StatusForbidden, errs.CodePathEscape, "挂载根路径不能包含符号链接")
		}
		if !before.IsDir() {
			if currentOwned {
				_ = current.Close()
			}
			return nil, errs.New(http.StatusBadRequest, "not_a_directory", "挂载根路径不是目录")
		}
		next, err := current.OpenRoot(component)
		if err != nil {
			if currentOwned {
				_ = current.Close()
			}
			return nil, mapErr(err)
		}
		after, err := next.Stat(".")
		if err != nil || !os.SameFile(before, after) {
			_ = next.Close()
			if currentOwned {
				_ = current.Close()
			}
			return nil, errs.New(http.StatusForbidden, errs.CodePathEscape, "挂载根路径在打开期间发生变化").Wrap(err)
		}
		if currentOwned {
			_ = current.Close()
		}
		current = next
		currentOwned = true
	}
	return current, nil
}

// ensureDirSafe 逐级创建目录，并在每级拒绝符号链接。供 Manager 自动创建挂载根使用。
func (l *Local) ensureDirSafe(ctx context.Context, name string) error {
	n, err := cleanBackendPath(name)
	if err != nil {
		return err
	}
	if n == "." {
		return nil
	}
	current := l.root
	currentOwned := false
	for _, component := range strings.Split(n, "/") {
		if err := ctx.Err(); err != nil {
			if currentOwned {
				_ = current.Close()
			}
			return err
		}
		before, err := current.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) {
			if err := current.Mkdir(component, l.opts.DirMode); err != nil {
				if currentOwned {
					_ = current.Close()
				}
				return mapErr(err)
			}
			before, err = current.Lstat(component)
		}
		if err != nil {
			if currentOwned {
				_ = current.Close()
			}
			return mapErr(err)
		}
		if before.Mode()&fs.ModeSymlink != 0 {
			if currentOwned {
				_ = current.Close()
			}
			return errs.New(http.StatusForbidden, errs.CodePathEscape, "挂载根路径不能包含符号链接")
		}
		if !before.IsDir() {
			if currentOwned {
				_ = current.Close()
			}
			return errs.New(http.StatusBadRequest, "not_a_directory", "挂载根路径不是目录")
		}
		next, err := current.OpenRoot(component)
		if err != nil {
			if currentOwned {
				_ = current.Close()
			}
			return mapErr(err)
		}
		after, err := next.Stat(".")
		if err != nil || !os.SameFile(before, after) {
			_ = next.Close()
			if currentOwned {
				_ = current.Close()
			}
			return errs.New(http.StatusForbidden, errs.CodePathEscape, "挂载根路径在创建期间发生变化").Wrap(err)
		}
		if currentOwned {
			_ = current.Close()
		}
		current = next
		currentOwned = true
	}
	if currentOwned {
		_ = current.Close()
	}
	return nil
}

func statRoot(root *os.Root, name, fullPath string) (FileInfo, error) {
	fi, err := root.Stat(name)
	if err != nil {
		return FileInfo{}, mapErr(err)
	}
	info := toFileInfo(fi, fullPath)
	if lfi, err := root.Lstat(name); err == nil && lfi.Mode()&fs.ModeSymlink != 0 {
		info.IsSymlink = true
	}
	return info, nil
}

func readDirRoot(ctx context.Context, root *os.Root, name, fullPath string) ([]FileInfo, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, mapErr(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, mapErr(err)
	}
	if !st.IsDir() {
		return nil, errs.New(http.StatusBadRequest, "not_a_directory", "不是目录")
	}
	out := []FileInfo{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ents, err := f.ReadDir(1024)
		for _, e := range ents {
			childName := path.Join(name, e.Name())
			childFull := path.Join(fullPath, e.Name())
			fi, ierr := e.Info()
			if ierr != nil {
				continue // 并发删除
			}
			info := toFileInfo(fi, childFull)
			if fi.Mode()&fs.ModeSymlink != 0 {
				info.IsSymlink = true
				if tfi, terr := root.Stat(childName); terr == nil {
					t := toFileInfo(tfi, childFull)
					t.IsSymlink = true
					t.Name = e.Name()
					info = t
				} else {
					info.Size = 0
				}
			}
			if !hasUploadStageSegment(e.Name()) {
				out = append(out, info)
			}
		}
		if err == io.EOF || len(ents) == 0 {
			break
		}
		if err != nil {
			return nil, mapErr(err)
		}
	}
	return out, nil
}

func openRootFile(root *os.Root, name string) (io.ReadSeekCloser, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, mapErr(err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, mapErr(err)
	}
	if st.IsDir() {
		f.Close()
		return nil, errs.New(http.StatusBadRequest, "is_directory", "不能打开目录")
	}
	return f, nil
}

func openRootWriter(root *os.Root, name string, flag int, offset int64, mode fs.FileMode) (io.WriteCloser, error) {
	if name == "." {
		return nil, errs.New(http.StatusBadRequest, "is_directory", "不能写入目录")
	}
	if flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		flag |= os.O_WRONLY
	}
	f, err := root.OpenFile(name, flag, mode)
	if err != nil {
		return nil, mapErr(err)
	}
	return offsetWriter{f: f, offset: offset}, nil
}

type offsetWriter struct {
	f      *os.File
	offset int64
}

func (w offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	w.offset += int64(n)
	return n, err
}

func (w offsetWriter) WriteAt(p []byte, off int64) (int, error) {
	n, err := w.f.WriteAt(p, off)
	if end := off + int64(n); end > w.offset {
		w.offset = end
	}
	return n, err
}

func (w offsetWriter) Close() error { return w.f.Close() }

func chmodRoot(root *os.Root, name string, mode fs.FileMode) error {
	f, err := root.Open(name)
	if err != nil {
		return mapErr(err)
	}
	defer f.Close()
	return mapErr(f.Chmod(mode))
}

func toFileInfo(fi fs.FileInfo, p string) FileInfo {
	info := FileInfo{
		Name:    fi.Name(),
		Path:    p,
		Size:    fi.Size(),
		IsDir:   fi.IsDir(),
		ModTime: fi.ModTime(),
		Mode:    fi.Mode(),
	}
	if info.Name == "." {
		info.Name = ""
	}
	if info.IsDir {
		info.Size = 0
	} else {
		info.MIME = MIMEByName(fi.Name())
	}
	fillSys(&info, fi)
	if info.UID >= 0 {
		info.Owner = lookupUser(info.UID)
	}
	return info
}

// MIMEByName 按扩展名推断 MIME 类型（未知时 application/octet-stream）。
func MIMEByName(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext == "" {
		return "application/octet-stream"
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	switch ext {
	case ".md", ".py", ".go", ".sh", ".yaml", ".yml", ".toml", ".ini", ".log", ".ipynb", ".r", ".jl", ".c", ".h", ".cpp", ".java", ".ts", ".tsx", ".jsx", ".sql":
		return "text/plain; charset=utf-8"
	case ".flac":
		return "audio/flac"
	case ".mkv":
		return "video/x-matroska"
	}
	return "application/octet-stream"
}

var userCache sync.Map // uid -> username

func lookupUser(uid int) string {
	if v, ok := userCache.Load(uid); ok {
		return v.(string)
	}
	name := ""
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		name = u.Username
	}
	userCache.Store(uid, name)
	return name
}

// mapErr 把 os.Root / 文件系统错误映射为统一错误。
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var e *errs.Error
	if errors.As(err, &e) {
		return err
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "path escapes") || strings.Contains(msg, "escapes from parent"):
		return errs.New(http.StatusForbidden, errs.CodePathEscape, "路径越出存储根目录").Wrap(err)
	case errors.Is(err, fs.ErrNotExist):
		return errs.NotFound("文件或目录不存在").Wrap(err)
	case errors.Is(err, fs.ErrExist):
		return errs.AlreadyExists("文件或目录已存在").Wrap(err)
	case errors.Is(err, fs.ErrPermission):
		return errs.Forbidden("存储拒绝访问").Wrap(err)
	case strings.Contains(msg, "directory not empty"):
		return errs.Conflict("目录非空").Wrap(err)
	case strings.Contains(msg, "not a directory"):
		return errs.New(http.StatusBadRequest, "not_a_directory", "不是目录").Wrap(err)
	case strings.Contains(msg, "is a directory"):
		return errs.New(http.StatusBadRequest, "is_directory", "目标是目录").Wrap(err)
	case strings.Contains(msg, "too many levels of symbolic links"):
		return errs.New(http.StatusForbidden, errs.CodePathEscape, "符号链接无效").Wrap(err)
	}
	return err
}
