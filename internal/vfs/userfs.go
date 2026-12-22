package vfs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
)

// ErrReadOnly 只读位置写入。
func errReadOnly() error {
	return errs.New(http.StatusForbidden, errs.CodeReadOnly, "该位置为只读")
}

type userFS struct {
	m    *Manager
	p    *Principal
	meta ReqMeta

	mu     sync.Mutex
	mounts []MountView
	loaded bool
}

func (u *userFS) Principal() *Principal { return u.p }
func (u *userFS) Meta() ReqMeta         { return u.meta }

func (u *userFS) allMounts(ctx context.Context) ([]MountView, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.loaded {
		return u.mounts, nil
	}
	ms, err := u.m.ResolveMounts(ctx, u.p)
	if err != nil {
		return nil, err
	}
	u.mounts, u.loaded = ms, true
	return ms, nil
}

// Mounts 返回主体可见挂载；受限主体（Scope）返回空列表，其根目录即 Scope.Root。
func (u *userFS) Mounts(ctx context.Context) ([]MountView, error) {
	if u.p.Scope != nil {
		return []MountView{}, nil
	}
	ms, err := u.allMounts(ctx)
	if err != nil {
		return nil, err
	}
	views := append([]MountView(nil), ms...)
	hasTrash := u.m.deleteInterceptor() != nil
	for i := range views {
		view := &views[i]
		view.DeleteMode = "unavailable"
		if view.ReadOnly || !u.p.EffectivePerms().Has(PermDelete) {
			continue
		}
		if !hasTrash {
			view.DeleteMode = "permanent"
		} else if backend := view.StorageBackend; backend != nil && backend.Capabilities().Rename {
			view.DeleteMode = "trash"
		}
	}
	return views, nil
}

func (u *userFS) display(full string) string {
	if u.p.Scope == nil {
		return full
	}
	root := u.p.Scope.Root
	if full == root {
		return "/"
	}
	if !IsPathUnder(full, root) {
		return "/"
	}
	return strings.TrimPrefix(full, strings.TrimSuffix(root, "/"))
}

// Resolve 实现 UserFS。
func (u *userFS) Resolve(ctx context.Context, p string) (*Resolved, error) {
	clean, err := CleanPath(p)
	if err != nil {
		return nil, err
	}
	if hasUploadStageSegment(clean) {
		return nil, errs.Forbidden("上传暂存路径不可访问")
	}
	if HasTrashSegment(clean) {
		return nil, errs.Forbidden("回收站隐藏目录不可访问")
	}
	full := clean
	if sc := u.p.Scope; sc != nil {
		root, err := CleanPath(sc.Root)
		if err != nil {
			return nil, err
		}
		full = path.Join(root, clean)
	}
	mounts, err := u.allMounts(ctx)
	if err != nil {
		return nil, err
	}
	var best *MountView
	for i := range mounts {
		mp := mounts[i].Path
		if IsPathUnder(full, mp) && (best == nil || len(mp) > len(best.Path)) {
			best = &mounts[i]
		}
	}
	if best != nil {
		rel := strings.TrimPrefix(strings.TrimPrefix(full, best.Path), "/")
		return &Resolved{VirtualPath: full, DisplayPath: u.display(full), Mount: best, Rel: rel, BackendPath: joinBackend(best.backendBasePath(), rel)}, nil
	}
	// 虚拟目录：根目录或挂载 Key 的上级
	set := map[string]bool{}
	for _, m := range mounts {
		if m.Path != full && IsPathUnder(m.Path, full) {
			rest := strings.TrimPrefix(strings.TrimPrefix(m.Path, full), "/")
			set[strings.SplitN(rest, "/", 2)[0]] = true
		}
	}
	if len(set) == 0 && full != "/" {
		return nil, errs.NotFound("路径不存在")
	}
	if u.p.Scope != nil {
		scopeRoot, _ := CleanPath(u.p.Scope.Root)
		if scopeRoot != "/" {
			// 非根 Scope 仍不暴露 Scope 之外的虚拟上级目录。
			return nil, errs.NotFound("路径不存在")
		}
	}
	children := make([]string, 0, len(set))
	for k := range set {
		children = append(children, k)
	}
	sort.Strings(children)
	return &Resolved{VirtualPath: full, DisplayPath: u.display(full), Children: children}, nil
}

func childOf(r *Resolved, name string) *Resolved {
	c := *r
	c.VirtualPath = path.Join(r.VirtualPath, name)
	c.DisplayPath = path.Join(r.DisplayPath, name)
	c.Rel = path.Join(r.Rel, name)
	c.BackendPath = joinBackend(r.BackendPath, name)
	c.Children = nil
	return &c
}

func permName(p Perm) string { return p.String() }

func (u *userFS) check(r *Resolved, perm Perm, write bool) error {
	if perm != 0 && !u.p.EffectivePerms().Has(perm) {
		return errs.PermissionDenied("没有 %s 权限", permName(perm))
	}
	if write {
		if r.Mount == nil {
			return errReadOnly()
		}
		if r.Mount.ReadOnly || (u.p.Scope != nil && u.p.Scope.ReadOnly) {
			return errReadOnly()
		}
	}
	return nil
}

// Check 实现 UserFS。
func (u *userFS) Check(ctx context.Context, p string, perm Perm, write bool) error {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return err
	}
	return u.check(r, perm, write)
}

func (u *userFS) event(typ string, r *Resolved, size int64) bus.Event {
	ev := bus.Event{
		Type: typ, Username: u.p.Username, UserID: u.p.UserID, Protocol: u.meta.Protocol, IP: u.meta.IP,
		VirtualPath: r.VirtualPath, Size: size, Extra: map[string]any{},
	}
	if r.Mount != nil {
		ev.Extra["mount"] = r.Mount.Key
		ev.Extra["mount_kind"] = r.Mount.Kind
	}
	if u.p.Scope != nil && u.p.Scope.ShareID != "" {
		ev.Extra["share_id"] = u.p.Scope.ShareID
	}
	if u.meta.SessionID != "" {
		ev.Extra["session_id"] = u.meta.SessionID
	}
	return ev
}

