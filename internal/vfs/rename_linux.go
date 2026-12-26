//go:build linux

package vfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"filebrowser/internal/core/errs"
)

type renameOps struct {
	renameat2 func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error
	fstatat   func(dirfd int, path string, stat *unix.Stat_t, flags int) error
	linkat    func(olddirfd int, oldpath string, newdirfd int, newpath string, flags int) error
	unlinkat  func(dirfd int, path string, flags int) error
	renameat  func(olddirfd int, oldpath string, newdirfd int, newpath string) error
}

var defaultRenameOps = renameOps{
	renameat2: unix.Renameat2,
	fstatat:   unix.Fstatat,
	linkat:    unix.Linkat,
	unlinkat:  unix.Unlinkat,
	renameat:  unix.Renameat,
}

func renameNoReplaceAt(ctx context.Context, oldRoot, newBoundary *os.Root, oldParent, newParent, oldName, newName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateRenameComponent(oldName); err != nil {
		return err
	}
	if err := validateRenameComponent(newName); err != nil {
		return err
	}
	oldRootFile, err := oldRoot.Open(".")
	if err != nil {
		return mapErr(err)
	}
	defer oldRootFile.Close()
	oldfd, err := openParentDir(int(oldRootFile.Fd()), oldParent)
	if err != nil {
		return err
	}
	defer unix.Close(oldfd)
	newBoundaryFile, err := newBoundary.Open(".")
	if err != nil {
		return mapErr(err)
	}
	defer newBoundaryFile.Close()
	newfd, err := openParentDir(int(newBoundaryFile.Fd()), newParent)
	if err != nil {
		return err
	}
	defer unix.Close(newfd)
	return renameNoReplaceWithOps(ctx, oldfd, oldName, newfd, newName, defaultRenameOps)
}

func renameNoReplaceWithOps(ctx context.Context, oldfd int, oldName string, newfd int, newName string, ops renameOps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := ops.renameat2(oldfd, oldName, newfd, newName, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return errs.AlreadyExists("恢复目标已存在")
	}
	if isRenameNoReplaceUnsupported(err) {
		return renameNoReplaceFallback(ctx, oldfd, oldName, newfd, newName, ops)
	}
	return mapErr(err)
}

func isRenameNoReplaceUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
}

// renameNoReplaceFallback 在文件系统不支持 RENAME_NOREPLACE（如 NFSv4.2 返回 EINVAL）时执行不覆盖回退。
// 非目录使用 linkat+unlinkat 保持原子不覆盖语义（不跟随符号链接）；目录无法硬链接，先做 lstat 校验再 renameat。
func renameNoReplaceFallback(ctx context.Context, oldfd int, oldName string, newfd int, newName string, ops renameOps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := ops.fstatat(oldfd, oldName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return mapErr(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if err := ops.linkat(oldfd, oldName, newfd, newName, 0); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return errs.AlreadyExists("恢复目标已存在")
			}
			// 硬链接失败时不退回可能覆盖目标的 renameat。
			return mapErr(err)
		}
		if err := ops.unlinkat(oldfd, oldName, 0); err != nil {
			_ = ops.unlinkat(newfd, newName, 0)
			return mapErr(err)
		}
		return nil
	}
	var dstStat unix.Stat_t
	err := ops.fstatat(newfd, newName, &dstStat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return errs.AlreadyExists("恢复目标已存在")
	}
	if !errors.Is(err, unix.ENOENT) {
		return mapErr(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ops.renameat(oldfd, oldName, newfd, newName); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.ENOTDIR) {
			return errs.AlreadyExists("恢复目标已存在")
		}
		return mapErr(err)
	}
	return nil
}

func openParentDir(rootfd int, parent string) (int, error) {
	if parent == "" || parent == "." {
		dup, err := unix.Dup(rootfd)
		if err != nil {
			return -1, mapErr(err)
		}
		unix.CloseOnExec(dup)
		return dup, nil
	}
	parts := strings.Split(parent, "/")
	cur, err := unix.Dup(rootfd)
	if err != nil {
		return -1, mapErr(err)
	}
	unix.CloseOnExec(cur)
	for _, part := range parts {
		if err := validateRenameComponent(part); err != nil {
			unix.Close(cur)
			return -1, err
		}
		next, err := unix.Openat(cur, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(cur)
		if err != nil {
			return -1, mapErr(err)
		}
		cur = next
	}
	return cur, nil
}
