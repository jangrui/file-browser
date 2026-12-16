package vfs

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"sync"

	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
)

// Options Manager 选项（Umask 为 0 时新建目录 0777 / 文件 0666，core 会传入配置值，默认 0027）。
type Options struct {
	Umask       fs.FileMode // 默认 0027
	Chown       string      // auto|on|off
	DefaultUID  int
	DefaultGID  int
	MaxFileSize int64 // 单文件上限，0 不限
}

// Manager 管理存储后端、挂载解析与扩展点，并为主体创建 UserFS。
type Manager struct {
	st    *store.Store
	bus   *bus.Bus
	opts  Options
	bopts BackendOptions
	chown bool

	mu        sync.RWMutex
	factories map[string]BackendFactory
	backends  map[uint]*backendEntry
	storages  map[uint]store.Storage
	mounts    []store.Mount
	loaded    bool
	quota     QuotaChecker
	deleteIC  DeleteInterceptor
	resolvers []namedResolver
	uploadV   []UploadValidator
	ensured   sync.Map // storageID:path -> struct{}
}

type backendEntry struct {
	sig string
	b   Backend
}

type namedResolver struct {
	name string
	fn   MountResolver
}

// NewManager 创建 Manager 并注册内置 local 后端。
func NewManager(st *store.Store, b *bus.Bus, o Options) *Manager {
	if b == nil {
		b = bus.New()
	}
	m := &Manager{
		st: st, bus: b, opts: o,
		bopts:     BackendOptions{FileMode: 0o666 &^ o.Umask, DirMode: 0o777 &^ o.Umask},
		factories: map[string]BackendFactory{store.StorageLocal: LocalFactory},
		backends:  map[uint]*backendEntry{},
		quota:     NoQuota{},
	}
	switch o.Chown {
	case "on", "true":
		m.chown = true
	case "off", "false":
		m.chown = false
	default:
		m.chown = os.Geteuid() == 0
	}
	return m
}

// Store 返回仓储。
func (m *Manager) Store() *store.Store { return m.st }

// Bus 返回事件总线。
func (m *Manager) Bus() *bus.Bus { return m.bus }

// ChownEnabled 新建文件后是否 chown（进程具备 CAP_CHOWN 时）。
func (m *Manager) ChownEnabled() bool { return m.chown }

// BackendOptions 返回后端创建参数（已应用 umask）。
func (m *Manager) BackendOptions() BackendOptions { return m.bopts }

// MaxFileSize 单文件上限（0 不限）。
func (m *Manager) MaxFileSize() int64 { return m.opts.MaxFileSize }

// RegisterBackendFactory 注册存储后端工厂（s3fs 模块注册 "s3"）。
func (m *Manager) RegisterBackendFactory(typ string, f BackendFactory) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.factories[typ] = f
}

// BackendTypes 返回已注册的后端类型。
func (m *Manager) BackendTypes() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.factories))
	for k := range m.factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// SetQuotaChecker 设置配额检查器（quota 模块）；nil 恢复为不限制。
func (m *Manager) SetQuotaChecker(q QuotaChecker) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q == nil {
		q = NoQuota{}
	}
	m.quota = q
}

// QuotaChecker 返回当前配额检查器。
func (m *Manager) QuotaChecker() QuotaChecker {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.quota
}

// SetDeleteInterceptor 设置删除拦截器（trash 模块）；nil 取消拦截。
func (m *Manager) SetDeleteInterceptor(d DeleteInterceptor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteIC = d
}

func (m *Manager) deleteInterceptor() DeleteInterceptor {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.deleteIC
}

// AddMountResolver 注册额外挂载解析钩子（share 模块注入「共享给我的」）。
func (m *Manager) AddMountResolver(name string, fn MountResolver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolvers = append(m.resolvers, namedResolver{name: name, fn: fn})
}