func (u *userFS) pre(ctx context.Context, ev *bus.Event) error { return u.m.bus.Pre(ctx, ev) }

func (u *userFS) publish(ctx context.Context, ev bus.Event) { u.m.bus.Publish(ctx, ev) }

func (u *userFS) decorate(info FileInfo, r *Resolved) FileInfo {
	info.Path = r.DisplayPath
	if r.DisplayPath == "/" {
		info.Name = ""
	} else {
		info.Name = path.Base(r.DisplayPath)
	}
	info.ReadOnly = r.Mount == nil || r.Mount.ReadOnly || (u.p.Scope != nil && u.p.Scope.ReadOnly)
	if r.Mount != nil && r.Rel == "" {
		if info.Extra == nil {
			info.Extra = map[string]any{}
		}
		info.Extra["mount_kind"] = r.Mount.Kind
		info.Extra["mount_name"] = r.Mount.Name
	}
	return info
}

func virtualInfo(name, p string) FileInfo {
	return FileInfo{Name: name, Path: p, IsDir: true, Mode: fs.ModeDir | 0o555, ReadOnly: true, Virtual: true, UID: -1, GID: -1}
}

// Stat 实现 UserFS（需要 list 或 download 权限）。
func (u *userFS) Stat(ctx context.Context, p string) (FileInfo, error) {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return FileInfo{}, err
	}
	if !u.p.EffectivePerms().Has(PermList) && !u.p.EffectivePerms().Has(PermDownload) {
		return FileInfo{}, errs.PermissionDenied("没有 list 权限")
	}
	return u.stat(ctx, r)
}

func (u *userFS) stat(ctx context.Context, r *Resolved) (FileInfo, error) {
	if r.Mount == nil {
		name := path.Base(r.DisplayPath)
		if r.DisplayPath == "/" {
			name = ""
		}
		return virtualInfo(name, r.DisplayPath), nil
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return FileInfo{}, err
	}
	info, err := be.Stat(ctx, r.BackendPath)
	if err != nil {
		return FileInfo{}, err
	}
	return u.decorate(info, r), nil
}

// ReadDir 实现 UserFS。
func (u *userFS) ReadDir(ctx context.Context, p string) ([]FileInfo, error) {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := u.check(r, PermList, false); err != nil {
		return nil, err
	}
	if r.Mount == nil {
		mounts, _ := u.allMounts(ctx)
		out := make([]FileInfo, 0, len(r.Children))
		for _, c := range r.Children {
			cr, err := u.Resolve(ctx, path.Join(r.DisplayPath, c))
			if err != nil {
				continue
			}
			if cr.Mount == nil {
				fi := virtualInfo(c, cr.DisplayPath)
				// 虚拟上级目录：用首个子挂载的种类标注（如 groups）
				for _, m := range mounts {
					if IsPathUnder(m.Path, cr.VirtualPath) {
						fi.Extra = map[string]any{"mount_kind": m.Kind}
						break
					}
				}
				out = append(out, fi)
				continue
			}
			fi, err := u.stat(ctx, cr)
			if err != nil {
				fi = u.decorate(FileInfo{IsDir: true, Mode: fs.ModeDir | 0o750, UID: -1, GID: -1}, cr)
			}
			out = append(out, fi)
		}
		return out, nil
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return nil, err
	}
	list, err := be.ReadDir(ctx, r.BackendPath)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, info := range list {
		if info.Name == TrashDirName {
			continue
		}
		out = append(out, u.decorate(info, childOf(r, info.Name)))
	}
	return out, nil
}

// Open 实现 UserFS。
func (u *userFS) Open(ctx context.Context, p string) (Reader, error) {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := u.check(r, PermDownload, false); err != nil {
		return nil, err
	}
	if r.Mount == nil {
		return nil, errs.New(http.StatusBadRequest, "is_directory", "不能打开目录")
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return nil, err
	}
	info, err := be.Stat(ctx, r.BackendPath)
	if err != nil {
		return nil, err
	}
	if info.IsDir {
		return nil, errs.New(http.StatusBadRequest, "is_directory", "不能打开目录")
	}
	ev := u.event(bus.PreDownload, r, info.Size)
	if err := u.pre(ctx, &ev); err != nil {
		return nil, err
	}
	rc, err := be.Open(ctx, r.BackendPath)
	if err != nil {
		return nil, err
	}
	return &reader{u: u, r: r, rc: rc, info: u.decorate(info, r)}, nil
}

type reader struct {
	u      *userFS
	r      *Resolved
	rc     io.ReadSeekCloser
	info   FileInfo
	n      atomic.Int64
	mu     sync.Mutex
	closed atomic.Bool
}

func (rd *reader) Info() FileInfo { return rd.info }

func (rd *reader) Read(b []byte) (int, error) {
	n, err := rd.rc.Read(b)
	rd.n.Add(int64(n))
	return n, err
}

func (rd *reader) Seek(off int64, whence int) (int64, error) { return rd.rc.Seek(off, whence) }

func (rd *reader) ReadAt(b []byte, off int64) (int, error) {
	if ra, ok := rd.rc.(io.ReaderAt); ok {
		n, err := ra.ReadAt(b, off)
		rd.n.Add(int64(n))
		return n, err
	}
	rd.mu.Lock()
	defer rd.mu.Unlock()
	if _, err := rd.rc.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	n, err := io.ReadFull(rd.rc, b)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	rd.n.Add(int64(n))
	return n, err
}

