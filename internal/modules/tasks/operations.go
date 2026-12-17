package tasks

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

// 解压安全默认边界；用户只能在这些默认值以内收紧。
const (
	defaultMaxExtractBytes = 8 << 30
	defaultMaxFiles        = 100000
	defaultMaxRatio        = 1000
	maxArchiveMetadata     = 64 << 20
)

type archiveEntry struct {
	name   string
	source string
	size   int64
	isDir  bool
}

type extractLimits struct {
	maxBytes int64
	maxFiles int
	maxRatio float64
}

// runCopyMove 逐源调用 UserFS.Copy/Rename，每个源是一个真实进度单位。
func (m *Module) runCopyMove(ctx context.Context, ufs vfs.UserFS, req *CreateRequest, opts taskOptions, task *Task, move bool) error {
	copyToDirectory := !move && opts.CopyToDirectory
	if copyToDirectory {
		info, err := ufs.Stat(ctx, req.Dest)
		if err != nil {
			return err
		}
		if !info.IsDir {
			return errs.Conflict("复制目标必须是已有目录")
		}
		if info.ReadOnly {
			return errs.PermissionDenied("目标目录为只读")
		}
	}
	m.setTotal(ctx, task, int64(len(req.Sources)))
	for _, source := range req.Sources {
		if req.Dest != "" && (source == req.Dest || vfs.IsPathUnder(req.Dest, source)) {
			return errs.BadRequest("目标不能是源自身或其子目录")
		}
		srcInfo, err := ufs.Stat(ctx, source)
		if err != nil {
			return err
		}
		dest := req.Dest
		if copyToDirectory {
			dest = path.Join(dest, path.Base(source))
		} else if info, err := ufs.Stat(ctx, dest); err == nil {
			if info.IsDir && (move || !srcInfo.IsDir) {
				dest = path.Join(dest, path.Base(source))
			} else if !info.IsDir && len(req.Sources) != 1 {
				return errs.Conflict("复制多个源时 dest 必须是目录")
			}
		} else if !move || len(req.Sources) > 1 {
			dest = path.Join(dest, path.Base(source))
		}
		if move {
			if err := ufs.MkdirAll(ctx, path.Dir(dest)); err != nil {
				return err
			}
			err = ufs.Rename(ctx, source, dest)
		} else {
			err = ufs.Copy(ctx, source, dest, vfs.CopyOptions{Overwrite: opts.Overwrite, NoMerge: copyToDirectory})
		}
		if err != nil {
			return err
		}
		if err := m.advance(ctx, task); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// runDelete 递归删除并按源计数。
func (m *Module) runDelete(ctx context.Context, ufs vfs.UserFS, req *CreateRequest, task *Task) error {
	m.setTotal(ctx, task, int64(len(req.Sources)))
	for _, source := range req.Sources {
		if err := ufs.RemoveAll(ctx, source); err != nil {
			return err
		}
		if err := m.advance(ctx, task); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func archiveFormat(dest string, requested string) string {
	if requested != "" {
		return requested
	}
	lower := strings.ToLower(dest)
	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		return "tar.gz"
	}
	if strings.HasSuffix(lower, ".tar") {
		return "tar"
	}
	return "zip"
}

func archiveRootName(source string) string {
	base := path.Base(source)
	if root := strings.TrimSuffix(base, path.Ext(base)); root != "" {
		return root
	}
	return base
}

func archiveRel(root, p string, isDir bool) (string, error) {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", errs.BadRequest("归档路径无效")
	}
	rel = path.Clean(rel)
	if rel == "." {
		if isDir {
			return "", nil
		}
		return path.Base(p), nil
	}
	if rel == ".." || strings.HasPrefix(rel, "../") || strings.Contains(rel, "\\") {
		return "", errs.New(400, errs.CodeInvalidPath, "归档路径越界")
	}
	return rel, nil
}

// runCompress 先用 UserFS.Walk 收集归档条目，再流式读取文件并写入 VFS。
func (m *Module) runCompress(ctx context.Context, ufs vfs.UserFS, req *CreateRequest, opts taskOptions, task *Task) error {
	format := archiveFormat(req.Dest, opts.ArchiveFormat)
	var files []archiveEntry
	for _, source := range req.Sources {
		if _, err := ufs.Stat(ctx, source); err != nil {
			return err
		}
		root := archiveRootName(source)
		walkErr := vfs.Walk(ctx, ufs, source, func(p string, fi vfs.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, relErr := archiveRel(source, p, fi.IsDir)
			if relErr != nil {
				return relErr
			}
			if fi.IsSymlink {
				return nil
			}
			if len(files) >= defaultMaxFiles {
				return errs.TooLarge("压缩条目数超过上限")
			}
			files = append(files, archiveEntry{name: path.Join(root, rel), source: p, size: fi.Size, isDir: fi.IsDir})
			return nil
		})
		if walkErr != nil {
			return walkErr
		}
	}
	m.setTotal(ctx, task, int64(len(files))+1)
	if info, err := ufs.Stat(ctx, req.Dest); err == nil && info.IsDir {
		return errs.Conflict("压缩目标是一个目录")
	}
	writer, err := ufs.Create(ctx, req.Dest, vfs.CreateOptions{Overwrite: opts.Overwrite, Size: -1, MkdirAll: true})
	if err != nil {
		return err
	}
	if err := writeArchive(ctx, writer, format, ufs, files, task, m.advance); err != nil {
		_ = writer.Abort()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return m.advance(ctx, task)
}

func writeArchive(ctx context.Context, out io.Writer, format string, ufs vfs.UserFS, files []archiveEntry, task *Task, advance func(context.Context, *Task) error) error {
	if format == "zip" {
		zw := zip.NewWriter(out)
		for _, file := range files {
			if err := addZipEntry(ctx, zw, ufs, file, task, advance); err != nil {
				_ = zw.Close()
				return err
			}
		}
		return zw.Close()
	}
	if format == "tar" {
		tw := tar.NewWriter(out)
		for _, file := range files {
			if err := addTarEntry(ctx, tw, ufs, file, task, advance); err != nil {
				_ = tw.Close()
				return err
			}
		}
		return tw.Close()
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for _, file := range files {
		if err := addTarEntry(ctx, tw, ufs, file, task, advance); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
}

func addZipEntry(ctx context.Context, zw *zip.Writer, ufs vfs.UserFS, file archiveEntry, task *Task, advance func(context.Context, *Task) error) error {
	if file.isDir {
		hdr := &zip.FileHeader{Name: file.name + "/", Method: zip.Store}
		hdr.SetMode(fs.ModeDir | 0o750)
		if _, err := zw.CreateHeader(hdr); err != nil {
			return errs.Internal(err)
		}
		return advance(ctx, task)
	}
	src, err := ufs.Open(ctx, file.source)
	if err != nil {
		return err
	}
	defer src.Close()
	hdr := &zip.FileHeader{Name: file.name, Method: zip.Deflate, UncompressedSize64: uint64(file.size)}
	entry, err := zw.CreateHeader(hdr)
	if err != nil {
		return errs.Internal(err)
	}
	if _, err := vfs.CopyStream(ctx, entry, src, nil); err != nil {
		return err
	}
	return advance(ctx, task)
}

func addTarEntry(ctx context.Context, tw *tar.Writer, ufs vfs.UserFS, file archiveEntry, task *Task, advance func(context.Context, *Task) error) error {
	if file.isDir {
		hdr := &tar.Header{Name: file.name + "/", Mode: 0o750, Typeflag: tar.TypeDir, Format: tar.FormatPAX}
		if err := tw.WriteHeader(hdr); err != nil {
			return errs.Internal(err)
		}
		return advance(ctx, task)
	}
	src, err := ufs.Open(ctx, file.source)
	if err != nil {
		return err
	}
	defer src.Close()
	hdr := &tar.Header{Name: file.name, Size: file.size, Mode: 0o640, Format: tar.FormatPAX}
	if err := tw.WriteHeader(hdr); err != nil {
		return errs.Internal(err)
	}
	if _, err := vfs.CopyStream(ctx, tw, src, nil); err != nil {
		return err
	}
	return advance(ctx, task)
}

// runExtract 拒绝多包任务，先整体检查安全边界，再通过 UserFS 写出每个条目。
func (m *Module) runExtract(ctx context.Context, ufs vfs.UserFS, req *CreateRequest, opts taskOptions, task *Task) error {
	if len(req.Sources) != 1 {
		return errs.BadRequest("解压任务只能包含一个压缩包")
	}
	source := req.Sources[0]
	reader, err := ufs.Open(ctx, source)
	if err != nil {
		return err
	}
	defer reader.Close()
	format := archiveFormat(source, opts.ArchiveFormat)
	dest := req.Dest
	if dest == "" {
		dest = path.Join(path.Dir(source), strings.TrimSuffix(path.Base(source), path.Ext(source)))
	}
	if dest == source || vfs.IsPathUnder(source, dest) || vfs.IsPathUnder(dest, source) {
		return errs.BadRequest("解压目标不能覆盖压缩包")
	}
	limits := extractionLimits(opts)
	compressed := reader.Info().Size
	switch format {
	case "zip":
		return m.extractZIP(ctx, ufs, reader, dest, opts, task, limits)
	case "tar", "tar.gz":
		count, err := scanTAR(ctx, format, reader, compressed, limits, nil)
		if err != nil {
			return err
		}
		m.setTotal(ctx, task, int64(count))
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			return errs.Internal(err)
		}
		_, err = scanTAR(ctx, format, reader, compressed, limits, func(hdr *tar.Header, tr io.Reader) error {
			target, err := vfs.Join(dest, hdr.Name)
			if err != nil {
				return err
			}
			if hdr.Typeflag == tar.TypeDir {
				err = ufs.MkdirAll(ctx, target)
			} else {
				err = copyArchiveStream(ctx, ufs, target, hdr.Size, tr, opts)
			}
			if err != nil {
				return err
			}
			return m.advance(ctx, task)
		})
		return err
	default:
		return errs.BadRequest("不支持的压缩格式")
	}
}

func extractionLimits(opts taskOptions) extractLimits {
	limits := extractLimits{
		maxBytes: defaultMaxExtractBytes, maxFiles: defaultMaxFiles, maxRatio: defaultMaxRatio,
	}
	if opts.MaxExtractBytes > 0 {
		limits.maxBytes = min(limits.maxBytes, opts.MaxExtractBytes)
	}
	if opts.MaxFiles > 0 {
		limits.maxFiles = min(limits.maxFiles, opts.MaxFiles)
	}
	if opts.MaxRatio > 0 {
		limits.maxRatio = min(limits.maxRatio, opts.MaxRatio)
	}
	return limits
}

type extractScan struct {
	extractLimits
	compressed int64
	count      int
	total      int64
}

func (s *extractScan) add(size int64) error {
	if s.count >= s.maxFiles {
		return errs.TooLarge("解压文件数超过上限")
	}
	if size < 0 || size > s.maxBytes-s.total {
		return errs.TooLarge("解压总大小超过上限")
	}
	s.count++
	s.total += size
	if s.compressed > 0 && float64(s.total)/float64(s.compressed) > s.maxRatio {
		return errs.TooLarge("解压压缩比超过上限")
	}
	return nil
}

type zipArchiveReader struct {
	ctx context.Context
	io.ReaderAt
	readingDirectory bool
	remaining        int
	limitHit         bool
}

func (r *zipArchiveReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.readingDirectory {
		if len(p) > r.remaining {
			r.limitHit = true
			return 0, errs.TooLarge("ZIP 目录元数据超过上限")
		}
		r.remaining -= len(p)
	}
	return r.ReaderAt.ReadAt(p, off)
}

func (m *Module) extractZIP(ctx context.Context, ufs vfs.UserFS, reader vfs.Reader, dest string, opts taskOptions, task *Task, limits extractLimits) error {
	compressed := reader.Info().Size
	input := &zipArchiveReader{ctx: ctx, ReaderAt: reader, readingDirectory: true, remaining: maxArchiveMetadata + 128<<10}
	if err := checkZIPDirectory(input, compressed, limits.maxFiles); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	input.remaining = maxArchiveMetadata + 128<<10
	zr, err := zip.NewReader(input, compressed)
	if err := ctx.Err(); err != nil {
		return err
	}
	if input.limitHit {
		return errs.TooLarge("ZIP 目录元数据超过上限")
	}
	if err != nil {
		return errs.BadRequest("无效 ZIP 压缩包")
	}
	input.readingDirectory = false
	scan := extractScan{extractLimits: limits, compressed: compressed}
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.UncompressedSize64 > uint64(limits.maxBytes) {
			return errs.TooLarge("ZIP 条目大小超过上限")
		}
		if err := scan.add(int64(f.UncompressedSize64)); err != nil {
			return err
		}
		if err := safeEntryName(f.Name, f.Mode()); err != nil {
			return err
		}
	}
	m.setTotal(ctx, task, int64(scan.count))
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, err := vfs.Join(dest, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			err = ufs.MkdirAll(ctx, target)
		} else {
			err = copyArchiveEntry(ctx, ufs, target, f, opts)
		}
		if err != nil {
			return err
		}
		if err := m.advance(ctx, task); err != nil {
			return err
		}
	}
	return nil
}

type archiveContextReader struct {
	ctx context.Context
	io.Reader
}

func (r archiveContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func scanTAR(ctx context.Context, format string, input io.Reader, compressed int64, limits extractLimits, visit func(*tar.Header, io.Reader) error) (int, error) {
	var payload io.Reader = archiveContextReader{ctx, input}
	if format == "tar.gz" {
		gz, err := gzip.NewReader(payload)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, errs.BadRequest("无效 gzip 压缩包")
		}
		defer gz.Close()
		payload = gz
	}
	// TAR 的头、填充和扩展元数据也消耗解码资源。额外预留固定空间。
	bytesLimit := limits.maxBytes
	if compressed > 0 && float64(compressed)*limits.maxRatio < float64(bytesLimit) {
		bytesLimit = int64(float64(compressed) * limits.maxRatio)
	}
	bounded := &io.LimitedReader{R: archiveContextReader{ctx, payload}, N: bytesLimit + maxArchiveMetadata}
	tr := tar.NewReader(bounded)
	scan := extractScan{extractLimits: limits, compressed: compressed}
	for {
		hdr, err := tr.Next()
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if bounded.N == 0 {
			return 0, errs.TooLarge("TAR 解码大小超过上限")
		}
		if errors.Is(err, io.EOF) {
			return scan.count, nil
		}
		if err != nil {
			return 0, errs.BadRequest("无效 TAR 压缩包")
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA && hdr.Typeflag != tar.TypeDir {
			return 0, errs.New(400, errs.CodeNotSupported, "压缩包含不支持的特殊条目")
		}
		if err := scan.add(hdr.Size); err != nil {
			return 0, err
		}
		if err := safeEntryName(hdr.Name, hdr.FileInfo().Mode()); err != nil {
			return 0, err
		}
		if visit != nil {
			if err := visit(hdr, tr); err != nil {
				return 0, err
			}
		}
	}
}

func safeEntryName(name string, mode fs.FileMode) error {
	if name == "" || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return errs.New(400, errs.CodeInvalidPath, "压缩包含非法路径")
	}
	if strings.HasPrefix(name, "/") {
		return errs.New(400, errs.CodeInvalidPath, "压缩包含越界路径")
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "." || segment == ".." {
			return errs.New(400, errs.CodeInvalidPath, "压缩包含越界路径")
		}
	}
	if len(name) > 1 && name[1] == ':' {
		return errs.New(400, errs.CodeInvalidPath, "压缩包含越界路径")
	}
	if mode&(fs.ModeSymlink|fs.ModeDevice|fs.ModeCharDevice|fs.ModeNamedPipe|fs.ModeSocket) != 0 {
		return errs.New(400, errs.CodeNotSupported, "压缩包含不支持的特殊条目")
	}
	return nil
}

func copyArchiveEntry(ctx context.Context, ufs vfs.UserFS, target string, f *zip.File, opts taskOptions) error {
	rc, err := f.Open()
	if err != nil {
		return errs.BadRequest("无法读取 ZIP 条目")
	}
	defer rc.Close()
	return copyArchiveStream(ctx, ufs, target, int64(f.UncompressedSize64), rc, opts)
}

func copyArchiveStream(ctx context.Context, ufs vfs.UserFS, target string, size int64, r io.Reader, opts taskOptions) error {
	if size < 0 {
		return errs.BadRequest("压缩条目大小无效")
	}
	writer, err := ufs.Create(ctx, target, vfs.CreateOptions{Overwrite: opts.Overwrite, Size: size, MkdirAll: true})
	if err != nil {
		return err
	}
	written, err := vfs.CopyStream(ctx, writer, io.LimitReader(r, size+1), nil)
	if err == nil && written > size {
		err = errs.TooLarge("压缩条目实际大小超过声明值")
	}
	if err == nil && written != size {
		err = errs.BadRequest("压缩条目数据长度与声明值不一致")
	}
	if err != nil {
		_ = writer.Abort()
		return err
	}
	return writer.Close()
}
