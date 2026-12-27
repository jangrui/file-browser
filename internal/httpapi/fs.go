package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

var activeTextRequests int
var textRequestMu sync.Mutex

func (m *Module) maxTextSize() int64 {
	limit := m.app.Settings.Int64("httpapi.max_text_size", int64(m.app.Cfg.Upload.MaxTextSize))
	if limit <= 0 {
		limit = 50 << 20
	}
	return limit
}

func (m *Module) maxUploadSize() int64 {
	limit := m.app.Settings.Int64("httpapi.max_small_upload", int64(m.app.Cfg.Upload.ChunkSize))
	if limit <= 0 {
		limit = 16 << 20
	}
	if max := int64(m.app.Cfg.Upload.MaxFileSize); max > 0 && limit > max {
		limit = max
	}
	return limit
}

func (m *Module) maxZipFiles() int {
	n := m.app.Settings.Int("httpapi.max_zip_files", m.app.Cfg.Upload.MaxZipFiles)
	if n <= 0 {
		n = 100000
	}
	return n
}

func (m *Module) maxTreeItems() int {
	n := m.app.Settings.Int("httpapi.max_tree_items", m.app.Cfg.Upload.MaxTreeItems)
	if n <= 0 {
		n = 5000
	}
	return n
}

func (m *Module) handleMounts(w http.ResponseWriter, r *http.Request) {
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	mounts, err := fsys.Mounts(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(mounts, int64(len(mounts))))
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) {
	p, err := pathQuery(r, false)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	items, err := fsys.ReadDir(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	items = filterHidden(r, items)
	sortField := r.URL.Query().Get("sort")
	if sortField == "" {
		sortField = "name"
	}
	desc := strings.EqualFold(r.URL.Query().Get("order"), "desc")
	if !strings.EqualFold(r.URL.Query().Get("order"), "") &&
		!strings.EqualFold(r.URL.Query().Get("order"), "asc") &&
		!strings.EqualFold(r.URL.Query().Get("order"), "desc") {
		fail(w, r, errs.BadRequest("order 只能是 asc 或 desc"))
		return
	}
	switch sortField {
	case "name", "mtime", "modified", "size":
	default:
		fail(w, r, errs.BadRequest("sort 只能是 name、mtime 或 size"))
		return
	}
	offset, limit := pageQuery(r)
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		if desc {
			a, b = b, a
		}
		switch sortField {
		case "mtime", "modified":
			return a.ModTime.Before(b.ModTime)
		case "size":
			return a.Size < b.Size
		default:
			return strings.ToLower(a.Name) < strings.ToLower(b.Name)
		}
	})
	httpx.OK(w, httpx.NewList(httpx.Slice(items, httpx.Page{Page: offset/limit + 1, PageSize: limit}), int64(len(items))))
}

// filterHidden 在请求未带 show_hidden=1 时去掉以 "." 开头的隐藏条目（Web 列表与目录树默认不显示）。
// WebDAV/SFTP 与按路径直接访问不受影响。
func filterHidden(r *http.Request, items []vfs.FileInfo) []vfs.FileInfo {
	if httpx.ShowHidden(r) {
		return items
	}
	out := make([]vfs.FileInfo, 0, len(items))
	for _, item := range items {
		if !strings.HasPrefix(item.Name, ".") {
			out = append(out, item)
		}
	}
	return out
}

func (m *Module) handleStat(w http.ResponseWriter, r *http.Request) {
	p, err := pathQuery(r, true)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	info, err := fsys.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, info)
}