func (rd *reader) Close() error {
	if !rd.closed.CompareAndSwap(false, true) {
		return nil
	}
	err := rd.rc.Close()
	u := rd.u
	ev := u.event(bus.Download, rd.r, rd.n.Load())
	ev.Extra["file_size"] = rd.info.Size
	ctx := context.Background()
	u.publish(ctx, ev)
	if p := u.p; p.UserID != 0 && p.FirstDownloadAt == nil && p.Scope == nil {
		now := time.Now().UTC()
		res := u.m.st.DB.Model(&store.User{}).Where("id = ? AND first_download_at IS NULL", p.UserID).Update("first_download_at", now)
		p.FirstDownloadAt = &now
		if res.Error == nil && res.RowsAffected == 1 {
			u.publish(ctx, u.event(bus.FirstDownload, rd.r, rd.n.Load()))
		}
	}
	return err
}

func (u *userFS) writable(r *Resolved) error {
	if r.Mount == nil {
		return errReadOnly()
	}
	if r.Rel == "" {
		return errs.Forbidden("不能写入挂载根目录本身")
	}
	return ValidateName(path.Base(r.Rel))
}

// Create 实现 UserFS。
func (u *userFS) Create(ctx context.Context, p string, opts CreateOptions) (Writer, error) {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := u.writable(r); err != nil {
		return nil, err
	}
	if err := u.check(r, PermUpload, true); err != nil {
		return nil, err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return nil, err
	}
	existing, err := be.Stat(ctx, r.BackendPath)
	exists := err == nil
	if err != nil && !errs.IsCode(err, errs.CodeNotFound) {
		return nil, err
	}
	if exists {
		if existing.IsDir {
			return nil, errs.Conflict("目标是一个目录")
		}
		if !opts.Overwrite {
			return nil, errs.AlreadyExists("文件已存在")
		}
		if existing.IsSymlink {
			return nil, errs.BadRequest("不能通过符号链接覆盖文件")
		}
		if err := u.check(r, PermOverwrite, true); err != nil {
			return nil, err
		}
	}
	if opts.MkdirAll {
		parent, _ := u.Resolve(ctx, path.Dir(r.DisplayPath))
		if parent != nil && parent.Mount != nil {
			if err := u.mkdirAll(ctx, parent, false); err != nil {
				return nil, err
			}
		}
	}
	validators := u.m.uploadValidators()
	activeValidators := enabledUploadValidators(validators)
	noReplacePublish := !exists && supportsNoReplacePublish(be)
	canStagePublish := be.Capabilities().Rename || noReplacePublish
	if len(activeValidators) > 0 && !canStagePublish {
		return nil, errs.NotSupported("当前存储不支持安全的暂存发布，已拒绝未扫描上传")
	}
	if len(activeValidators) > 0 || be.Capabilities().Rename || noReplacePublish {
		for attempt := 0; attempt < 8; attempt++ {
			stage, err := newUploadStagePath(r.BackendPath)
			if err != nil {
				return nil, err
			}
			writeCtx := withStagingAccess(ctx)
			w, err := u.openWriterAt(ctx, r, be, writeCtx, stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0, opts.Size, exists, existing.Size, stage, validators, &existing)
			if errs.IsCode(err, errs.CodeAlreadyExists) {
				continue
			}
			return w, err
		}
		return nil, errs.Conflict("无法分配上传暂存文件")
	}
	return u.openWriterAt(ctx, r, be, ctx, r.BackendPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0, opts.Size, exists, existing.Size, "", activeValidators, &existing)
}

// OpenWriter 实现 UserFS。
func (u *userFS) OpenWriter(ctx context.Context, p string, flag int, offset int64) (Writer, error) {
	if u.m.uploadValidationEnabled() {
		return nil, errs.NotSupported("当前上传检查已启用；OpenWriter 无法保证发布前检查，请使用 Create 上传")
	}
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := u.writable(r); err != nil {
		return nil, err
	}
	if err := u.check(r, PermUpload, true); err != nil {
		return nil, err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return nil, err
	}
	existing, err := be.Stat(ctx, r.BackendPath)
	exists := err == nil
	if err != nil && !errs.IsCode(err, errs.CodeNotFound) {
		return nil, err
	}
	if exists {
		if existing.IsDir {
			return nil, errs.Conflict("目标是一个目录")
		}
		if flag&os.O_EXCL != 0 && flag&os.O_CREATE != 0 {
			return nil, errs.AlreadyExists("文件已存在")
		}
		if flag&os.O_TRUNC != 0 || offset < existing.Size {
			if err := u.check(r, PermOverwrite, true); err != nil {
				return nil, err
			}
		}
	} else if flag&os.O_CREATE == 0 {
		return nil, errs.NotFound("文件不存在")
	}
	if flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		flag |= os.O_WRONLY
	}
	return u.openWriterAt(ctx, r, be, ctx, r.BackendPath, flag, offset, -1, exists, existing.Size, "", nil, &existing)
}

func newUploadStagePath(target string) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errs.Internal(err)
	}
	return path.Join(path.Dir(target), uploadStagePrefix+hex.EncodeToString(random[:])), nil
}

func enabledUploadValidators(validators []UploadValidator) []UploadValidator {
	out := make([]UploadValidator, 0, len(validators))
	for _, validator := range validators {
		if uploadValidatorEnabled(validator) {
			out = append(out, validator)
		}
	}
	return out
}

