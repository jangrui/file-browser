package webdav

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"time"

	"golang.org/x/net/webdav"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

type davFS struct {
	fs vfs.UserFS
}

func (d *davFS) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return davError("mkdir", name, d.fs.Mkdir(ctx, name))
}

func (d *davFS) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clean, err := vfs.CleanPath(name)
	if err != nil {
		return nil, davError("open", name, err)
	}
	info, statErr := d.fs.Stat(ctx, clean)
	if flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		if statErr != nil {
			return nil, davError("open", name, statErr)
		}
		if info.IsDir {
			return &davDirFile{ctx: ctx, fs: d.fs, name: clean, info: info}, nil
		}
		reader, err := d.fs.Open(ctx, clean)
		if err != nil {
			return nil, davError("open", name, err)
		}
		return &davReadFile{fs: d.fs, name: clean, reader: reader, info: reader.Info()}, nil
	}
	if statErr == nil && info.IsDir {
		return nil, davError("open", name, errs.Conflict("目标是一个目录"))
	}
	if statErr != nil && !errs.IsCode(statErr, errs.CodeNotFound) {
		return nil, davError("open", name, statErr)
	}
	writer, err := d.fs.OpenWriter(ctx, clean, flag, 0)
	if err != nil {
		return nil, davError("open", name, err)
	}
	if statErr != nil {
		info = vfs.FileInfo{Name: pathBase(clean), Path: clean, Mode: 0o640}
	}
	return &davWriteFile{ctx: ctx, fs: d.fs, name: clean, writer: writer, info: info}, nil
}

func (d *davFS) RemoveAll(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return davError("remove", name, d.fs.RemoveAll(ctx, name))
}

func (d *davFS) Rename(ctx context.Context, oldName, newName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return davError("rename", oldName, d.fs.Rename(ctx, oldName, newName))
}

func (d *davFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := d.fs.Stat(ctx, name)
	if err != nil {
		return nil, davError("stat", name, err)
	}
	return davFileInfo{info}, nil
}

type davFileInfo struct {
	info vfs.FileInfo
}

func (f davFileInfo) Name() string {
	if f.info.Name != "" {
		return f.info.Name
	}
	return pathBase(f.info.Path)
}
func (f davFileInfo) Size() int64        { return f.info.Size }
func (f davFileInfo) Mode() fs.FileMode  { return f.info.Mode }
func (f davFileInfo) ModTime() time.Time { return f.info.ModTime }
func (f davFileInfo) IsDir() bool        { return f.info.IsDir }
func (f davFileInfo) Sys() any           { return f.info }

type davDirFile struct {
	ctx  context.Context
	fs   vfs.UserFS
	name string
	info vfs.FileInfo

	entries []os.FileInfo
	offset  int
}

func (f *davDirFile) Close() error { return nil }
func (f *davDirFile) Read([]byte) (int, error) {
	return 0, errors.New("不能读取目录内容")
}
func (f *davDirFile) Seek(int64, int) (int64, error) {
	return 0, errors.New("目录不支持 Seek")
}
func (f *davDirFile) Write([]byte) (int, error) {
	return 0, errors.New("目录不可写")
}
func (f *davDirFile) Stat() (os.FileInfo, error) {
	return davFileInfo{f.info}, nil
}
func (f *davDirFile) Readdir(count int) ([]os.FileInfo, error) {
	if f.entries == nil {
		list, err := f.fs.ReadDir(f.ctx, f.name)
		if err != nil {
			return nil, davError("readdir", f.name, err)
		}
		f.entries = make([]os.FileInfo, 0, len(list))
		for _, info := range list {
			f.entries = append(f.entries, davFileInfo{info})
		}
	}
	if f.offset >= len(f.entries) {
		return nil, io.EOF
	}
	if count <= 0 {
		out := append([]os.FileInfo(nil), f.entries[f.offset:]...)
		f.offset = len(f.entries)
		return out, nil
	}
	end := f.offset + count
	if end > len(f.entries) {
		end = len(f.entries)
	}
	out := append([]os.FileInfo(nil), f.entries[f.offset:end]...)
	f.offset = end
	if len(out) == 0 {
		return nil, io.EOF
	}
	return out, nil
}