// AddUploadValidator 注册上传发布前检查器。支持 UploadValidator、UploadValidatorFunc、
// 对应函数以及仅有 Validate(context.Context, UploadCandidate) error 方法的兼容实现。
// validators 按注册顺序串行执行，首个错误立即终止发布。
func (m *Manager) AddUploadValidator(v any) {
	var validator UploadValidator
	switch x := v.(type) {
	case nil:
		return
	case UploadValidator:
		validator = x
	case func(context.Context, UploadCandidate) error:
		validator = UploadValidatorFunc(x)
	case interface {
		Validate(context.Context, UploadCandidate) error
	}:
		validator = uploadValidateAdapter{x}
	default:
		slog.Error("忽略不支持的 UploadValidator 类型", "type", fmt.Sprintf("%T", v))
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploadV = append(m.uploadV, validator)
}

type uploadValidateAdapter struct {
	v interface {
		Validate(context.Context, UploadCandidate) error
	}
}

func (a uploadValidateAdapter) ValidateUpload(ctx context.Context, candidate UploadCandidate) error {
	return a.v.Validate(ctx, candidate)
}

func (m *Manager) uploadValidators() []UploadValidator {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]UploadValidator(nil), m.uploadV...)
}

// UploadValidationState 可选接口用于动态声明上传检查当前是否启用。
// 未实现该接口的 validator 默认视为启用；所有 validator 均明确禁用时才允许
// 无法 staging 的 OpenWriter 写入。
type UploadValidationState interface {
	UploadValidationEnabled() bool
}

func uploadValidatorEnabled(v UploadValidator) bool {
	if state, ok := v.(UploadValidationState); ok {
		return state.UploadValidationEnabled()
	}
	return true
}

func (m *Manager) uploadValidationEnabled() bool {
	for _, validator := range m.uploadValidators() {
		if uploadValidatorEnabled(validator) {
			return true
		}
	}
	return false
}

// RestoreFromTrash 是回收站受信恢复入口。调用方只提供回收站记录中的源路径和
// 用户目标虚拟路径；VFS 重新解析目标并执行当前主体权限、Scope、挂载及只读检查，
// 不接受调用方提供的 raw 目标 BackendPath。
func (m *Manager) RestoreFromTrash(ctx context.Context, req TrashRestoreRequest) error {
	if req.Principal == nil {
		return errs.Unauthorized("回收站恢复缺少访问主体")
	}
	if req.Principal.UserID == 0 {
		return errs.Forbidden("回收站恢复拒绝匿名主体")
	}
	targetPrincipal := req.Owner
	if targetPrincipal == nil {
		targetPrincipal = req.Principal
	}
	if targetPrincipal.UserID == 0 {
		return errs.Forbidden("回收站恢复缺少有效原属主")
	}
	src, err := cleanBackendPath(req.Source)
	if err != nil {
		return err
	}
	if !isTrashItemPath(src) {
		return errs.Forbidden("回收站恢复源不在隐藏目录")
	}
	virtualPath, err := CleanPath(req.VirtualPath)
	if err != nil {
		return err
	}

	ufs := &userFS{m: m, p: targetPrincipal, meta: req.Meta}
	target, err := ufs.Resolve(ctx, virtualPath)
	if err != nil {
		return err
	}
	if target.Mount == nil {
		return errs.Forbidden("恢复目标必须是存储挂载中的文件或目录")
	}
	if !canRestoreFor(ctx, req.Principal, targetPrincipal, target) {
		return errs.Forbidden("不能恢复其他用户的该挂载条目")
	}
	if target.Mount.StorageID != req.StorageID || target.Mount.Key != req.MountKey {
		return errs.Forbidden("恢复目标不在原存储挂载内")
	}
	root, err := cleanBackendPath(req.MountRoot)
	if err != nil {
		return err
	}
	mountRoot, err := cleanBackendPath(target.Mount.Root)
	if err != nil {
		return err
	}
	if root != mountRoot {
		return errs.Forbidden("恢复目标挂载根不一致")
	}
	dst, err := cleanBackendPath(target.BackendPath)
	if err != nil {
		return err
	}
	base, err := cleanBackendPath(target.Mount.backendBasePath())
	if err != nil {
		return err
	}
	if dst == base {
		return errs.Forbidden("不能恢复到挂载根目录本身")
	}
	if !isUnderBackendRoot(dst, base) {
		return errs.Forbidden("恢复目标越出挂载边界")
	}
	if HasTrashSegment(dst) {
		return errs.Forbidden("不能恢复到回收站隐藏目录")
	}
	if err := ufs.check(target, PermUpload, true); err != nil {
		return err
	}
	parent := &Resolved{
		VirtualPath: path.Dir(target.VirtualPath),
		DisplayPath: path.Dir(target.DisplayPath),
		Mount:       target.Mount,
		Rel:         path.Dir(target.Rel),
		BackendPath: path.Dir(dst),
	}
	if err := ufs.check(parent, PermMkdir, true); err != nil {
		return err
	}

	bound, err := target.Mount.accessBackend()
	if err != nil {
		return err
	}
	if _, err := bound.Stat(ctx, dst); err == nil {
		return errs.AlreadyExists("恢复目标已存在")
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		return err
	}
	if src == dst || path.Dir(src) == dst {
		return errs.BadRequest("回收站源与恢复目标冲突")
	}

	raw := target.Mount.StorageBackend
	if raw == nil {
		raw = target.Mount.Backend
	}
	local, ok := raw.(*Local)
	if !ok {
		return errs.NotSupported("当前存储不支持经过安全边界校验的回收站恢复")
	}
	return local.restoreFromTrash(ctx, src, dst, base)
}