func (u *userFS) openWriterAt(
	ctx context.Context,
	r *Resolved,
	be Backend,
	writeCtx context.Context,
	writePath string,
	flag int,
	offset, size int64,
	exists bool,
	oldSize int64,
	stagePath string,
	validators []UploadValidator,
	existing *FileInfo,
) (Writer, error) {
	maxSize := u.m.opts.MaxFileSize
	if maxSize > 0 && size > maxSize {
		return nil, errs.TooLarge("文件超过单文件大小上限")
	}
	limit, err := u.m.QuotaChecker().CheckWrite(ctx, QuotaRequest{
		Principal: u.p, Meta: u.meta, Mount: r.Mount, VirtualPath: r.VirtualPath, BackendPath: r.BackendPath,
		Size: size, OldSize: oldSize, NewFile: !exists,
	})
	if err != nil {
		return nil, err
	}
	ev := u.event(bus.PreUpload, r, size)
	ev.Extra["overwrite"] = exists
	ev.Extra["offset"] = offset
	if err := u.pre(ctx, &ev); err != nil {
		return nil, err
	}
	w, err := be.OpenWriter(writeCtx, writePath, flag, offset)
	if err != nil {
		return nil, err
	}
	preserve := FileInfo{}
	if exists && existing != nil {
		preserve = *existing
	}
	return &writer{
		u: u, r: r, backend: be, w: w, ctx: ctx, writePath: writePath,
		targetPath: r.BackendPath, stagePath: stagePath, created: !exists,
		overwrite: exists, preserve: preserve, validators: append([]UploadValidator(nil), validators...),
		limit: limit, maxSize: maxSize, offset: offset,
	}, nil
}

type writer struct {
	u          *userFS
	r          *Resolved
	backend    Backend
	w          io.WriteCloser
	ctx        context.Context
	writePath  string
	targetPath string
	stagePath  string
	created    bool
	overwrite  bool
	preserve   FileInfo
	validators []UploadValidator
	limit      int64
	maxSize    int64
	offset     int64
	written    atomic.Int64
	maxEnd     atomic.Int64
	done       atomic.Bool
	errMu      sync.Mutex
	writeErr   error
	result     error
}

func (w *writer) checkLimit(end, n int64) error {
	if w.limit >= 0 && w.written.Load()+n > w.limit {
		return errs.QuotaExceeded("超出存储配额")
	}
	if w.maxSize > 0 && end > w.maxSize {
		return errs.TooLarge("文件超过单文件大小上限")
	}
	return nil
}

func (w *writer) Write(b []byte) (int, error) {
	if w.offset != 0 && w.offset+w.written.Load() > w.maxEnd.Load() {
		// 无 WriteAt 的顺序写入器只能在真实文件尾继续；避免 sparse offset 被忽略。
		if fi, err := w.backend.Stat(context.WithoutCancel(w.ctx), w.writePath); err == nil && w.offset+w.written.Load() > fi.Size {
			e := errs.BadRequest("该存储不支持跨空洞顺序写入")
			w.recordError(e)
			return 0, e
		}
	}
	if err := w.checkLimit(w.offset+w.written.Load()+int64(len(b)), int64(len(b))); err != nil {
		w.recordError(err)
		return 0, err
	}
	n, err := w.w.Write(b)
	w.written.Add(int64(n))
	if err != nil {
		w.recordError(err)
	}
	return n, err
}

func (w *writer) WriteAt(b []byte, off int64) (int, error) {
	wa, ok := w.w.(io.WriterAt)
	if !ok {
		err := errs.NotSupported("该存储不支持随机写入")
		w.recordError(err)
		return 0, err
	}
	end := off + int64(len(b))
	if err := w.checkLimit(end, int64(len(b))); err != nil {
		w.recordError(err)
		return 0, err
	}
	n, err := wa.WriteAt(b, off)
	w.written.Add(int64(n))
	if err != nil {
		w.recordError(err)
	}
	for {
		cur := w.maxEnd.Load()
		if end <= cur || w.maxEnd.CompareAndSwap(cur, end) {
			break
		}
	}
	return n, err
}

func (w *writer) Written() int64 { return w.written.Load() }

func (w *writer) recordError(err error) {
	if err == nil {
		return
	}
	w.errMu.Lock()
	if w.writeErr == nil {
		w.writeErr = err
	}
	w.errMu.Unlock()
}

func (w *writer) firstError() error {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	return w.writeErr
}

func (w *writer) Close() error {
	if !w.done.CompareAndSwap(false, true) {
		return w.result
	}
	u, r := w.u, w.r
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	closeErr := w.w.Close()
	err := w.firstError()
	if err == nil {
		err = closeErr
	}
	size := w.written.Load()
	statCtx := ctx
	if w.stagePath != "" {
		statCtx = withStagingAccess(ctx)
	}
	if fi, serr := w.backend.Stat(statCtx, w.writePath); serr == nil {
		size = fi.Size
	}
	if err == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
	}
	ev := u.event(bus.Upload, r, size)
	ev.Extra["overwrite"] = w.overwrite
	ev.Extra["written"] = w.written.Load()
	if err != nil {
		w.result = w.fail(err, ev)
		return w.result
	}
	finalizeCtx := ctx
	if w.stagePath != "" {
		finalizeCtx = withStagingAccess(ctx)
	}
	if err = u.finalizeNewFile(finalizeCtx, r, w.backend, w.writePath, w.created, w.preserve); err != nil {
		w.result = w.fail(err, ev)
		return w.result
	}
	if len(w.validators) > 0 {
		candidate := UploadCandidate{
			Principal: u.p, Meta: u.meta, VirtualPath: r.VirtualPath, Size: size,
			Overwrite: w.overwrite, MountKey: r.Mount.Key,
			Open: func(openCtx context.Context) (io.ReadSeekCloser, error) {
				return w.backend.Open(withStagingAccess(openCtx), w.writePath)
			},
		}
		for _, validator := range enabledUploadValidators(w.validators) {
			if err = validator.ValidateUpload(ctx, candidate); err != nil {
				w.result = w.fail(err, ev)
				return w.result
			}
		}
	}
	if w.stagePath != "" {
		publishCtx := withStagingAccess(ctx)
		if receipt, ok := ctx.Value(publicationReceiptKey{}).(publicationReceipt); ok && receipt.beforePublish != nil {
			info, err := w.backend.Stat(publishCtx, w.stagePath)
			if err != nil {
				w.result = w.fail(err, ev)
				return w.result
			}
			if id := publicationID(w.r, info); id != "" {
				if err := receipt.beforePublish(ctx, id); err != nil {
					w.result = w.fail(err, ev)
					return w.result
				}
			}
		}
		if !w.overwrite {
			switch publisher := w.backend.(type) {
			case NoReplacePublisher:
				err = publisher.PublishNoReplace(publishCtx, w.stagePath, w.targetPath)
			case noReplaceRenamer:
				err = publisher.renameNoReplace(publishCtx, w.stagePath, w.targetPath)
			default:
				err = errs.NotSupported("该存储不支持无覆盖发布")
			}
		} else {
			err = w.backend.Rename(publishCtx, w.stagePath, w.targetPath)
		}
		if err != nil {
			w.result = w.fail(err, ev)
			return w.result
		}
	}
	u.publish(ctx, ev)
	if p := u.p; p.UserID != 0 && p.FirstUploadAt == nil && p.Scope == nil {
		now := time.Now().UTC()
		res := u.m.st.DB.Model(&store.User{}).Where("id = ? AND first_upload_at IS NULL", p.UserID).Update("first_upload_at", now)
		p.FirstUploadAt = &now
		if res.Error == nil && res.RowsAffected == 1 {
			u.publish(ctx, u.event(bus.FirstUpload, r, size))
		}
	}
	return nil
}

