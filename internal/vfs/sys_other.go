//go:build !linux && !darwin

package vfs

import "io/fs"

func fillSys(info *FileInfo, _ fs.FileInfo) {
	info.UID, info.GID = -1, -1
}

func deviceID(fs.FileInfo) (uint64, bool) { return 0, false }
