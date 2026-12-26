package trash

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

const hiddenRoot = vfs.TrashDirName

// Module 是回收站模块。
type Module struct {
	app *core.App
}

// New 返回回收站模块。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (*Module) Name() string { return "trash" }

// Init 迁移条目模型、注册删除拦截器与 API。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.VFS == nil || app.API == nil || app.Cfg == nil {
		return errors.New("trash 初始化参数无效")
	}
	m.app = app
	if err := app.Migrate(&Entry{}); err != nil {
		return err
	}
	app.VFS.SetDeleteInterceptor(m)
	app.API.Get("/trash", m.list)
	app.API.Post("/trash/restore", m.restore)
	app.API.Delete("/trash", m.permanent)
	app.API.Delete("/trash/all", m.permanentAll)
	app.SetFeature("trash", true)
	return nil
}

func cleanBackendRel(value string) (string, error) {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) || strings.Contains(value, "\\") {
		return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "后端路径无效")
	}
	if strings.HasPrefix(value, "/") {
		return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "后端路径必须是相对路径")
	}
	clean := path.Clean(value)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", errs.New(http.StatusBadRequest, errs.CodePathEscape, "后端路径越出存储根目录")
	}
	return clean, nil
}

func underBackendRoot(name, root string) bool {
	if root == "" || root == "." {
		return name != "." && name != ""
	}
	return name == root || strings.HasPrefix(name, root+"/")
}

func underHidden(name string) bool { return vfs.HasTrashSegment(name) }

func (m *Module) identity(r *http.Request) (*auth.Identity, error) {
	id := core.CurrentUser(r)
	if id == nil || id.User == nil || !id.User.Active() {
		return nil, errs.Unauthorized("请先登录")
	}
	return id, nil
}

// InterceptDelete 把 UserFS 已授权的删除移动至同 Backend 的隐藏目录。
func (m *Module) InterceptDelete(ctx context.Context, req vfs.DeleteRequest) (bool, error) {
	if vfs.IsPermanentDelete(ctx) {
		return false, nil
	}
	if req.Principal == nil || req.Principal.UserID == 0 || req.Mount == nil || req.Backend == nil || req.FS == nil {
		return false, errs.Forbidden("回收站拒绝匿名或不完整的删除请求")
	}
	if !req.Principal.EffectivePerms().Has(vfs.PermDelete) || req.Mount.ReadOnly || req.Principal.Scope != nil && req.Principal.Scope.ReadOnly {
		return false, errs.PermissionDenied("没有删除权限")
	}
	if req.Mount.StorageID == 0 || req.Mount.Key == "" {
		return false, errs.Forbidden("删除请求缺少存储或挂载信息")
	}
	mountRel, err := cleanBackendRel(req.Mount.Root)
	if err != nil {
		return false, err
	}
	sourceRel, err := cleanBackendRel(req.BackendPath)
	if err != nil {
		return false, err
	}
	if sourceRel == "." || !underBackendRoot(sourceRel, mountRel) {
		return false, errs.Forbidden("不能删除挂载根目录或越出来源挂载")
	}
	if underHidden(sourceRel) {
		return false, errs.Forbidden("回收站隐藏目录不能通过文件接口删除")
	}
	if !req.Backend.Capabilities().Rename {
		return false, errs.NotSupported("当前存储不支持同后端原子移动，不能安全使用回收站")
	}
	info, err := req.Backend.Stat(ctx, sourceRel)
	if err != nil {
		return false, err
	}
	name := path.Base(sourceRel)
	if err := vfs.ValidateName(name); err != nil {
		return false, err
	}
	// 回收站目录建在与源同一文件系统的上级目录下，避免子目录单独挂载（如 NFS）时跨设备 rename 失败。
	base := "."
	if tb, ok := req.Backend.(vfs.TrashBaser); ok {
		if base, err = tb.TrashBase(ctx, sourceRel); err != nil {
			return false, err
		}
		if base, err = cleanBackendRel(base); err != nil || underHidden(base) {
			return false, errs.Forbidden("回收站位置不安全")
		}
	}
	id := uuid.NewString()
	trashPath := path.Join(base, hiddenRoot, strconv.FormatUint(uint64(req.Principal.UserID), 10), id, name)
	entry := &Entry{
		ID: id, OwnerID: req.Principal.UserID, OwnerUsername: req.Principal.Username,
		StorageID: req.Mount.StorageID, MountKey: req.Mount.Key, MountRoot: mountRel,
		BackendPath: sourceRel, TrashPath: trashPath, VirtualPath: req.VirtualPath,
		Name: name, IsDir: info.IsDir, Size: info.Size, DeletedAt: nowUTC(),
	}
	if entry.VirtualPath == "" || entry.VirtualPath == "/" {
		entry.VirtualPath = req.VirtualPath
	}
	if _, err := req.Backend.Stat(ctx, trashPath); err == nil {
		return false, errs.AlreadyExists("回收站目标位置冲突，请重试")
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		return false, err
	}
	if err := m.app.DB.WithContext(ctx).Create(entry).Error; err != nil {
		return false, errs.Internal(err)
	}
	fail := func(cause error) (bool, error) {
		_ = m.app.DB.WithContext(context.Background()).Delete(&Entry{}, "id = ?", id).Error
		return false, cause
	}
	if err := req.Backend.MkdirAll(ctx, path.Dir(trashPath)); err != nil {
		return fail(err)
	}
	if err := req.Backend.Rename(ctx, sourceRel, trashPath); err != nil {
		return fail(err)
	}
	return true, nil
}