func (w *writer) Abort() error {
	if !w.done.CompareAndSwap(false, true) {
		return nil
	}
	if aborter, ok := w.w.(interface{ Abort() error }); ok {
		_ = aborter.Abort()
	} else {
		_ = w.w.Close()
	}
	err := w.cleanup()
	ev := w.u.event(bus.Upload, w.r, w.written.Load())
	ev.Status = bus.StatusFailed
	if first := w.firstError(); first != nil {
		ev.Error = first.Error()
	} else {
		ev.Error = "上传已取消"
	}
	ev.Extra["overwrite"] = w.overwrite
	ev.Extra["written"] = w.written.Load()
	ev.Extra["aborted"] = true
	// Only treat an abort as uncommitted when cleanup succeeded and the target
	// was never overwritten in place, so quota can safely release its reservation.
	ev.Extra["uncommitted"] = err == nil && (w.stagePath != "" || w.created)
	w.u.publish(context.WithoutCancel(w.ctx), ev)
	return err
}

func (w *writer) fail(err error, ev bus.Event) error {
	cleanupErr := w.cleanup()
	ev.Status, ev.Error = bus.StatusFailed, err.Error()
	w.u.publish(context.WithoutCancel(w.ctx), ev)
	if cleanupErr != nil {
		return errs.Internal(err).Wrap(fmt.Errorf("上传失败且暂存清理失败: %w", cleanupErr))
	}
	return err
}

func (w *writer) cleanup() error {
	if w.stagePath != "" {
		return w.backend.Remove(withStagingAccess(context.WithoutCancel(w.ctx)), w.stagePath)
	}
	if w.created {
		return w.backend.Remove(context.WithoutCancel(w.ctx), w.targetPath)
	}
	return nil
}

// finalizeNewFile 为新建文件设置挂载权限；覆盖写时尽量保留原文件 mode/owner。
func (u *userFS) finalizeNewFile(ctx context.Context, r *Resolved, be Backend, backendPath string, created bool, preserve FileInfo) error {
	if created {
		u.chownAt(ctx, r, be, backendPath)
		if be.Capabilities().Chmod && r.Mount.NewFileMode != 0 {
			chmod, ok := be.(Chmodder)
			if !ok {
				return errs.NotSupported("存储声明了 chmod 能力但未实现 Chmodder")
			}
			return chmod.Chmod(ctx, backendPath, r.Mount.NewFileMode)
		}
		return nil
	}
	if preserve.UID >= 0 || preserve.GID >= 0 {
		if be.Capabilities().Chown {
			uid, gid := preserve.UID, preserve.GID
			if uid < 0 {
				uid = -1
			}
			if gid < 0 {
				gid = -1
			}
			_ = be.Chown(ctx, backendPath, uid, gid)
		}
	}
	if be.Capabilities().Chmod {
		chmod, ok := be.(Chmodder)
		if !ok {
			return errs.NotSupported("存储声明了 chmod 能力但未实现 Chmodder")
		}
		mode := preserve.Mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		if mode != 0 {
			return chmod.Chmod(ctx, backendPath, mode)
		}
	}
	return nil
}

// chownAt 新建文件/目录后归属主体（仅当配置允许时尝试 chown）。
func (u *userFS) chownAt(ctx context.Context, r *Resolved, be Backend, backendPath string) {
	if !u.m.chown || r.Mount == nil || !be.Capabilities().Chown {
		return
	}
	uid, gid := u.m.owner(r.Mount, u.p)
	if uid <= 0 && gid <= 0 {
		return
	}
	if uid <= 0 {
		uid = -1
	}
	if gid <= 0 {
		gid = -1
	}
	_ = be.Chown(ctx, backendPath, uid, gid)
}

func (u *userFS) finalizeNewDir(ctx context.Context, r *Resolved, be Backend, backendPath string) error {
	u.chownAt(ctx, r, be, backendPath)
	if be.Capabilities().Chmod && r.Mount.NewDirMode != 0 {
		chmod, ok := be.(Chmodder)
		if !ok {
			return errs.NotSupported("存储声明了 chmod 能力但未实现 Chmodder")
		}
		return chmod.Chmod(ctx, backendPath, r.Mount.NewDirMode)
	}
	return nil
}

