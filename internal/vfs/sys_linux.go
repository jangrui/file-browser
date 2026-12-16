package vfs

import (
	"io/fs"
	"strconv"
	"syscall"
	"time"
)

func fillSys(info *FileInfo, fi fs.FileInfo) {
	info.UID, info.GID = -1, -1
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		info.UID, info.GID = int(st.Uid), int(st.Gid)
		if fi.Mode().IsRegular() {
			// 不使用设备号：共享 NFS 在不同节点上的设备号可以不同。
			info.PublicationID = "local:" + strconv.FormatUint(st.Ino, 10) + ":" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
		}
		info.CTime = time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
}

// deviceID 返回文件所在文件系统的设备号。
func deviceID(fi fs.FileInfo) (uint64, bool) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), true
	}
	return 0, false
}