// handleHash 在文件服务内部读取文件并返回 SHA-256。跨站归集复用归档版本时只需要
// 传输摘要，避免为了确认远端未被原地修改而重新下载整个大文件。
func (m *Module) handleHash(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := pathQuery(r, true)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	before, err := fsys.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	if before.IsDir {
		fail(w, r, errs.BadRequest("不能计算目录的 SHA-256"))
		return
	}
	reader, err := fsys.Open(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	opened := reader.Info()
	if opened.IsDir || !sameFileVersionInfo(before, opened) {
		_ = reader.Close()
		fail(w, r, errs.Conflict("文件在打开计算 SHA-256 时发生变化"))
		return
	}
	hash := sha256.New()
	size, readErr := vfs.CopyStream(r.Context(), hash, reader, nil)
	closeErr := reader.Close()
	if readErr != nil {
		fail(w, r, readErr)
		return
	}
	if closeErr != nil {
		fail(w, r, closeErr)
		return
	}
	after, err := fsys.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	if size != before.Size || !sameFileVersionInfo(before, after) {
		fail(w, r, errs.Conflict("文件在计算 SHA-256 时发生变化"))
		return
	}
	httpx.OK(w, map[string]any{"sha256": hex.EncodeToString(hash.Sum(nil)), "size": size, "mod_time": before.ModTime, "ctime": before.CTime})
}

func sameFileVersionInfo(a, b vfs.FileInfo) bool {
	return a.IsDir == b.IsDir && a.Size == b.Size && a.ModTime.Equal(b.ModTime) && a.CTime.Equal(b.CTime)
}

func (m *Module) handleTree(w http.ResponseWriter, r *http.Request) {
	p, err := pathQuery(r, false)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	items, err := fsys.ReadDir(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	items = filterHidden(r, items)
	out := make([]vfs.FileInfo, 0, len(items))
	for _, item := range items {
		if item.IsDir {
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	limit := m.maxTreeItems()
	total := int64(len(out))
	if len(out) > limit {
		out = out[:limit]
	}
	httpx.OK(w, httpx.NewList(out, total))
}

func (m *Module) handleDownload(w http.ResponseWriter, r *http.Request) {
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	paths := r.URL.Query()["path"]
	if len(paths) == 0 {
		fail(w, r, errs.BadRequest("缺少 path 参数"))
		return
	}
	for _, item := range paths {
		if strings.TrimSpace(item) == "" {
			fail(w, r, errs.BadRequest("path 不能为空"))
			return
		}
	}
	if len(paths) > 1 || m.isDirectory(r.Context(), fsys, paths[0]) {
		m.downloadZip(w, r, fsys, paths)
		return
	}
	m.downloadFile(w, r, fsys, paths[0])
}

func (m *Module) isDirectory(ctx context.Context, fsys vfs.UserFS, p string) bool {
	info, err := fsys.Stat(ctx, p)
	return err == nil && info.IsDir
}

func etagFor(info vfs.FileInfo) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%d", info.Path, info.Size, info.ModTime.UnixNano())
	return `"` + hex.EncodeToString(h.Sum(nil)[:16]) + `"`
}

func (m *Module) downloadFile(w http.ResponseWriter, r *http.Request, fsys vfs.UserFS, p string) {
	rd, err := fsys.Open(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rd.Close()
	info := rd.Info()
	if info.IsDir {
		fail(w, r, errs.BadRequest("不能下载目录"))
		return
	}
	m.setDownloadHeaders(w, r, info.Name, info.MIME)
	etag := etagFor(info)
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	start, end, partial, err := parseRangeHeader(r.Header.Get("Range"), info.Size)
	if err != nil {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(info.Size, 10))
		fail(w, r, err)
		return
	}
	if ifRange := r.Header.Get("If-Range"); partial && ifRange != "" &&
		ifRange != etag && ifRange != info.ModTime.UTC().Format(http.TimeFormat) {
		partial = false
	}
	if partial {
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(info.Size, 10))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := rd.Seek(start, io.SeekStart); err != nil {
			m.app.Log.Warn("Range 定位失败", "path", info.Path, "err", err)
			panic(http.ErrAbortHandler)
		}
		_, err = io.CopyN(w, rd, end-start+1)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
		w.WriteHeader(http.StatusOK)
		_, err = io.Copy(w, rd)
	}
	if err != nil {
		m.app.Log.Warn("下载流中断", "path", info.Path, "err", err)
		panic(http.ErrAbortHandler)
	}
}

func parseRangeHeader(value string, size int64) (start, end int64, partial bool, err error) {
	if value == "" {
		return 0, size - 1, false, nil
	}
	if !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") {
		return 0, 0, false, errs.New(http.StatusRequestedRangeNotSatisfiable, "invalid_range", "Range 格式无效")
	}
	startText, endText, ok := strings.Cut(strings.TrimPrefix(value, "bytes="), "-")
	if !ok || startText == "" {
		if n, convErr := strconv.ParseInt(endText, 10, 64); convErr == nil && n > 0 {
			if size <= 0 {
				return 0, 0, false, errs.New(http.StatusRequestedRangeNotSatisfiable, "invalid_range", "Range 超出文件大小")
			}
			if n > size {
				n = size
			}
			return size - n, size - 1, true, nil
		}
		return 0, 0, false, errs.New(http.StatusRequestedRangeNotSatisfiable, "invalid_range", "Range 格式无效")
	}
	start, convErr := strconv.ParseInt(startText, 10, 64)
	if convErr != nil || start < 0 || size <= 0 || start >= size {
		return 0, 0, false, errs.New(http.StatusRequestedRangeNotSatisfiable, "invalid_range", "Range 超出文件大小")
	}
	end = size - 1
	if endText != "" {
		end, convErr = strconv.ParseInt(endText, 10, 64)
		if convErr != nil || end < start {
			return 0, 0, false, errs.New(http.StatusRequestedRangeNotSatisfiable, "invalid_range", "Range 格式无效")
		}
		if end >= size {
			end = size - 1
		}
	}
	return start, end, true, nil
}

func (m *Module) setDownloadHeaders(w http.ResponseWriter, r *http.Request, name, mimeType string) {
	kind := "attachment"
	if httpx.QueryBool(r, "inline") {
		kind = "inline"
	}
	if strings.EqualFold(mimeType, "text/html") || strings.EqualFold(mimeType, "image/svg+xml") ||
		strings.HasPrefix(mimeType, "text/html;") || strings.HasPrefix(mimeType, "image/svg+xml;") {
		kind = "attachment"
		mimeType = "application/octet-stream"
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Disposition", httpx.ContentDisposition(kind, name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Accept-Ranges", "bytes")
}

func (m *Module) downloadZip(w http.ResponseWriter, r *http.Request, fsys vfs.UserFS, paths []string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	entries, err := m.collectZipEntries(ctx, fsys, paths)
	if err != nil {
		fail(w, r, err)
		return
	}
	name := "files.zip"
	if len(paths) == 1 {
		name = path.Base(strings.TrimSuffix(paths[0], "/")) + ".zip"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", httpx.ContentDisposition("attachment", name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	pr, pw := io.Pipe()
	zw := zip.NewWriter(pw)
	go func() {
		err := m.writeZip(ctx, zw, fsys, entries)
		if closeErr := zw.Close(); err == nil {
			err = closeErr
		}
		_ = pw.CloseWithError(err)
	}()
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, pr); err != nil {
		m.app.Log.Warn("zip 下载流中断", "err", err)
		panic(http.ErrAbortHandler)
	}
	_ = pr.Close()
}

type zipEntry struct {
	Name string
	Info vfs.FileInfo
}

func (m *Module) collectZipEntries(ctx context.Context, fsys vfs.UserFS, paths []string) ([]zipEntry, error) {
	limit := m.maxZipFiles()
	count := 0
	seen := map[string]bool{}
	var entries []zipEntry
	for _, p := range paths {
		clean, err := vfs.CleanPath(p)
		if err != nil {
			return nil, err
		}
		err = vfs.Walk(ctx, fsys, clean, func(_ string, info vfs.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if clean == "/" && info.Path == "/" {
				return nil
			}
			if info.IsSymlink {
				return errs.Forbidden("打包下载不支持符号链接：%s", info.Path)
			}
			rel := strings.TrimPrefix(strings.TrimPrefix(info.Path, clean), "/")
			if clean == "/" {
				rel = strings.TrimPrefix(info.Path, "/")
			} else if rel == "" {
				rel = path.Base(clean)
			}
			rel = strings.TrimPrefix(rel, "/")
			if seen[rel] {
				if info.IsDir {
					return nil
				}
				return errs.Conflict("打包内容存在同名路径：%s", rel)
			}
			if !info.IsDir {
				count++
				if count > limit {
					return errs.TooLarge("打包文件数超过上限 %d", limit)
				}
			}
			seen[rel] = true
			entries = append(entries, zipEntry{Name: rel, Info: info})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func (m *Module) writeZip(ctx context.Context, zw *zip.Writer, fsys vfs.UserFS, entries []zipEntry) error {
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name
		if entry.Info.IsDir {
			name += "/"
			_, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: entry.Info.ModTime})
			if err != nil {
				return err
			}
			continue
		}
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: entry.Info.ModTime}
		hdr.SetMode(entry.Info.Mode)
		dst, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		rd, err := fsys.Open(ctx, entry.Info.Path)
		if err != nil {
			return err
		}
		_, err = vfs.CopyStream(ctx, dst, rd, nil)
		cerr := rd.Close()
		if err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) handleReadContent(w http.ResponseWriter, r *http.Request) {
	p, err := pathQuery(r, true)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	info, err := fsys.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	if info.IsDir {
		fail(w, r, errs.BadRequest("目录不能作为文本读取"))
		return
	}
	limit := m.maxTextSize()
	if info.Size > limit {
		fail(w, r, errs.TooLarge("文件超过文本读取上限 %d 字节", limit))
		return
	}
	if !isTextFile(info) {
		fail(w, r, errs.New(http.StatusUnsupportedMediaType, "not_text", "该文件不是受支持的文本格式"))
		return
	}
	if !textRequestSlot() {
		fail(w, r, errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "文本读取请求过多"))
		return
	}
	defer releaseTextRequestSlot()
	rd, err := fsys.Open(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rd.Close()
	data, err := io.ReadAll(io.LimitReader(rd, limit+1))
	if err != nil {
		fail(w, r, err)
		return
	}
	if int64(len(data)) > limit {
		fail(w, r, errs.TooLarge("文件超过文本读取上限 %d 字节", limit))
		return
	}
	if !utf8.Valid(data) {
		fail(w, r, errs.BadRequest("文件不是 UTF-8 文本"))
		return
	}
	if bytes.IndexByte(data, 0) >= 0 {
		fail(w, r, errs.New(http.StatusUnsupportedMediaType, "not_text", "文件包含二进制数据"))
		return
	}
	etag := etagFor(info)
	w.Header().Set("ETag", etag)
	httpx.OK(w, map[string]any{"path": info.Path, "content": string(data), "etag": etag, "size": len(data), "mime": info.MIME})
}

func isTextFile(info vfs.FileInfo) bool {
	mimeType := strings.ToLower(strings.TrimSpace(strings.Split(info.MIME, ";")[0]))
	if strings.HasPrefix(mimeType, "text/") ||
		mimeType == "application/json" || mimeType == "application/xml" ||
		mimeType == "application/x-yaml" || mimeType == "application/yaml" ||
		mimeType == "application/javascript" || mimeType == "application/x-httpd-php" ||
		mimeType == "image/svg+xml" {
		return true
	}
	switch strings.ToLower(path.Ext(info.Name)) {
	case ".env", ".conf", ".cfg", ".csv", ".tsv", ".log", ".md", ".txt", ".json", ".yaml", ".yml",
		".toml", ".ini", ".go", ".py", ".sh", ".bash", ".zsh", ".r", ".jl", ".c", ".h", ".cc", ".cpp",
		".java", ".kt", ".ts", ".tsx", ".js", ".jsx", ".sql", ".html", ".css", ".scss", ".xml", ".svg":
		return true
	}
	switch strings.ToLower(info.Name) {
	case "makefile", "dockerfile", "readme", "license", "notice":
		return true
	}
	return false
}

type contentRequest struct {
	Content string `json:"content"`
}

func (m *Module) handleWriteContent(w http.ResponseWriter, r *http.Request) {
	p, err := pathQuery(r, true)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	info, err := fsys.Stat(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	if info.IsDir {
		fail(w, r, errs.BadRequest("目录不能作为文本保存"))
		return
	}
	want := r.Header.Get("If-Match")
	if strings.TrimSpace(want) == "" {
		fail(w, r, errs.PreconditionFailed("保存文本必须携带 If-Match"))
		return
	}
	limit := m.maxTextSize()
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	var req contentRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if !utf8.ValidString(req.Content) || int64(len(req.Content)) > limit {
		fail(w, r, errs.BadRequest("文本内容必须是 UTF-8 且不超过 %d 字节", limit))
		return
	}
	resolved, err := fsys.Resolve(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	if resolved.Mount == nil || resolved.VirtualPath == "" || resolved.BackendPath == "" {
		fail(w, r, errs.BadRequest("虚拟目录不能作为文本保存"))
		return
	}
	// 先查权限再取锁：无权写的请求不应占住文件锁，也不该用 423 探知他人正在保存。
	for _, perm := range []vfs.Perm{vfs.PermUpload, vfs.PermOverwrite} {
		if err := fsys.Check(r.Context(), p, perm, true); err != nil {
			fail(w, r, err)
			return
		}
	}
	lockName := contentLockName(resolved.Mount.StorageID, resolved.BackendPath)
	ran, err := m.app.Locker.WithLock(r.Context(), lockName, 30*time.Second, func(ctx context.Context) error {
		current, err := fsys.Stat(ctx, resolved.VirtualPath)
		if err != nil {
			return err
		}
		if current.IsDir {
			return errs.BadRequest("目录不能作为文本保存")
		}
		if want != etagFor(current) && want != "*" {
			return errs.PreconditionFailed("文件已被其他会话修改")
		}
		writer, err := fsys.Create(ctx, resolved.VirtualPath, vfs.CreateOptions{Overwrite: true, Size: int64(len(req.Content))})
		if err != nil {
			return err
		}
		if _, err := writer.Write([]byte(req.Content)); err != nil {
			_ = writer.Abort()
			return err
		}
		if err := writer.Close(); err != nil {
			_ = writer.Abort()
			return err
		}
		return nil
	})
	if !ran {
		fail(w, r, errs.New(http.StatusLocked, "content_locked", "文件正在被其他会话保存，请稍后重试"))
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	updated, err := fsys.Stat(r.Context(), resolved.VirtualPath)
	if err != nil {
		fail(w, r, err)
		return
	}
	etag := etagFor(updated)
	w.Header().Set("ETag", etag)
	httpx.OK(w, map[string]any{"path": updated.Path, "etag": etag, "size": updated.Size})
}

func contentLockName(storageID uint, backendPath string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s", storageID, backendPath)))
	return "httpapi.content." + hex.EncodeToString(sum[:])
}

func textRequestSlot() bool {
	textRequestMu.Lock()
	defer textRequestMu.Unlock()
	if activeTextRequests >= maxTextRequests {
		return false
	}
	activeTextRequests++
	return true
}

func releaseTextRequestSlot() {
	textRequestMu.Lock()
	activeTextRequests--
	textRequestMu.Unlock()
}

func (m *Module) handleUpload(w http.ResponseWriter, r *http.Request) {
	p, err := pathQuery(r, true)
	if err != nil {
		fail(w, r, err)
		return
	}
	if _, err := vfs.CleanPath(p); err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	select {
	case m.uploadSlots <- struct{}{}:
		defer func() { <-m.uploadSlots }()
	default:
		fail(w, r, errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "上传请求过多"))
		return
	}
	limit := m.maxUploadSize()
	r.Body = http.MaxBytesReader(w, r.Body, limit+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, r, errs.BadRequest("上传不是有效的 multipart/form-data：%v", err))
		return
	}
	var results []vfs.FileInfo
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fail(w, r, errs.BadRequest("读取上传数据失败：%v", err))
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			return
		}
		if err := m.validateNewName(name); err != nil {
			_ = part.Close()
			fail(w, r, err)
			return
		}
		target, err := vfs.Join(p, name)
		if err != nil {
			_ = part.Close()
			fail(w, r, err)
			return
		}
		info, err := m.saveUploadPart(r, fsys, target, part, httpx.QueryBool(r, "overwrite"), limit)
		_ = part.Close()
		if err != nil {
			fail(w, r, err)
			return
		}
		results = append(results, info)
	}
	if len(results) == 0 {
		fail(w, r, errs.BadRequest("没有找到 file 上传字段"))
		return
	}
	httpx.Created(w, httpx.NewList(results, int64(len(results))))
}

func (m *Module) saveUploadPart(r *http.Request, fsys vfs.UserFS, target string, part *multipart.Part, overwrite bool, limit int64) (vfs.FileInfo, error) {
	writer, err := fsys.Create(r.Context(), target, vfs.CreateOptions{Overwrite: overwrite, Size: -1})
	if err != nil {
		return vfs.FileInfo{}, err
	}
	n, err := vfs.CopyStream(r.Context(), &limitedWriter{writer: writer, remaining: limit}, part, nil)
	if err == nil && n > limit {
		err = errs.TooLarge("小文件上传超过 %d 字节，请使用断点续传", limit)
	}
	if err != nil {
		_ = writer.Abort()
		return vfs.FileInfo{}, err
	}
	if err := writer.Close(); err != nil {
		_ = writer.Abort()
		return vfs.FileInfo{}, err
	}
	return fsys.Stat(r.Context(), target)
}

type limitedWriter struct {
	writer    vfs.Writer
	remaining int64
}

func (l *limitedWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > l.remaining {
		return 0, errs.TooLarge("小文件上传超过上限")
	}
	n, err := l.writer.Write(b)
	l.remaining -= int64(n)
	return n, err
}

type pathRequest struct {
	Path string `json:"path"`
}

type renameRequest struct {
	Path    string `json:"path"`
	NewName string `json:"new_name"`
}

type chownRequest struct {
	Paths     []string `json:"paths"`
	Recursive bool     `json:"recursive,omitempty"`
}

func (m *Module) validateNewName(name string) error {
	if m.app.Cfg.FS.StrictNames || m.app.Settings.Bool("httpapi.strict_names", m.app.Cfg.FS.StrictNames) {
		return vfs.ValidateStrictName(name)
	}
	return vfs.ValidateName(name)
}

func (m *Module) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var req pathRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if req.Path == "" {
		fail(w, r, errs.BadRequest("缺少 path"))
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateNewName(path.Base(req.Path)); err != nil {
		fail(w, r, err)
		return
	}
	if err := fsys.MkdirAll(r.Context(), path.Dir(req.Path)); err != nil {
		fail(w, r, err)
		return
	}
	if err := fsys.Mkdir(r.Context(), req.Path); err != nil {
		fail(w, r, err)
		return
	}
	info, err := fsys.Stat(r.Context(), req.Path)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.Created(w, info)
}

func (m *Module) handleTouch(w http.ResponseWriter, r *http.Request) {
	var req pathRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if req.Path == "" {
		fail(w, r, errs.BadRequest("缺少 path"))
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateNewName(path.Base(req.Path)); err != nil {
		fail(w, r, err)
		return
	}
	if err := fsys.MkdirAll(r.Context(), path.Dir(req.Path)); err != nil {
		fail(w, r, err)
		return
	}
	existing, statErr := fsys.Stat(r.Context(), req.Path)
	if statErr == nil {
		if existing.IsDir {
			fail(w, r, errs.Conflict("目标是目录"))
			return
		}
		now := time.Now().UTC()
		if err := fsys.Chtimes(r.Context(), req.Path, now, now); err != nil {
			fail(w, r, err)
			return
		}
		info, err := fsys.Stat(r.Context(), req.Path)
		if err != nil {
			fail(w, r, err)
			return
		}
		httpx.OK(w, info)
		return
	} else if !errs.IsCode(statErr, errs.CodeNotFound) {
		fail(w, r, statErr)
		return
	}
	writer, err := fsys.Create(r.Context(), req.Path, vfs.CreateOptions{Size: 0})
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := writer.Close(); err != nil {
		_ = writer.Abort()
		fail(w, r, err)
		return
	}
	info, err := fsys.Stat(r.Context(), req.Path)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.Created(w, info)
}

func (m *Module) handleRename(w http.ResponseWriter, r *http.Request) {
	var req renameRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if req.Path == "" || req.NewName == "" {
		fail(w, r, errs.BadRequest("缺少 path 或 new_name"))
		return
	}
	if err := m.validateNewName(req.NewName); err != nil {
		fail(w, r, err)
		return
	}
	target, err := vfs.Join(path.Dir(req.Path), req.NewName)
	if err != nil {
		fail(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := fsys.Rename(r.Context(), req.Path, target); err != nil {
		fail(w, r, err)
		return
	}
	info, err := fsys.Stat(r.Context(), target)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, info)
}

func (m *Module) handleChown(w http.ResponseWriter, r *http.Request) {
	var req chownRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if len(req.Paths) == 0 {
		fail(w, r, errs.BadRequest("缺少 paths"))
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	for _, p := range req.Paths {
		if p == "" {
			fail(w, r, errs.BadRequest("paths 不能包含空路径"))
			return
		}
		if _, err := fsys.Stat(r.Context(), p); err != nil {
			fail(w, r, err)
			return
		}
	}
	for _, p := range req.Paths {
		if err := fsys.Chown(r.Context(), p, req.Recursive); err != nil {
			fail(w, r, err)
			return
		}
	}
	httpx.NoContent(w)
}
