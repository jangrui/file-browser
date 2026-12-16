package vfs

import (
	"context"
	"path"
	"strings"

	"filebrowser/internal/core/errs"
)

// restoreFromTrash 在同一 storage root 内，以固定父目录 fd 执行无覆盖原子恢复。
// sourceRoot 必须包含 .fb-trash，destinationRoot 是本次 UserFS 解析得到的受限边界。
func (l *Local) restoreFromTrash(ctx context.Context, source, destination, destinationRoot string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := cleanBackendPath(source)
	if err != nil {
		return err
	}
	dst, err := cleanBackendPath(destination)
	if err != nil {
		return err
	}
	root, err := cleanBackendPath(destinationRoot)
	if err != nil {
		return err
	}
	if !isTrashItemPath(src) {
		return errs.Forbidden("回收站恢复源不在隐藏目录")
	}
	if dst == root || !isUnderBackendRoot(dst, root) {
		return errs.Forbidden("回收站恢复目标越出挂载边界")
	}
	if HasTrashSegment(dst) {
		return errs.Forbidden("不能恢复到回收站隐藏目录")
	}
	if src == dst || path.Dir(src) == dst {
		return errs.BadRequest("回收站源与恢复目标冲突")
	}

	// 源从固定 storage root 打开；目标从本次授权的 mount/Scope 边界打开。
	// helper 从两个 dirfd 逐级 O_NOFOLLOW 打开父目录，并持有 fd 直到 rename。
	srcRoot, err := l.root.OpenRoot(".")
	if err != nil {
		return mapErr(err)
	}
	defer srcRoot.Close()
	dstBoundary, err := l.openBoundRoot(root)
	if err != nil {
		return err
	}
	defer dstBoundary.Close()
	dstRel, err := rebaseBackendPath(root, dst)
	if err != nil {
		return err
	}
	return renameNoReplaceAt(ctx, srcRoot, dstBoundary, path.Dir(src), path.Dir(dstRel), path.Base(src), path.Base(dstRel))
}

func validateRenameComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return errs.BadRequest("恢复路径组件无效")
	}
	return nil
}
