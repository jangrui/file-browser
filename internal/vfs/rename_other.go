//go:build !linux && !darwin

package vfs

import (
	"context"
	"os"

	"filebrowser/internal/core/errs"
)

func renameNoReplaceAt(context.Context, *os.Root, *os.Root, string, string, string, string) error {
	return errs.NotSupported("当前平台不支持经过安全边界校验的回收站恢复")
}
