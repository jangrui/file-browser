package tasks

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"

	"filebrowser/internal/core/errs"
)

// ZIP 的标准库读取器会一次性分配目录。先流式核对目录记录数，并限制其元数据大小。
func checkZIPDirectory(r io.ReaderAt, size int64, maxFiles int) error {
	const (
		endLen       = 22
		endSignature = 0x06054b50
		zip64Locator = 0x07064b50
		zip64End     = 0x06064b50
		fileHeader   = 0x02014b50
		fileHeadLen  = 46
	)
	badZIP := errs.BadRequest("无效 ZIP 压缩包")
	if size < endLen {
		return badZIP
	}
	u16, u32, u64 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32, binary.LittleEndian.Uint64
	tail := make([]byte, min(size, endLen+65535))
	tailStart := size - int64(len(tail))
	if _, err := r.ReadAt(tail, tailStart); err != nil {
		return badZIP
	}
	i := len(tail) - endLen
	for i >= 0 && u32(tail[i:]) != endSignature {
		i--
	}
	if i < 0 || i+endLen+int(u16(tail[i+20:])) > len(tail) {
		return badZIP
	}

	end := tailStart + int64(i)
	count := uint64(u16(tail[i+10:]))
	length := uint64(u32(tail[i+12:]))
	offset := uint64(u32(tail[i+16:]))
	if end >= 20 && (count == 0xffff || length == 0xffffffff || offset == 0xffffffff) {
		var locator [20]byte
		if _, err := r.ReadAt(locator[:], end-20); err != nil {
			return badZIP
		}
		if u32(locator[:]) == zip64Locator && u32(locator[4:]) == 0 && u32(locator[16:]) == 1 {
			pos := u64(locator[8:])
			if end < 76 || pos > uint64(end-76) {
				return badZIP
			}
			var record [56]byte
			if _, err := r.ReadAt(record[:], int64(pos)); err != nil || u32(record[:]) != zip64End {
				return badZIP
			}
			end, count, length, offset = int64(pos), u64(record[32:]), u64(record[40:]), u64(record[48:])
		}
	}
	if count > uint64(maxFiles) {
		return errs.TooLarge("解压文件数超过上限")
	}
	if length > maxArchiveMetadata {
		return errs.TooLarge("ZIP 目录元数据超过上限")
	}
	if length > uint64(end) || offset > uint64(size) {
		return badZIP
	}
	start := end - int64(length)
	var header [fileHeadLen]byte
	// 与 archive/zip 一致，兼容存在前置数据或目录偏移未计入前置数据的归档。
	if uint64(start) > offset && offset+fileHeadLen <= uint64(size) {
		if _, err := r.ReadAt(header[:], int64(offset)); err != nil {
			return badZIP
		}
		if u32(header[:]) == fileHeader {
			start = int64(offset)
		}
	}
	dir := bufio.NewReaderSize(io.NewSectionReader(r, start, min(size-start, maxArchiveMetadata)), 64<<10)
	for scanned := 0; ; scanned++ {
		signature, err := dir.Peek(4)
		if err != nil || u32(signature) != fileHeader {
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if uint16(scanned) != uint16(count) {
				return badZIP
			}
			return nil
		}
		if scanned >= maxFiles {
			return errs.TooLarge("解压文件数超过上限")
		}
		if _, err := io.ReadFull(dir, header[:]); err != nil {
			return badZIP
		}
		extra := int(u16(header[28:])) + int(u16(header[30:])) + int(u16(header[32:]))
		if _, err := dir.Discard(extra); err != nil {
			return badZIP
		}
	}
}