// Mkdir 实现 UserFS。
func (u *userFS) Mkdir(ctx context.Context, p string) error {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if r.Mount != nil && r.Rel == "" {
		return errs.AlreadyExists("目录已存在")
	}
	if err := u.writable(r); err != nil {
		return err
	}
	if err := u.check(r, PermMkdir, true); err != nil {
		return err
	}
	ev := u.event(bus.PreMkdir, r, 0)
	if err := u.pre(ctx, &ev); err != nil {
		return err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return err
	}
	if err := be.Mkdir(ctx, r.BackendPath); err != nil {
		return err
	}
	if err := u.finalizeNewDir(ctx, r, be, r.BackendPath); err != nil {
		_ = be.Remove(context.WithoutCancel(ctx), r.BackendPath)
		return err
	}
	u.publish(ctx, u.event(bus.Mkdir, r, 0))
	return nil
}

// MkdirAll 实现 UserFS。
func (u *userFS) MkdirAll(ctx context.Context, p string) error {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if r.Mount == nil {
		return nil // 虚拟目录总是存在
	}
	return u.mkdirAll(ctx, r, true)
}

// mkdirAll 逐级创建（每级 chown 并发布 mkdir 事件）；checkPre 为 true 时执行 pre-mkdir 钩子。
func (u *userFS) mkdirAll(ctx context.Context, r *Resolved, checkPre bool) error {
	if r.Rel == "" {
		return nil
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return err
	}
	if fi, err := be.Stat(ctx, r.BackendPath); err == nil {
		if !fi.IsDir {
			return errs.Conflict("路径已存在且不是目录")
		}
		return nil
	}
	if err := ValidateName(path.Base(r.Rel)); err != nil {
		return err
	}
	if err := u.check(r, PermMkdir, true); err != nil {
		return err
	}
	if checkPre {
		ev := u.event(bus.PreMkdir, r, 0)
		if err := u.pre(ctx, &ev); err != nil {
			return err
		}
	}
	parts := strings.Split(r.Rel, "/")
	cur := &Resolved{VirtualPath: r.Mount.Path, DisplayPath: strings.TrimSuffix(r.DisplayPath, "/"+r.Rel), Mount: r.Mount, Rel: "", BackendPath: joinBackend(r.Mount.backendBasePath(), "")}
	if cur.DisplayPath == "" {
		cur.DisplayPath = "/"
	}
	var created []*Resolved
	for _, part := range parts {
		cur = childOf(cur, part)
		fi, err := be.Stat(ctx, cur.BackendPath)
		if err == nil {
			if !fi.IsDir {
				return errs.Conflict("路径 %s 已存在且不是目录", cur.DisplayPath)
			}
			continue
		}
		if !errs.IsCode(err, errs.CodeNotFound) {
			return err
		}
		if err := be.Mkdir(ctx, cur.BackendPath); err != nil {
			if !errs.IsCode(err, errs.CodeAlreadyExists) {
				rollbackCreatedDirs(ctx, be, created)
				return err
			}
		} else if err := u.finalizeNewDir(ctx, cur, be, cur.BackendPath); err != nil {
			_ = be.Remove(context.WithoutCancel(ctx), cur.BackendPath)
			rollbackCreatedDirs(ctx, be, created)
			return err
		}
		created = append(created, cur)
		u.publish(ctx, u.event(bus.Mkdir, cur, 0))
	}
	return nil
}

func rollbackCreatedDirs(ctx context.Context, be Backend, dirs []*Resolved) {
	ctx = context.WithoutCancel(ctx)
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = be.Remove(ctx, dirs[i].BackendPath)
	}
}

// Remove 实现 UserFS（非空目录返回 conflict）。
func (u *userFS) Remove(ctx context.Context, p string) error { return u.remove(ctx, p, false) }

// RemoveAll 实现 UserFS。
func (u *userFS) RemoveAll(ctx context.Context, p string) error { return u.remove(ctx, p, true) }

func (u *userFS) remove(ctx context.Context, p string, recursive bool) error {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if r.Mount == nil || r.Rel == "" {
		return errs.Forbidden("不能删除挂载根目录")
	}
	if err := u.check(r, PermDelete, true); err != nil {
		return err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return err
	}
	info, err := be.Stat(ctx, r.BackendPath)
	unreadableLink := false
	if err != nil {
		// 失效符号链接等：仍允许删除
		if !errs.IsCode(err, errs.CodeNotFound) && !errs.IsCode(err, errs.CodePathEscape) {
			return err
		}
		if errs.IsCode(err, errs.CodeNotFound) {
			if _, lerr := be.ReadDir(ctx, path.Dir(r.BackendPath)); lerr != nil {
				return err
			}
		}
		info = FileInfo{Name: path.Base(r.Rel), IsSymlink: true}
		unreadableLink = true
	}
	if info.IsDir && !recursive {
		if list, err := be.ReadDir(ctx, r.BackendPath); err == nil && len(list) > 0 {
			return errs.Conflict("目录非空")
		}
	}
	ev := u.event(bus.PreDelete, r, info.Size)
	ev.Extra["is_dir"] = info.IsDir
	if err := u.pre(ctx, &ev); err != nil {
		return err
	}
	done := u.event(bus.Delete, r, info.Size)
	done.Extra["is_dir"] = info.IsDir
	if ic := u.m.deleteInterceptor(); ic != nil && !IsPermanentDelete(ctx) && !unreadableLink {
		rawBackend := r.Mount.StorageBackend
		if rawBackend == nil {
			rawBackend = r.Mount.Backend
		}
		handled, err := ic.InterceptDelete(ctx, DeleteRequest{
			FS: u, Principal: u.p, Meta: u.meta, Mount: r.Mount, Backend: rawBackend,
			BackendPath: r.BackendPath, VirtualPath: r.VirtualPath, Info: u.decorate(info, r), Recursive: recursive,
		})
		if err != nil {
			return err
		}
		if handled {
			done.Extra["intercepted"] = true
			u.publish(ctx, done)
			return nil
		}
	}
	if ctx.Value(requireTrashKey{}) == true {
		return errs.NotSupported("项目无法移入回收站，未执行删除")
	}
	if recursive {
		err = be.RemoveAll(ctx, r.BackendPath)
	} else {
		err = be.Remove(ctx, r.BackendPath)
	}
	if err != nil {
		return err
	}
	u.publish(ctx, done)
	return nil
}