// visibleGroups 返回组挂载需展开的用户组：管理员可见全部用户组，普通用户仅可见所属组。
// 查询失败时退回管理员自身的成员关系，不影响其他挂载。
func (m *Manager) visibleGroups(ctx context.Context, p *Principal, admin bool) []store.Membership {
	if !admin {
		return append([]store.Membership{}, p.Groups...)
	}
	all, _, err := m.st.ListGroups(ctx, "", 0, 0)
	if err != nil {
		slog.Warn("查询全部用户组失败，管理员仅显示所属组", "err", err)
		return append([]store.Membership{}, p.Groups...)
	}
	out := make([]store.Membership, 0, len(all))
	for _, g := range all {
		out = append(out, store.Membership{GroupID: g.ID, Name: g.Name, DisplayName: g.DisplayName, GID: g.GID})
	}
	return out
}

func canRestoreFor(ctx context.Context, actor, owner *Principal, target *Resolved) bool {
	if actor.UserID == owner.UserID {
		return true
	}
	if !actor.IsAdmin() {
		if target.Mount == nil || target.Mount.Kind != store.MountGroup {
			return false
		}
		parts := strings.Split(target.Mount.Key, "/")
		if len(parts) != 2 || parts[0] != "groups" || parts[1] == "" {
			return false
		}
		var group store.Membership
		found := false
		for _, membership := range actor.Groups {
			if membership.Name == parts[1] {
				group = membership
				found = true
				break
			}
		}
		if !found || !group.IsAdmin || group.ReadOnly {
			return false
		}
		return IsPathUnder(target.VirtualPath, "/groups/"+group.Name)
	}
	return true
}

func isUnderBackendRoot(name, root string) bool {
	return name == root || strings.HasPrefix(name, root+"/")
}

