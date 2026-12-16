package sftpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

type requestHandlers struct {
	access         *sessionAccess
	sessionContext context.Context
}

func (h *requestHandlers) currentFS(ctx context.Context) (vfs.UserFS, error) {
	fsys, err := h.access.currentFS(ctx)
	if err != nil {
		return nil, mapSFTPError(err)
	}
	return fsys, nil
}

func (h *requestHandlers) Fileread(req *sftp.Request) (io.ReaderAt, error) {
	p, err := cleanSFTPPath(req.Filepath)
	if err != nil {
		return nil, mapSFTPError(err)
	}
	fsys, err := h.currentFS(req.Context())
	if err != nil {
		return nil, err
	}
	reader, err := fsys.Open(req.Context(), p)
	if err != nil {
		return nil, mapSFTPError(err)
	}
	return reader, nil
}

func (h *requestHandlers) Filewrite(req *sftp.Request) (io.WriterAt, error) {
	p, err := cleanSFTPPath(req.Filepath)
	if err != nil {
		return nil, mapSFTPError(err)
	}
	flags := req.Pflags()
	if flags.Read && flags.Write {
		return nil, unsupportedSFTP("不支持同一句柄同时读写")
	}
	if flags.Append {
		return nil, unsupportedSFTP("暂不支持 SFTP 追加写")
	}
	osFlags := os.O_WRONLY
	if flags.Creat {
		osFlags |= os.O_CREATE
	}
	if flags.Trunc {
		osFlags |= os.O_TRUNC
	}
	if flags.Excl {
		osFlags |= os.O_EXCL
	}
	fsys, err := h.currentFS(req.Context())
	if err != nil {
		return nil, err
	}
	writer, err := fsys.OpenWriter(req.Context(), p, osFlags, 0)
	if err != nil {
		return nil, mapSFTPError(err)
	}
	return writer, nil
}

// OpenFile 明确拒绝同一句柄读写，避免库回退后让读请求看似成功但实际不可用。
func (h *requestHandlers) OpenFile(*sftp.Request) (sftp.WriterAtReaderAt, error) {
	return nil, unsupportedSFTP("不支持同一句柄同时读写")
}

func (h *requestHandlers) Filecmd(req *sftp.Request) error {
	ctx := req.Context()
	fsys, err := h.currentFS(ctx)
	if err != nil {
		return err
	}
	switch req.Method {
	case "Setstat":
		return h.setstat(ctx, fsys, req)
	case "Rename":
		from, err := cleanSFTPPath(req.Filepath)
		if err != nil {
			return mapSFTPError(err)
		}
		to, err := cleanSFTPPath(req.Target)
		if err != nil {
			return mapSFTPError(err)
		}
		if err := fsys.Rename(ctx, from, to); err != nil {
			return mapSFTPError(err)
		}
		return nil
	case "Mkdir":
		p, err := cleanSFTPPath(req.Filepath)
		if err != nil {
			return mapSFTPError(err)
		}
		return mapSFTPError(fsys.Mkdir(ctx, p))
	case "Rmdir", "Remove":
		p, err := cleanSFTPPath(req.Filepath)
		if err != nil {
			return mapSFTPError(err)
		}
		return mapSFTPError(fsys.Remove(ctx, p))
	case "Link", "Symlink":
		return unsupportedSFTP("不支持硬链接或符号链接")
	default:
		return unsupportedSFTP("不支持的 SFTP 文件操作")
	}
}

func (h *requestHandlers) setstat(ctx context.Context, fsys vfs.UserFS, req *sftp.Request) error {
	flags := req.AttrFlags()
	if flags.Size || flags.Permissions || flags.UidGid {
		return unsupportedSFTP("不支持设置文件大小、权限或任意 UID/GID")
	}
	if !flags.Acmodtime {
		return unsupportedSFTP("SETSTAT 未包含可支持的修改时间")
	}
	p, err := cleanSFTPPath(req.Filepath)
	if err != nil {
		return mapSFTPError(err)
	}
	attrs := req.Attributes()
	if attrs == nil {
		return unsupportedSFTP("读取 SFTP 文件属性失败")
	}
	atime := time.Unix(int64(attrs.Atime), 0)
	mtime := time.Unix(int64(attrs.Mtime), 0)
	return mapSFTPError(fsys.Chtimes(ctx, p, atime, mtime))
}

