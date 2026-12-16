// Package core 是应用骨架：配置、App、模块注册、生命周期与优雅退出、路由分组与扩展点。
//
// 底层能力位于子包并在此以类型别名暴露，避免循环依赖：
//
//	core.Config        = config.Config        （internal/core/config）
//	core.EventBus      = bus.Bus              （internal/core/bus）
//	core.Event         = bus.Event
//	core.SettingsStore = settings.Store       （internal/core/settings）
//	core.Locker        = store.Locker         （internal/store）
//
// 错误类型见 internal/core/errs，JSON 响应与分页工具见 internal/core/httpx。
package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/config"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/core/settings"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// Version 构建版本，通过 -ldflags "-X filebrowser/internal/core.Version=..." 注入。
var Version = "dev"

// 类型别名（见包注释）。
type (
	Config        = config.Config
	EventBus      = bus.Bus
	Event         = bus.Event
	SettingsStore = settings.Store
	Locker        = store.Locker
)

// Module 功能模块。Init 中注册路由、迁移模型、订阅事件、注册扩展点；耗时/常驻工作放到 OnStart。
type Module interface {
	Name() string
	Init(app *App) error
}

// App 应用实例。
type App struct {
	Cfg      *Config
	DB       *gorm.DB
	Store    *store.Store
	VFS      *vfs.Manager
	Auth     *auth.Service
	Bus      *EventBus
	Settings *SettingsStore
	Locker   Locker
	Log      *slog.Logger

	Router chi.Router // 根路由（可挂载 /dav 等非 /api 前缀）
	Public chi.Router // /api/v1，无需登录
	API    chi.Router // /api/v1，需登录
	Admin  chi.Router // /api/v1/admin，需管理员

	modules   []Module
	startFns  []hook
	stopFns   []hook
	mws       atomic.Pointer[[]func(http.Handler) http.Handler]
	mwMu      sync.Mutex
	featMu    sync.RWMutex
	features  map[string]any
	serviceMu sync.RWMutex
	services  map[string]any

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	srv    *http.Server
	addr   atomic.Value // string
}

type hook struct {
	name string
	fn   func(ctx context.Context) error
}

// New 按配置创建应用：打开数据库并迁移、加载设置、引导默认存储、初始化 VFS / 认证 / 路由。
func New(ctx context.Context, cfg *Config) (*App, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	umask, _ := cfg.FS.UmaskValue()
	applyUmask(int(umask))

	db, err := store.Open(cfg.DB)
	if err != nil {
		return nil, err
	}
	initialized := false
	defer func() {
		if !initialized {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	}()
	if err := store.AutoMigrate(db); err != nil {
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}
	key, err := settings.LoadMasterKey(cfg.Security.MasterKey, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	ss, err := settings.New(ctx, db, key)
	if err != nil {
		return nil, err
	}
	st := store.New(db)
	b := bus.New()
	if _, err := store.Bootstrap(ctx, db, store.BootstrapOptions{
		StorageName: cfg.Storage.Name, Root: cfg.Storage.Root,
		HomeTemplate: cfg.Storage.HomeTemplate, GroupTemplate: cfg.Storage.GroupTemplate,
		PublicPath: cfg.Storage.PublicPath, DatasetPath: cfg.Storage.DatasetPath,
	}); err != nil {
		return nil, fmt.Errorf("初始化默认存储失败: %w", err)
	}
	vm := vfs.NewManager(st, b, vfs.Options{
		Umask: umask, Chown: cfg.FS.Chown, DefaultUID: cfg.FS.DefaultUID, DefaultGID: cfg.FS.DefaultGID,
		MaxFileSize: int64(cfg.Upload.MaxFileSize),
	})
	if err := vm.Reload(ctx); err != nil {
		return nil, err
	}
	as, err := auth.New(ctx, st, ss, b, auth.Options{
		SessionTTL: cfg.Auth.SessionTTL, CookieName: cfg.Auth.CookieName, CookieSecure: cfg.Server.HTTP.CookieSecure,
	})
	if err != nil {
		_ = vm.Close()
		return nil, err
	}
	a := &App{
		Cfg: cfg, DB: db, Store: st, VFS: vm, Auth: as, Bus: b, Settings: ss,
		Locker: store.NewLocker(db, ""), Log: slog.Default(), features: map[string]any{}, services: map[string]any{},
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	empty := []func(http.Handler) http.Handler{}
	a.mws.Store(&empty)
	a.buildRouter()
	if !vm.ChownEnabled() {
		a.Log.Warn("服务进程非 root 或已关闭 chown：新建文件不会归属到用户 uid/gid", "fs.chown", cfg.FS.Chown)
	}
	initialized = true
	return a, nil
}

func (a *App) buildRouter() {
	r := chi.NewRouter()
	r.Use(httpx.ClientIPMiddleware(httpx.TrustedProxies(a.Cfg.Server.HTTP.TrustedProxies)))
	r.Use(recoverer)
	r.Use(a.dynamicMiddleware)

	api := chi.NewRouter()
	api.NotFound(func(w http.ResponseWriter, r *http.Request) { httpx.Error(w, r, errs.NotFound("接口不存在")) })
	api.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, errs.New(http.StatusMethodNotAllowed, "method_not_allowed", "不支持的请求方法"))
	})
	admin := chi.NewRouter()
	admin.Use(a.Auth.Middleware, auth.RequireAdmin)
	admin.NotFound(func(w http.ResponseWriter, r *http.Request) { httpx.Error(w, r, errs.NotFound("接口不存在")) })

	a.Public = api.With()
	a.API = api.With(a.Auth.Middleware)
	a.Admin = admin
	api.Mount("/admin", admin)
	r.Mount("/api/v1", api)
	r.HandleFunc("/api/*", func(w http.ResponseWriter, r *http.Request) { httpx.Error(w, r, errs.NotFound("接口不存在")) })
	a.Router = r
}

