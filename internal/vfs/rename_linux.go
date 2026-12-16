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
	if err := ctx.Err(); err != nil {
		return err
	}
	err = unix.Renameat2(oldfd, oldName, newfd, newName, unix.RENAME_NOREPLACE)
	if errors.Is(err, fs.ErrExist) {
		return errs.AlreadyExists("恢复目标已存在")
	}
	return mapErr(err)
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