func (h *requestHandlers) Filelist(req *sftp.Request) (sftp.ListerAt, error) {
	p, err := cleanSFTPPath(req.Filepath)
	if err != nil {
		return nil, mapSFTPError(err)
	}
	fsys, err := h.currentFS(req.Context())
	if err != nil {
		return nil, err
	}
	switch req.Method {
	case "List":
		infos, err := fsys.ReadDir(req.Context(), p)
		if err != nil {
			return nil, mapSFTPError(err)
		}
		items := make([]os.FileInfo, 0, len(infos))
		for i := range infos {
			items = append(items, newSFTPFileInfo(infos[i]))
		}
		return &fileInfoList{items: items}, nil
	case "Stat", "Lstat":
		info, err := fsys.Stat(req.Context(), p)
		if err != nil {
			return nil, mapSFTPError(err)
		}
		return &fileInfoList{items: []os.FileInfo{newSFTPFileInfo(info)}}, nil
	case "Readlink":
		return nil, unsupportedSFTP("不支持符号链接")
	default:
		return nil, unsupportedSFTP("不支持的 SFTP 列表操作")
	}
}

func (h *requestHandlers) Readlink(string) (string, error) {
	return "", unsupportedSFTP("不支持符号链接")
}

func (h *requestHandlers) RealPath(name string) (string, error) {
	p, err := cleanSFTPPath(name)
	if err != nil {
		return "", mapSFTPError(err)
	}
	ctx := h.sessionContext
	if ctx == nil {
		ctx = context.Background()
	}
	fsys, err := h.currentFS(ctx)
	if err != nil {
		return "", err
	}
	if _, err := fsys.Resolve(ctx, p); err != nil {
		return "", mapSFTPError(err)
	}
	return p, nil
}

type fileInfoList struct {
	items []os.FileInfo
}

func (l *fileInfoList) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l.items)) {
		return 0, io.EOF
	}
	n := copy(dst, l.items[offset:])
	if int(offset)+n >= len(l.items) {
		return n, io.EOF
	}
	return n, nil
}

type sftpFileInfo struct {
	info vfs.FileInfo
}

func newSFTPFileInfo(info vfs.FileInfo) sftpFileInfo {
	return sftpFileInfo{info: info}
}

func (i sftpFileInfo) Name() string {
	if i.info.Name != "" {
		return i.info.Name
	}
	name := path.Base(i.info.Path)
	if name == "." || name == "" {
		return "/"
	}
	return name
}

func (i sftpFileInfo) Size() int64 {
	if i.info.IsDir {
		return 0
	}
	return i.info.Size
}

func (i sftpFileInfo) Mode() os.FileMode {
	mode := i.info.Mode.Perm()
	if i.info.IsDir {
		return os.ModeDir | mode
	}
	if mode == 0 {
		return 0o644
	}
	return mode
}

func (i sftpFileInfo) ModTime() time.Time { return i.info.ModTime }
func (i sftpFileInfo) IsDir() bool        { return i.info.IsDir }
func (i sftpFileInfo) Sys() any           { return nil }
func (i sftpFileInfo) Uid() uint32 {
	if i.info.UID < 0 {
		return 0
	}
	return uint32(i.info.UID)
}
func (i sftpFileInfo) Gid() uint32 {
	if i.info.GID < 0 {
		return 0
	}
	return uint32(i.info.GID)
}

func cleanSFTPPath(p string) (string, error) {
	if strings.ContainsRune(p, '\\') || strings.ContainsRune(p, '\x00') {
		return "", errs.New(400, errs.CodeInvalidPath, "SFTP 路径包含非法字符")
	}
	cleaned, err := vfs.CleanPath(p)
	if err != nil {
		return "", err
	}
	return cleaned, nil
}

func unsupportedSFTP(message string) error {
	return fmt.Errorf("%w: %s", sftp.ErrSSHFxOpUnsupported, message)
}

func mapSFTPError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return err
	}
	e := errs.As(err)
	message := e.Message
	if message == "" {
		message = "SFTP 操作失败"
	}
	switch e.Code {
	case errs.CodeNotFound:
		return fmt.Errorf("%w: %s", sftp.ErrSSHFxNoSuchFile, message)
	case errs.CodeForbidden, errs.CodePermissionDenied, errs.CodeReadOnly,
		errs.CodeUnauthorized, errs.CodeInvalidCredentials, errs.CodeMFARequired,
		errs.CodeCSRF, errs.CodeRejected, errs.CodePathEscape:
		return fmt.Errorf("%w: %s", sftp.ErrSSHFxPermissionDenied, message)
	case errs.CodeNotSupported:
		return fmt.Errorf("%w: %s", sftp.ErrSSHFxOpUnsupported, message)
	case errs.CodeAlreadyExists, errs.CodeConflict, errs.CodePreconditionFailed,
		errs.CodeTooLarge, errs.CodeQuotaExceeded, errs.CodeInvalidPath,
		errs.CodeInvalidName, errs.CodeBadRequest:
		return fmt.Errorf("%w: %s", sftp.ErrSSHFxFailure, message)
	default:
		return fmt.Errorf("%w: %s", sftp.ErrSSHFxFailure, message)
	}
}