// Rename 实现 UserFS。
func (u *userFS) Rename(ctx context.Context, from, to string) error {
	rf, err := u.Resolve(ctx, from)
	if err != nil {
		return err
	}
	rt, err := u.Resolve(ctx, to)
	if err != nil {
		return err
	}
	if rf.Mount == nil || rf.Rel == "" {
		return errs.Forbidden("不能重命名挂载根目录")
	}
	if err := u.writable(rt); err != nil {
		return err
	}
	if rf.VirtualPath == rt.VirtualPath {
		return nil
	}
	if IsPathUnder(rt.VirtualPath, rf.VirtualPath) {
		return errs.BadRequest("不能移动到自身或其子目录中")
	}
	if err := u.check(rf, PermRename, true); err != nil {
		return err
	}
	if err := u.check(rt, PermRename, true); err != nil {
		return err
	}
	sameMount := rf.Mount.Key == rt.Mount.Key && rf.Mount.Root == rt.Mount.Root
	if !sameMount {
		if err := u.check(rt, PermUpload, true); err != nil {
			return err
		}
	}
	sbe, err := rf.Mount.accessBackend()
	if err != nil {
		return err
	}
	tbe, err := rt.Mount.accessBackend()
	if err != nil {
		return err
	}
	info, err := sbe.Stat(ctx, rf.BackendPath)
	if err != nil {
		return err
	}
	if _, err := tbe.Stat(ctx, rt.BackendPath); err == nil {
		return errs.AlreadyExists("目标已存在")
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		return err
	}
	ev := u.event(bus.PreRename, rf, info.Size)
	ev.TargetPath = rt.VirtualPath
	ev.Extra["is_dir"] = info.IsDir
	if err := u.pre(ctx, &ev); err != nil {
		return err
	}
	if sbe == tbe && sbe.Capabilities().Rename {
		if err := sbe.Rename(ctx, rf.BackendPath, rt.BackendPath); err != nil {
			return err
		}
	} else {
		tx := &copyTransaction{}
		if _, err := u.copyTree(ctx, rf, rt, info, CopyOptions{}, tx); err != nil {
			tx.rollback(ctx)
			return err
		}
		if err := sbe.RemoveAll(ctx, rf.BackendPath); err != nil {
			// RemoveAll 可能已删除部分源文件，目标副本此时是恢复所需的数据。
			return errs.Internal(err).WithMessage(
				"无法确认源路径 %q 已完全删除，源文件可能已部分删除。目标路径 %q 已完成复制并保留，可用于恢复。",
				rf.VirtualPath, rt.VirtualPath,
			)
		}
	}
	done := u.event(bus.Rename, rf, info.Size)
	done.TargetPath = rt.VirtualPath
	done.Extra["is_dir"] = info.IsDir
	u.publish(ctx, done)
	return nil
}

// Copy 实现 UserFS（流式、递归、逐文件配额检查）。
func (u *userFS) Copy(ctx context.Context, src, dst string, opts CopyOptions) error {
	rs, err := u.Resolve(ctx, src)
	if err != nil {
		return err
	}
	rd, err := u.Resolve(ctx, dst)
	if err != nil {
		return err
	}
	if rs.Mount == nil {
		return errs.BadRequest("不能复制虚拟目录")
	}
	if err := u.writable(rd); err != nil {
		return err
	}
	if err := u.check(rs, PermDownload, false); err != nil {
		return err
	}
	if err := u.check(rd, PermUpload, true); err != nil {
		return err
	}
	if IsPathUnder(rd.VirtualPath, rs.VirtualPath) {
		return errs.BadRequest("不能复制到自身或其子目录中")
	}
	sbe, err := rs.Mount.accessBackend()
	if err != nil {
		return err
	}
	info, err := sbe.Stat(ctx, rs.BackendPath)
	if err != nil {
		return err
	}
	tx := &copyTransaction{}
	total, err := u.copyTree(ctx, rs, rd, info, opts, tx)
	if err != nil {
		tx.rollback(ctx)
	}
	ev := u.event(bus.Copy, rs, total)
	ev.TargetPath = rd.VirtualPath
	ev.Extra["is_dir"] = info.IsDir
	if err != nil {
		ev.Status, ev.Error = bus.StatusFailed, err.Error()
	}
	u.publish(ctx, ev)
	return err
}

type copyCreated struct {
	r       *Resolved
	backend Backend
	dir     bool
}

type copyTransaction struct {
	created []copyCreated
}

func (t *copyTransaction) record(r *Resolved, be Backend, dir bool) {
	t.created = append(t.created, copyCreated{r: r, backend: be, dir: dir})
}

func (t *copyTransaction) rollback(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	for i := len(t.created) - 1; i >= 0; i-- {
		item := t.created[i]
		if item.dir {
			_ = item.backend.RemoveAll(ctx, item.r.BackendPath)
		} else {
			_ = item.backend.Remove(ctx, item.r.BackendPath)
		}
	}
}

