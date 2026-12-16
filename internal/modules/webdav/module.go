// Package webdav 提供经过统一认证与 UserFS 的 WebDAV 服务。
package webdav

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"filebrowser/internal/core"
	"filebrowser/internal/core/httpx"
)

// Module 注册 WebDAV 路由，并在配置了独立监听地址时启动附加 HTTP(S) 服务。
type Module struct {
	mu     sync.Mutex
	server *http.Server
}

// New 创建 WebDAV 模块。
func New() core.Module { return &Module{} }

// Name 返回模块名。
func (*Module) Name() string { return "webdav" }

// Init 注册 WebDAV 处理器。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.Cfg == nil || app.Router == nil || app.Auth == nil || app.VFS == nil || app.DB == nil || app.Locker == nil {
		return errors.New("WebDAV 模块依赖未初始化")
	}
	cfg := app.Cfg.WebDAV
	if !cfg.Enabled {
		app.SetFeature("webdav", false)
		return nil
	}
	for _, method := range []string{"PROPFIND", "PROPPATCH", "MKCOL", "COPY", "MOVE", "LOCK", "UNLOCK"} {
		chi.RegisterMethod(method)
	}
	prefix, err := normalizePrefix(cfg.Prefix)
	if err != nil {
		return err
	}
	if err := app.Migrate(&lockRecord{}); err != nil {
		return fmt.Errorf("迁移 WebDAV 锁表失败: %w", err)
	}
	handler := newHandler(app, prefix)
	app.Router.Handle(prefix, handler)
	app.Router.Handle(prefix+"/*", handler)
	app.SetFeature("webdav", true)

	listen := strings.TrimSpace(cfg.Listen)
	if listen == "" {
		return nil
	}
	app.OnStart(func(context.Context) error {
		return m.start(app, listen, prefix, handler)
	})
	app.OnStop(func(ctx context.Context) error {
		m.mu.Lock()
		srv := m.server
		m.mu.Unlock()
		if srv == nil {
			return nil
		}
		err := srv.Shutdown(ctx)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	return nil
}

func normalizePrefix(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "/dav"
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("WebDAV prefix 必须以 / 开头")
	}
	if strings.ContainsAny(raw, "?#\\\x00") {
		return "", fmt.Errorf("WebDAV prefix 包含非法字符")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("WebDAV prefix 不能包含 ..")
		}
	}
	clean := path.Clean(raw)
	if clean == "/" || clean == "/api" || strings.HasPrefix(clean, "/api/") {
		return "", fmt.Errorf("WebDAV prefix 不能占用根路径或 API 路径")
	}
	return clean, nil
}

func (m *Module) start(app *core.App, listen, prefix string, handler http.Handler) error {
	m.mu.Lock()
	if m.server != nil {
		m.mu.Unlock()
		return errors.New("WebDAV 独立监听已启动")
	}
	m.mu.Unlock()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("监听 WebDAV 地址 %s 失败: %w", listen, err)
	}
	trusted := httpx.TrustedProxies(app.Cfg.Server.HTTP.TrustedProxies)
	wrapped := httpx.ClientIPMiddleware(trusted)(handler)
	srv := &http.Server{
		Handler:           wrapped,
		ReadHeaderTimeout: app.Cfg.Server.HTTP.ReadTimeout,
		BaseContext: func(net.Listener) context.Context {
			return app.Context()
		},
	}
	m.mu.Lock()
	if m.server != nil {
		m.mu.Unlock()
		_ = ln.Close()
		return errors.New("WebDAV 独立监听已启动")
	}
	m.server = srv
	m.mu.Unlock()

	app.Log.Info("WebDAV 独立服务已启动", "addr", ln.Addr().String(), "prefix", prefix)
	app.Go("webdav-listener", func(ctx context.Context) {
		var serveErr error
		hc := app.Cfg.Server.HTTP
		if hc.TLSCert != "" && hc.TLSKey != "" {
			serveErr = srv.ServeTLS(ln, hc.TLSCert, hc.TLSKey)
		} else {
			serveErr = srv.Serve(ln)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && ctx.Err() == nil {
			app.Log.Error("WebDAV 独立服务异常退出", "err", serveErr)
		}
	})
	return nil
}