// recoverer 捕获 handler panic 并返回 JSON 500。
func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("HTTP 处理 panic", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
				httpx.Error(w, r, errs.Internal(fmt.Errorf("panic: %v", v)))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// Use 注册全局 HTTP 中间件（作用于所有路由，按注册顺序由外到内；security 的 IP 过滤/限流、audit 等使用）。
// 可在任意时刻调用，对后续请求生效。
func (a *App) Use(mw func(http.Handler) http.Handler) {
	a.mwMu.Lock()
	defer a.mwMu.Unlock()
	cur := *a.mws.Load()
	next := append(append([]func(http.Handler) http.Handler{}, cur...), mw)
	a.mws.Store(&next)
}

func (a *App) dynamicMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mws := *a.mws.Load()
		h := next
		for i := len(mws) - 1; i >= 0; i-- {
			h = mws[i](h)
		}
		h.ServeHTTP(w, r)
	})
}

// Register 注册模块（按顺序 Init）。
func (a *App) Register(mods ...Module) { a.modules = append(a.modules, mods...) }

// Modules 返回已注册模块。
func (a *App) Modules() []Module { return append([]Module(nil), a.modules...) }

// Init 依次初始化全部模块。
func (a *App) Init() error {
	for _, m := range a.modules {
		if err := m.Init(a); err != nil {
			return fmt.Errorf("模块 %s 初始化失败: %w", m.Name(), err)
		}
		a.Log.Debug("模块已初始化", "module", m.Name())
	}
	return nil
}

// Migrate 迁移模块自己的模型（在 Init 中调用）。
func (a *App) Migrate(models ...any) error {
	return store.Migrate(a.DB.WithContext(a.Context()), models...)
}

// OnStart 注册启动钩子（Start 时按注册顺序执行）。ctx 为应用生命周期 context，Stop 时取消，
// 可在钩子中启动后台协程（推荐使用 a.Go）或监听端口；钩子本身应尽快返回。
func (a *App) OnStart(fn func(ctx context.Context) error) {
	a.startFns = append(a.startFns, hook{fn: fn})
}

// OnStop 注册停止钩子（Stop 时按注册逆序执行），ctx 带优雅退出超时。
func (a *App) OnStop(fn func(ctx context.Context) error) {
	a.stopFns = append(a.stopFns, hook{fn: fn})
}

// Go 启动受管后台协程：Stop 时其 ctx 被取消并等待其退出；panic 会被捕获记录。
func (a *App) Go(name string, fn func(ctx context.Context)) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer func() {
			if v := recover(); v != nil {
				slog.Error("后台协程 panic", "name", name, "panic", v, "stack", string(debug.Stack()))
			}
		}()
		fn(a.ctx)
	}()
}

// Context 返回应用生命周期 context（Stop 时取消）。
func (a *App) Context() context.Context { return a.ctx }

// SetFeature 设置功能开关/信息（出现在 /system/info 的 features 中，如 "tus": true）。
func (a *App) SetFeature(name string, v any) {
	a.featMu.Lock()
	defer a.featMu.Unlock()
	a.features[name] = v
}

// Features 返回功能开关快照。
func (a *App) Features() map[string]any {
	a.featMu.RLock()
	defer a.featMu.RUnlock()
	out := make(map[string]any, len(a.features))
	for k, v := range a.features {
		out[k] = v
	}
	return out
}

// Provide 注册跨模块扩展；使用方只依赖自己声明的接口，不引用提供方包。
func (a *App) Provide(name string, value any) {
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	if a.services == nil {
		a.services = make(map[string]any)
	}
	a.services[name] = value
}