func nowUTC() time.Time { return time.Now().UTC() }

func (m *Module) manageable(id *auth.Identity, entry *Entry) bool {
	if id == nil || id.User == nil {
		return false
	}
	if id.User.IsAdmin() || entry.OwnerID == id.User.ID {
		return true
	}
	for _, group := range id.Groups {
		if group.IsAdmin && vfs.IsPathUnder(entry.VirtualPath, "/groups/"+group.Name) {
			return true
		}
	}
	return false
}

func (m *Module) listFilter(id *auth.Identity) (string, []any) {
	if id.User.IsAdmin() {
		return "", nil
	}
	clauses := []string{"owner_id = ?"}
	args := []any{id.User.ID}
	for _, group := range id.Groups {
		if !group.IsAdmin {
			continue
		}
		clauses = append(clauses, "virtual_path LIKE ?")
		args = append(args, "/groups/"+group.Name+"/%")
	}
	return "(" + strings.Join(clauses, " OR ") + ")", args
}

func viewOf(entry Entry) View {
	return View{
		ID: entry.ID, OwnerUsername: entry.OwnerUsername, Path: entry.VirtualPath,
		Name: entry.Name, IsDir: entry.IsDir, Size: entry.Size, DeletedAt: entry.DeletedAt,
	}
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	tx := m.app.DB.WithContext(r.Context()).Model(&Entry{})
	where, args := m.listFilter(id)
	if where != "" {
		tx = tx.Where(where, args...)
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		tx = tx.Where("name LIKE ? OR virtual_path LIKE ?", "%"+q+"%", "%"+q+"%")
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	page := httpx.ParsePage(r)
	var entries []Entry
	if err := tx.Order("deleted_at DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&entries).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	items := make([]View, 0, len(entries))
	for _, entry := range entries {
		items = append(items, viewOf(entry))
	}
	httpx.OK(w, httpx.NewList(items, total))
}

type restoreRequest struct {
	IDs  []string `json:"ids"`
	Dest string   `json:"dest,omitempty"`
}

func uniqueIDs(ids []string) ([]string, error) {
	if len(ids) == 0 || len(ids) > 1000 {
		return nil, errs.BadRequest("ids 必须包含 1 至 1000 个条目")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, errs.BadRequest("ids 不能为空")
	}
	return out, nil
}

func (m *Module) loadEntries(ctx context.Context, id *auth.Identity, ids []string) ([]Entry, error) {
	var entries []Entry
	if err := m.app.DB.WithContext(ctx).Where("id IN ?", ids).Find(&entries).Error; err != nil {
		return nil, errs.Internal(err)
	}
	if len(entries) != len(ids) {
		return nil, errs.NotFound("部分回收站条目不存在")
	}
	for i := range entries {
		if !m.manageable(id, &entries[i]) {
			return nil, errs.Forbidden("不能操作其他用户的回收站条目")
		}
	}
	return entries, nil
}

func (m *Module) backendFor(ctx context.Context, entry *Entry) (vfs.Backend, error) {
	if entry.StorageID == 0 {
		return nil, errs.Internal(errors.New("回收站条目缺少存储 ID"))
	}
	backend, err := m.app.VFS.Backend(ctx, entry.StorageID)
	if err != nil {
		return nil, err
	}
	if !backend.Capabilities().Rename {
		return nil, errs.NotSupported("当前存储不支持同后端原子移动，不能恢复或永久删除")
	}
	return backend, nil
}

func (m *Module) trashLocation(entry *Entry) (string, error) {
	trashPath, err := cleanBackendRel(entry.TrashPath)
	if err != nil {
		return "", err
	}
	// 形如 [<文件系统根>/].fb-trash/<属主>/<条目 ID>/<名称>，前缀本身不得含隐藏目录段。
	owner := strconv.FormatUint(uint64(entry.OwnerID), 10)
	parts := strings.Split(trashPath, "/")
	n := len(parts)
	if n < 4 || parts[n-4] != hiddenRoot || parts[n-3] != owner || parts[n-2] != entry.ID ||
		underHidden(strings.Join(parts[:n-4], "/")) {
		return "", errs.Forbidden("回收站条目路径不安全")
	}
	if err := vfs.ValidateName(parts[n-1]); err != nil {
		return "", err
	}
	return trashPath, nil
}

func (m *Module) restoreFS(ctx context.Context, entry *Entry) (vfs.UserFS, error) {
	owner, err := m.app.Store.GetUser(ctx, entry.OwnerID)
	if err != nil {
		return nil, err
	}
	return m.app.UserFSFor(ctx, owner, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
}

type restoreTarget struct {
	virtual string
	owner   *vfs.Principal
	fs      vfs.UserFS
}

func (m *Module) restoreTargetFor(ctx context.Context, id *auth.Identity, entry *Entry, dest string) (*restoreTarget, error) {
	owner, err := m.app.Store.GetUser(ctx, entry.OwnerID)
	if err != nil {
		return nil, err
	}
	if !owner.Active() && !id.User.IsAdmin() {
		return nil, errs.Forbidden("原分享者账号已停用")
	}
	meta := vfs.ReqMeta{Protocol: vfs.ProtoHTTP}
	ufs, err := m.app.UserFSFor(ctx, owner, meta)
	if err != nil {
		return nil, err
	}
	targetVirtual := entry.VirtualPath
	if strings.TrimSpace(dest) != "" {
		dest, err = vfs.CleanPath(dest)
		if err != nil {
			return nil, err
		}
		dir, err := ufs.Stat(ctx, dest)
		if err != nil {
			return nil, err
		}
		if !dir.IsDir {
			return nil, errs.BadRequest("恢复目标必须是目录")
		}
		targetVirtual, err = vfs.Join(dest, entry.Name)
		if err != nil {
			return nil, err
		}
	}
	resolved, err := ufs.Resolve(ctx, targetVirtual)
	if err != nil {
		return nil, err
	}
	if resolved.Mount == nil {
		return nil, errs.Forbidden("恢复目标必须是存储挂载中的文件或目录")
	}
	root, err := cleanBackendRel(resolved.Mount.Root)
	if err != nil {
		return nil, err
	}
	if resolved.Mount.StorageID != entry.StorageID || root != entry.MountRoot ||
		resolved.Mount.Key != entry.MountKey {
		return nil, errs.Forbidden("恢复目标不在原存储挂载内")
	}
	if err := ufs.Check(ctx, targetVirtual, vfs.PermUpload|vfs.PermMkdir, true); err != nil {
		return nil, err
	}
	return &restoreTarget{
		virtual: targetVirtual, owner: ufs.Principal(), fs: ufs,
	}, nil
}

func (m *Module) restore(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req restoreRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	ids, err := uniqueIDs(req.IDs)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	entries, err := m.loadEntries(r.Context(), id, ids)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	type planned struct {
		entry  *Entry
		source string
		target *restoreTarget
	}
	plans := make([]planned, 0, len(entries))
	for i := range entries {
		source, err := m.trashLocation(&entries[i])
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		backend, err := m.backendFor(r.Context(), &entries[i])
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if _, err := backend.Stat(r.Context(), source); err != nil {
			httpx.Error(w, r, err)
			return
		}
		target, err := m.restoreTargetFor(r.Context(), id, &entries[i], req.Dest)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if _, err := target.fs.Stat(r.Context(), target.virtual); err == nil {
			httpx.Error(w, r, errs.AlreadyExists("恢复目标已存在：%s", target.virtual))
			return
		} else if !errs.IsCode(err, errs.CodeNotFound) {
			httpx.Error(w, r, err)
			return
		}
		plans = append(plans, planned{entry: &entries[i], source: source, target: target})
	}
	// 批量预检完成后再移动；VFS 会按目标虚拟路径重新解析并执行权限、
	// Scope、存储边界和无覆盖原子发布校验。
	moved := make([]planned, 0, len(plans))
	rollback := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			p := moved[i]
			_ = m.app.VFS.RestoreFromTrash(context.Background(), vfs.TrashRestoreRequest{
				Principal: id.Principal(), Owner: p.target.owner,
				Meta:      vfs.ReqMeta{Protocol: vfs.ProtoHTTP},
				StorageID: p.entry.StorageID, MountKey: p.entry.MountKey,
				MountRoot: p.entry.MountRoot, Source: p.source, VirtualPath: p.target.virtual,
			})
		}
	}
	for _, plan := range plans {
		if err := m.app.VFS.RestoreFromTrash(r.Context(), vfs.TrashRestoreRequest{
			Principal: id.Principal(), Owner: plan.target.owner,
			Meta:      vfs.ReqMeta{Protocol: vfs.ProtoHTTP},
			StorageID: plan.entry.StorageID, MountKey: plan.entry.MountKey,
			MountRoot: plan.entry.MountRoot, Source: plan.source, VirtualPath: plan.target.virtual,
		}); err != nil {
			rollback()
			httpx.Error(w, r, err)
			return
		}
		moved = append(moved, plan)
	}
	if err := m.app.DB.WithContext(r.Context()).Where("id IN ?", ids).Delete(&Entry{}).Error; err != nil {
		rollback()
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	for _, plan := range plans {
		if backend, berr := m.backendFor(r.Context(), plan.entry); berr == nil {
			cleanupEmptyTrashEntryDir(r.Context(), backend, plan.source)
		}
	}
	httpx.OK(w, map[string]any{"restored": len(plans)})
}

func (m *Module) permanent(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	ids, err := uniqueIDs(req.IDs)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	entries, err := m.loadEntries(r.Context(), id, ids)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	for i := range entries {
		if err := m.deleteBackendEntry(r.Context(), &entries[i]); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if err := m.app.DB.WithContext(r.Context()).Where("id IN ?", ids).Delete(&Entry{}).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.NoContent(w)
}

func (m *Module) permanentAll(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	tx := m.app.DB.WithContext(r.Context()).Model(&Entry{})
	where, args := m.listFilter(id)
	if where != "" {
		tx = tx.Where(where, args...)
	}
	var entries []Entry
	if err := tx.Find(&entries).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	for i := range entries {
		if err := m.deleteBackendEntry(r.Context(), &entries[i]); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if err := tx.Delete(&Entry{}).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.NoContent(w)
}

func (m *Module) deleteBackendEntry(ctx context.Context, entry *Entry) error {
	backend, err := m.backendFor(ctx, entry)
	if err != nil {
		return err
	}
	source, err := m.trashLocation(entry)
	if err != nil {
		return err
	}
	if _, err := backend.Stat(ctx, source); err != nil {
		return err
	}
	if err := backend.RemoveAll(ctx, source); err != nil {
		return err
	}
	cleanupEmptyTrashEntryDir(ctx, backend, source)
	return nil
}

func cleanupEmptyTrashEntryDir(ctx context.Context, backend vfs.Backend, source string) {
	entryDir := path.Dir(source)
	if entryDir == "." || entryDir == "/" || !vfs.HasTrashSegment(entryDir) {
		return
	}
	_ = backend.Remove(ctx, entryDir)
}