// Reload 重新加载存储与挂载配置（管理端修改后调用；配置变化的后端会被重建）。
func (m *Manager) Reload(ctx context.Context) error {
	sts, err := m.st.ListStorages(ctx)
	if err != nil {
		return err
	}
	mounts, err := m.st.ListMounts(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storages = map[uint]store.Storage{}
	for _, s := range sts {
		m.storages[s.ID] = s
		if e, ok := m.backends[s.ID]; ok && e.sig != storageSig(s) {
			_ = e.b.Close()
			delete(m.backends, s.ID)
		}
	}
	for id, e := range m.backends {
		if _, ok := m.storages[id]; !ok {
			_ = e.b.Close()
			delete(m.backends, id)
		}
	}
	m.mounts = mounts
	m.loaded = true
	m.ensured.Clear()
	return nil
}

func storageSig(s store.Storage) string {
	return s.Type + "|" + string(s.Config) + fmt.Sprint(s.Enabled)
}

func (m *Manager) ensureLoaded(ctx context.Context) error {
	m.mu.RLock()
	loaded := m.loaded
	m.mu.RUnlock()
	if loaded {
		return nil
	}
	return m.Reload(ctx)
}

// Backend 返回存储对应的后端（按需创建并缓存）。
func (m *Manager) Backend(ctx context.Context, storageID uint) (Backend, error) {
	if err := m.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	if e, ok := m.backends[storageID]; ok {
		m.mu.RUnlock()
		return e.b, nil
	}
	st, ok := m.storages[storageID]
	f := m.factories[st.Type]
	m.mu.RUnlock()
	if !ok {
		return nil, errs.NotFound("存储不存在")
	}
	if !st.Enabled {
		return nil, errs.New(503, errs.CodeUnavailable, "存储 %s 已停用", st.Name)
	}
	if f == nil {
		return nil, errs.New(503, errs.CodeUnavailable, "存储类型 %s 未注册", st.Type)
	}
	b, err := f(ctx, st, m.bopts)
	if err != nil {
		return nil, errs.New(503, errs.CodeUnavailable, "存储 %s 不可用", st.Name).Wrap(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.backends[storageID]; ok { // 并发创建
		_ = b.Close()
		return e.b, nil
	}
	m.backends[storageID] = &backendEntry{sig: storageSig(st), b: b}
	return b, nil
}

// Close 关闭全部后端。
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.backends {
		_ = e.b.Close()
		delete(m.backends, id)
	}
	return nil
}

// ResolveMounts 计算主体可见的挂载（含 MountResolver 注入的挂载），按 SortOrder、Key 排序。
func (m *Manager) ResolveMounts(ctx context.Context, p *Principal) ([]MountView, error) {
	if err := m.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	mounts := append([]store.Mount(nil), m.mounts...)
	storages := m.storages
	resolvers := append([]namedResolver(nil), m.resolvers...)
	m.mu.RUnlock()

	if p == nil {
		return nil, errs.Unauthorized("缺少访问主体")
	}
	admin := p.IsAdmin()
	var views []MountView
	var groups []store.Membership // 用户组挂载展开用，首次遇到组挂载时再查询
	for i := range mounts {
		mt := &mounts[i]
		if !mt.Enabled {
			continue
		}
		st, ok := storages[mt.StorageID]
		if !ok || !st.Enabled {
			continue
		}
		be, err := m.Backend(ctx, mt.StorageID)
		if err != nil {
			slog.Warn("挂载的存储不可用，已跳过", "mount", mt.Key, "err", err)
			continue
		}
		base := MountView{
			Key: mt.Key, Kind: mt.Kind, Name: mt.Name, MountID: mt.ID, StorageID: st.ID, StorageName: st.Name,
			SortOrder: mt.SortOrder, Backend: be, ReadOnly: mt.ReadOnly && !admin,
		}
		add := func(v MountView, group string, gid int) {
			root, err := ExpandTemplate(mt.PathTemplate, p, group, gid)
			if err != nil {
				slog.Warn("挂载路径模板展开失败", "mount", mt.Key, "err", err)
				return
			}
			v.Root = root
			if v.Path == "" {
				v.Path = "/" + v.Key
			}
			m.configureMountModes(&v)
			if mt.AutoCreate {
				m.ensureDir(ctx, &v, p)
			}
			views = append(views, v)
		}
		switch mt.Kind {
		case store.MountHome:
			if p.Username == "" {
				continue
			}
			v := base
			v.Path = "/" + strings.Trim(mt.Key, "/") + "/" + p.Username
			add(v, "", 0)
		case store.MountGroup:
			if groups == nil {
				groups = m.visibleGroups(ctx, p, admin)
			}
			for _, g := range groups {
				v := base
				v.Key = mt.Key + "/" + g.Name
				// 显示名优先，未设置时回退到组标识；挂载 Key/路径仍使用组标识
				v.Name = g.Name
				if dn := strings.TrimSpace(g.DisplayName); dn != "" {
					v.Name = dn
				}
				v.ReadOnly = (mt.ReadOnly || g.ReadOnly) && !admin
				v.OwnerGID = g.GID
				add(v, g.Name, g.GID)
			}
		case store.MountPublic:
			add(base, "", 0)
		default: // dataset / custom
			if mt.RequireGrant && !admin {
				g, ok := matchGrant(mt.Grants, p)
				if !ok {
					continue
				}
				base.ReadOnly = base.ReadOnly || g.ReadOnly
			}
			add(base, "", 0)
		}
	}
	for _, r := range resolvers {
		extra, err := r.fn(ctx, p)
		if err != nil {
			slog.Warn("挂载解析钩子失败", "resolver", r.name, "err", err)
			continue
		}
		for _, v := range extra {
			if v.Key == "" || v.Backend == nil {
				continue
			}
			if v.Source == "" {
				v.Source = r.name
			}
			v.Key = strings.Trim(v.Key, "/")
			v.Path = "/" + v.Key
			if c, err := cleanBackendPath(v.Root); err == nil {
				v.Root = c
				m.configureMountModes(&v)
				views = append(views, v)
			}
		}
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].SortOrder != views[j].SortOrder {
			return views[i].SortOrder < views[j].SortOrder
		}
		return views[i].Key < views[j].Key
	})
	// 去重：同 Key 保留第一个
	seen := map[string]bool{}
	out := views[:0]
	for _, v := range views {
		if seen[v.Key] {
			continue
		}
		seen[v.Key] = true
		if p.Scope != nil {
			v.ReadOnly = v.ReadOnly || p.Scope.ReadOnly
		}
		out = append(out, v)
	}
	if p.Scope != nil {
		return bindScopeMounts(out, p.Scope)
	}
	if err := bindMountBackends(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *Manager) configureMountModes(v *MountView) {
	if v == nil {
		return
	}
	v.NewDirMode = m.bopts.DirMode
	v.NewFileMode = m.bopts.FileMode
	if v.Kind == store.MountGroup && !v.ReadOnly {
		v.NewDirMode = fs.ModeSetgid | 0o770
		v.NewFileMode = 0o660
	}
}

func bindMountBackends(views []MountView) error {
	for i := range views {
		raw := views[i].Backend
		if views[i].StorageBackend != nil {
			raw = views[i].StorageBackend
		}
		bound, err := newBoundedBackend(raw, views[i].Root)
		if err != nil {
			return err
		}
		views[i].backendBase = views[i].Root
		views[i].StorageBackend = raw
		views[i].Backend = bound
		views[i].boundBackend = bound
	}
	return nil
}

// bindScopeMounts 将受限主体收缩到一个明确的挂载边界。Scope 为 "/" 时允许全部
// 挂载，但每个挂载仍各自绑定到自己的 Root；子树 Scope 不信任挂载 Root 的宽边界。
func bindScopeMounts(views []MountView, scope *Scope) ([]MountView, error) {
	if len(views) == 0 {
		return nil, errs.NotFound("受限范围没有可用挂载")
	}
	if scope == nil || strings.TrimSpace(scope.Root) == "" {
		return nil, errs.BadRequest("受限范围缺少根路径")
	}
	root, err := CleanPath(scope.Root)
	if err != nil {
		return nil, err
	}
	if root == "/" {
		out := append([]MountView(nil), views...)
		for i := range out {
			out[i].ReadOnly = out[i].ReadOnly || scope.ReadOnly
		}
		if err := bindMountBackends(out); err != nil {
			return nil, err
		}
		return out, nil
	}

	best := -1
	for i := range views {
		if !IsPathUnder(root, views[i].Path) {
			continue
		}
		if best < 0 || len(views[i].Path) > len(views[best].Path) {
			best = i
		}
	}
	if best < 0 {
		return nil, errs.NotFound("受限范围不在可访问挂载内")
	}
	v := views[best]
	rel := strings.TrimPrefix(strings.TrimPrefix(root, v.Path), "/")
	boundRoot := joinBackend(v.Root, rel)
	raw := v.Backend
	if v.StorageBackend != nil {
		raw = v.StorageBackend
	}
	bound, err := newBoundedBackend(raw, boundRoot)
	if err != nil {
		return nil, err
	}
	v.Path = root
	v.ReadOnly = v.ReadOnly || scope.ReadOnly
	v.backendBase = boundRoot
	v.StorageBackend = raw
	v.Backend = bound
	v.boundBackend = bound
	return []MountView{v}, nil
}

func matchGrant(gs store.GrantList, p *Principal) (store.Grant, bool) {
	var best store.Grant
	found := false
	for _, g := range gs {
		ok := (g.Type == "user" && g.ID == p.UserID)
		if g.Type == "group" {
			_, ok = p.InGroup(g.ID)
		}
		if ok {
			if !found || (best.ReadOnly && !g.ReadOnly) {
				best = g
			}
			found = true
		}
	}
	return best, found
}

// ensureDir 确保挂载根目录存在（home 目录创建后归属用户）。
func (m *Manager) ensureDir(ctx context.Context, v *MountView, p *Principal) {
	key := fmt.Sprintf("%d:%s", v.StorageID, v.Root)
	if _, ok := m.ensured.Load(key); ok {
		return
	}
	bound, err := newBoundedBackend(v.Backend, v.Root)
	if err != nil {
		slog.Warn("绑定挂载根失败", "mount", v.Key, "root", v.Root, "err", err)
		return
	}
	if _, err := bound.Stat(ctx, v.Root); err != nil {
		if !errs.IsCode(err, errs.CodeNotFound) {
			slog.Warn("检查挂载目录失败", "mount", v.Key, "root", v.Root, "err", err)
			return
		}
		if err := ensureBackendDir(ctx, v.Backend, v.Root); err != nil {
			slog.Warn("自动创建挂载目录失败", "mount", v.Key, "root", v.Root, "err", err)
			return
		}
		bound, err = newBoundedBackend(v.Backend, v.Root)
		if err != nil {
			slog.Warn("创建后绑定挂载根失败", "mount", v.Key, "root", v.Root, "err", err)
			return
		}
	}
	if m.chown && bound.Capabilities().Chown {
		uid, gid := m.owner(v, p)
		if v.Kind == store.MountHome && uid > 0 {
			_ = bound.Chown(ctx, v.Root, uid, gid)
		} else if v.Kind == store.MountGroup && v.OwnerGID > 0 {
			_ = bound.Chown(ctx, v.Root, 0, v.OwnerGID)
		}
	}
	if bound.Capabilities().Chmod {
		if v.Kind == store.MountGroup && !v.ReadOnly {
			for parent := path.Dir(v.Root); ; parent = path.Dir(parent) {
				_ = chmodMountPath(ctx, v.Backend, parent, 0o711)
				if parent == "." {
					break
				}
			}
		}
		if v.NewDirMode != 0 {
			chmod, ok := bound.(Chmodder)
			if !ok {
				return
			}
			_ = chmod.Chmod(ctx, v.Root, v.NewDirMode)
		}
	}
	m.ensured.Store(key, struct{}{})
}

func ensureBackendDir(ctx context.Context, backend Backend, name string) error {
	if local, ok := backend.(*Local); ok {
		return local.ensureDirSafe(ctx, name)
	}
	return backend.MkdirAll(ctx, name)
}

func chmodMountPath(ctx context.Context, backend Backend, name string, mode fs.FileMode) error {
	bound, err := newBoundedBackend(backend, name)
	if err != nil {
		return err
	}
	if !bound.Capabilities().Chmod {
		return nil
	}
	chmod, ok := bound.(Chmodder)
	if !ok {
		return errs.NotSupported("存储声明了 chmod 能力但未实现 Chmodder")
	}
	return chmod.Chmod(ctx, name, mode)
}

// owner 计算新建文件的 uid/gid。
func (m *Manager) owner(v *MountView, p *Principal) (int, int) {
	uid, gid := p.UID, p.GID
	if uid == 0 {
		uid = m.opts.DefaultUID
	}
	if gid == 0 {
		gid = m.opts.DefaultGID
	}
	if v != nil {
		if v.OwnerUID > 0 {
			uid = v.OwnerUID
		}
		if v.OwnerGID > 0 {
			gid = v.OwnerGID
		}
	}
	return uid, gid
}

// For 为主体创建 UserFS（轻量，可按请求创建）。
func (m *Manager) For(ctx context.Context, p *Principal, meta ReqMeta) UserFS {
	if meta.Protocol == "" {
		meta.Protocol = ProtoSystem
	}
	return &userFS{m: m, p: p, meta: meta}
}