type davReadFile struct {
	fs     vfs.UserFS
	name   string
	reader vfs.Reader
	info   vfs.FileInfo
}

func (f *davReadFile) Close() error               { return f.reader.Close() }
func (f *davReadFile) Read(p []byte) (int, error) { return f.reader.Read(p) }
func (f *davReadFile) Seek(off int64, whence int) (int64, error) {
	return f.reader.Seek(off, whence)
}
func (f *davReadFile) Write([]byte) (int, error) {
	return 0, errors.New("只读文件不可写")
}
func (f *davReadFile) Stat() (os.FileInfo, error) {
	return davFileInfo{f.info}, nil
}
func (f *davReadFile) Readdir(int) ([]os.FileInfo, error) {
	return nil, errors.New("不是目录")
}

type davWriteFile struct {
	ctx    context.Context
	fs     vfs.UserFS
	name   string
	writer vfs.Writer
	info   vfs.FileInfo

	offset int64
	closed bool
	err    error
}

func (f *davWriteFile) Close() error {
	if f.closed {
		return f.err
	}
	f.closed = true
	if err := f.ctx.Err(); err != nil {
		f.err = errors.Join(err, f.writer.Abort())
		return f.err
	}
	f.err = f.writer.Close()
	return f.err
}
func (f *davWriteFile) Read([]byte) (int, error) {
	return 0, errors.New("写入句柄不支持读取")
}
func (f *davWriteFile) Seek(off int64, whence int) (int64, error) {
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		base = f.offset
	case io.SeekEnd:
		base = f.writer.Written()
	default:
		return 0, errors.New("无效的 Seek 参数")
	}
	next := base + off
	if next < 0 {
		return 0, errors.New("Seek 偏移量为负数")
	}
	f.offset = next
	return next, nil
}
func (f *davWriteFile) Write(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	var (
		n   int
		err error
	)
	if f.offset == f.writer.Written() {
		n, err = f.writer.Write(p)
	} else {
		n, err = f.writer.WriteAt(p, f.offset)
	}
	f.offset += int64(n)
	return n, err
}
func (f *davWriteFile) Stat() (os.FileInfo, error) {
	if f.closed {
		info, err := f.fs.Stat(f.ctx, f.name)
		if err == nil {
			f.info = info
		}
		return davFileInfo{f.info}, err
	}
	info := f.info
	info.Name = pathBase(f.name)
	info.Path = f.name
	info.Size = f.writer.Written()
	info.IsDir = false
	info.ModTime = time.Now().UTC()
	if info.Mode == 0 {
		info.Mode = 0o640
	}
	return davFileInfo{info}, nil
}
func (f *davWriteFile) Readdir(int) ([]os.FileInfo, error) {
	return nil, errors.New("不是目录")
}

func davError(op, name string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errs.IsCode(err, errs.CodeNotFound):
		return &os.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	case errs.IsCode(err, errs.CodeAlreadyExists), errs.IsCode(err, errs.CodeConflict):
		return &os.PathError{Op: op, Path: name, Err: fs.ErrExist}
	case errs.IsCode(err, errs.CodePermissionDenied),
		errs.IsCode(err, errs.CodeForbidden),
		errs.IsCode(err, errs.CodeReadOnly),
		errs.IsCode(err, errs.CodePathEscape):
		return &os.PathError{Op: op, Path: name, Err: fs.ErrPermission}
	}
	if e := errs.As(err); e.Status != http.StatusInternalServerError {
		return err
	}
	return errors.Join(err, fs.ErrInvalid)
}

func pathBase(name string) string {
	if name == "/" || name == "." {
		return ""
	}
	return path.Base(name)
}