// Service 获取已注册的跨模块服务。
func (a *App) Service(name string) (any, bool) {
	a.serviceMu.RLock()
	defer a.serviceMu.RUnlock()
	v, ok := a.services[name]
	return v, ok
}

// Start 执行启动钩子。
func (a *App) Start(ctx context.Context) error {
	for i, h := range a.startFns {
		if err := h.fn(a.ctx); err != nil {
			return fmt.Errorf("启动钩子 #%d 失败: %w", i, err)
		}
	}
	return nil
}

// Stop 优雅退出：关闭 HTTP 服务 → 逆序执行停止钩子 → 取消生命周期 context 并等待后台协程 → 排空事件总线 → 关闭后端与数据库。
func (a *App) Stop(ctx context.Context) error {
	var errsOut []error
	if a.srv != nil {
		if err := a.srv.Shutdown(ctx); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	// HTTP 排空后先取消后台任务，再调用停止钩子，避免钩子等待尚未取消的任务。
	a.cancel()
	for i := len(a.stopFns) - 1; i >= 0; i-- {
		if err := a.stopFns[i].fn(ctx); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		errsOut = append(errsOut, errors.New("等待后台协程退出超时"))
	}
	if err := a.Bus.Close(ctx); err != nil {
		errsOut = append(errsOut, err)
	}
	_ = a.VFS.Close()
	if sqlDB, err := a.DB.DB(); err == nil {
		_ = sqlDB.Close()
	}
	return errors.Join(errsOut...)
}

// Addr 返回 HTTP 实际监听地址（Run 之后可用）。
func (a *App) Addr() string {
	v, _ := a.addr.Load().(string)
	return v
}

// Run 启动应用并阻塞，直到 ctx 取消或收到 SIGINT/SIGTERM，然后优雅退出。
func (a *App) Run(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Start(ctx); err != nil {
		_ = a.Stop(context.Background())
		return err
	}
	hc := a.Cfg.Server.HTTP
	ln, err := net.Listen("tcp", hc.Listen)
	if err != nil {
		_ = a.Stop(context.Background())
		return fmt.Errorf("监听 %s 失败: %w", hc.Listen, err)
	}
	a.addr.Store(ln.Addr().String())
	a.srv = &http.Server{Handler: a.Router, ReadHeaderTimeout: hc.ReadTimeout, BaseContext: func(net.Listener) context.Context { return a.ctx }}
	errCh := make(chan error, 1)
	go func() {
		var err error
		if hc.TLSCert != "" && hc.TLSKey != "" {
			a.srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			err = a.srv.ServeTLS(ln, hc.TLSCert, hc.TLSKey)
		} else {
			err = a.srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	a.Log.Info("HTTP 服务已启动", "addr", ln.Addr().String(), "version", Version)
	var runErr error
	select {
	case <-ctx.Done():
		a.Log.Info("收到退出信号，开始优雅退出")
	case runErr = <-errCh:
	}
	sctx, cancel := context.WithTimeout(context.Background(), hc.ShutdownWait)
	defer cancel()
	if err := a.Stop(sctx); err != nil {
		a.Log.Warn("优雅退出存在错误", "err", err)
	}
	a.Log.Info("服务已停止")
	return runErr
}

// RequestMeta 从 HTTP 请求构造 vfs.ReqMeta。
func RequestMeta(r *http.Request, protocol string) vfs.ReqMeta {
	m := vfs.ReqMeta{Protocol: protocol, IP: httpx.ClientIP(r), UserAgent: r.UserAgent()}
	if id := auth.FromContext(r.Context()); id != nil {
		m.SessionID = id.SessionID
	}
	return m
}

// UserFS 返回当前请求用户的 UserFS（协议 http）；未登录返回 401。
func (a *App) UserFS(r *http.Request) (vfs.UserFS, error) {
	id := auth.FromContext(r.Context())
	if id == nil || id.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	return a.VFS.For(r.Context(), id.Principal(), RequestMeta(r, vfs.ProtoHTTP)), nil
}

// UserFSFor 为指定用户创建 UserFS（后台任务、SFTP 等非 HTTP 场景）。
func (a *App) UserFSFor(ctx context.Context, u *store.User, meta vfs.ReqMeta) (vfs.UserFS, error) {
	gs, err := a.Store.UserMemberships(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return a.VFS.For(ctx, vfs.NewPrincipal(u, gs), meta), nil
}

// CurrentUser 返回当前请求的身份；未登录返回 nil。
func CurrentUser(r *http.Request) *auth.Identity { return auth.FromContext(r.Context()) }

// ShutdownTimeout 默认优雅退出时间。
const ShutdownTimeout = 15 * time.Second
