package vfs

import (
	"context"
	"path"
	"strings"
)

// TrashDirName 是回收站隐藏目录名。它建在与被删文件同一文件系统的最高上级目录下
// （通常是存储根；子目录单独挂载 NFS 等文件系统时是该挂载点），UserFS 不暴露任何含该段的路径。
const TrashDirName = ".fb-trash"

// HasTrashSegment 报告后端或虚拟路径中是否含回收站隐藏目录段。
func HasTrashSegment(name string) bool {
	for _, part := range strings.Split(path.Clean(name), "/") {
		if part == TrashDirName {
			return true
		}
	}
	return false
}

// isTrashItemPath 报告 name 是否位于某个回收站隐藏目录之内（不含隐藏目录本身）。
func isTrashItemPath(name string) bool {
	parts := strings.Split(path.Clean(name), "/")
	for i, part := range parts {
		if part == TrashDirName {
			return i < len(parts)-1
		}
	}
	return false
}

// TrashBaser 由能区分底层文件系统的后端实现：返回回收站隐藏目录应建在哪个目录下，
// 使“移入回收站”始终是同一文件系统内的原子 rename。
type TrashBaser interface {
	TrashBase(ctx context.Context, name string) (string, error)
}

// TrashBase 实现 TrashBaser：返回与 name 同一文件系统、离存储根最近的上级目录。
// 无法取得设备号时返回存储根 "."。
func (l *Local) TrashBase(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	n, err := cleanBackendPath(name)
	if err != nil {
		return "", err
	}
	fi, err := l.root.Lstat(n)
	if err != nil {
		return "", mapErr(err)
	}
	dev, ok := deviceID(fi)
	if !ok || n == "." {
		return ".", nil
	}
	cur := "."
	parent := path.Dir(n)
	var parts []string
	if parent != "." {
		parts = strings.Split(parent, "/")
	}
	for i := 0; ; i++ {
		info, err := l.root.Lstat(cur)
		if err != nil {
			return "", mapErr(err)
		}
		if d, ok := deviceID(info); ok && d == dev {
			return cur, nil
		}
		if i == len(parts) {
			// 源本身是挂载点：返回其父目录，由后续 rename 报告真实错误。
			return parent, nil
		}
		cur = path.Join(cur, parts[i])
	}
}
