//go:build unix

package core

import "syscall"

// 文件和目录权限由 VFS 显式设置；进程掩码额外限制其他新建文件。
func applyUmask(mask int) { syscall.Umask(mask) }