func (u *userFS) copyTree(ctx context.Context, rs, rd *Resolved, info FileInfo, opts CopyOptions, tx *copyTransaction) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if info.IsSymlink {
		return 0, nil
	}
	if rs.Mount == nil || rd.Mount == nil {
		return 0, errs.BadRequest("复制路径必须位于存储挂载内")
	}
	if info.IsDir {
		if err := u.writable(rd); err != nil {
			return 0, err
		}
		if err := u.check(rs, PermList, false); err != nil {
			return 0, err
		}
		dbe, err := rd.Mount.accessBackend()
		if err != nil {
			return 0, err
		}
		if fi, err := dbe.Stat(ctx, rd.BackendPath); err == nil {
			if opts.NoMerge {
				return 0, errs.AlreadyExists("目标 %s 已存在", rd.DisplayPath)
			}
			if !fi.IsDir {
				return 0, errs.Conflict("目标 %s 已存在且不是目录", rd.DisplayPath)
			}
		} else if errs.IsCode(err, errs.CodeNotFound) {
			if err := u.check(rd, PermMkdir, true); err != nil {
				return 0, err
			}
			if err := dbe.Mkdir(ctx, rd.BackendPath); err != nil {
				return 0, err
			}
			if err := u.finalizeNewDir(ctx, rd, dbe, rd.BackendPath); err != nil {
				_ = dbe.Remove(context.WithoutCancel(ctx), rd.BackendPath)
				return 0, err
			}
			tx.record(rd, dbe, true)
			u.publish(ctx, u.event(bus.Mkdir, rd, 0))
		} else {
			return 0, err
		}
		sbe, err := rs.Mount.accessBackend()
		if err != nil {
			return 0, err
		}
		list, err := sbe.ReadDir(ctx, rs.BackendPath)
		if err != nil {
			return 0, err
		}
		var total int64
		for _, c := range list {
			if c.IsSymlink {
				continue // 不复制符号链接，避免循环和跨边界别名
			}
			srcChild, err := u.Resolve(ctx, path.Join(rs.DisplayPath, c.Name))
			if err != nil {
				return total, err
			}
			dstChild, err := u.Resolve(ctx, path.Join(rd.DisplayPath, c.Name))
			if err != nil {
				return total, err
			}
			childInfo, err := u.stat(ctx, srcChild)
			if err != nil {
				return total, err
			}
			n, err := u.copyTree(ctx, srcChild, dstChild, childInfo, opts, tx)
			total += n
			if err != nil {
				return total, err
			}
		}
		return total, nil
	}
	if err := u.writable(rd); err != nil {
		return 0, err
	}
	if err := u.check(rs, PermDownload, false); err != nil {
		return 0, err
	}
	if err := u.check(rd, PermUpload, true); err != nil {
		return 0, err
	}
	dbe, err := rd.Mount.accessBackend()
	if err != nil {
		return 0, err
	}
	existing, err := dbe.Stat(ctx, rd.BackendPath)
	exists := err == nil
	if exists {
		if existing.IsDir {
			return 0, errs.Conflict("目标 %s 是目录", rd.DisplayPath)
		}
		if !opts.Overwrite {
			return 0, errs.AlreadyExists("目标 %s 已存在", rd.DisplayPath)
		}
		if err := u.check(rd, PermOverwrite, true); err != nil {
			return 0, err
		}
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		return 0, err
	}
	if max := u.m.opts.MaxFileSize; max > 0 && info.Size > max {
		return 0, errs.TooLarge("文件 %s 超过单文件大小上限", rs.DisplayPath)
	}
	sbe, err := rs.Mount.accessBackend()
	if err != nil {
		return 0, err
	}
	src, err := sbe.Open(ctx, rs.BackendPath)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	dst, err := u.Create(ctx, rd.DisplayPath, CreateOptions{Overwrite: opts.Overwrite, Size: info.Size})
	if err != nil {
		return 0, err
	}
	n, err := CopyStream(ctx, dst, src, opts.Progress)
	if err == nil {
		err = dst.Close()
	} else {
		_ = dst.Abort()
	}
	if err != nil {
		return n, err
	}
	if !exists {
		tx.record(rd, dbe, false)
	}
	_ = dbe.Chtimes(ctx, rd.BackendPath, info.ModTime, info.ModTime)
	return n, nil
}

// Chown 实现 UserFS。
func (u *userFS) Chown(ctx context.Context, p string, recursive bool) error {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if r.Mount == nil {
		return errs.Forbidden("不能修改虚拟目录归属")
	}
	if err := u.check(r, PermChown, true); err != nil {
		return err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return err
	}
	if !u.m.chown || !be.Capabilities().Chown {
		return errs.NotSupported("服务进程无 chown 能力（需以 root 运行）或存储不支持")
	}
	uid, gid := u.m.owner(r.Mount, u.p)
	if uid <= 0 {
		return errs.BadRequest("当前用户未设置 uid，无法归属")
	}
	if gid <= 0 {
		gid = -1
	}
	if _, err := be.Stat(ctx, r.BackendPath); err != nil {
		return err
	}
	var count int64
	if recursive {
		err = WalkBackend(ctx, be, r.BackendPath, func(name string, _ FileInfo, werr error) error {
			if werr != nil {
				return nil
			}
			count++
			return be.Chown(ctx, name, uid, gid)
		})
	} else {
		err = be.Chown(ctx, r.BackendPath, uid, gid)
		count = 1
	}
	if err != nil {
		return err
	}
	ev := u.event(bus.Chown, r, 0)
	ev.Extra["uid"], ev.Extra["gid"], ev.Extra["recursive"], ev.Extra["count"] = uid, gid, recursive, count
	u.publish(ctx, ev)
	return nil
}

// Chtimes 实现 UserFS。
func (u *userFS) Chtimes(ctx context.Context, p string, atime, mtime time.Time) error {
	r, err := u.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if err := u.writable(r); err != nil {
		return err
	}
	if err := u.check(r, PermUpload, true); err != nil {
		return err
	}
	be, err := r.Mount.accessBackend()
	if err != nil {
		return err
	}
	return be.Chtimes(ctx, r.BackendPath, atime, mtime)
}
