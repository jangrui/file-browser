// Package sftpd 提供仅限 SFTP 子系统的 SSH 服务。
//
// 所有用户文件操作都通过 vfs.UserFS 完成。服务不提供 shell、exec、端口转发或
// 直接本地路径访问；MFA 钩子要求第二次认证时安全拒绝，而不是绕过 MFA。
package sftpd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/ssh"

	"filebrowser/internal/core"
	"filebrowser/internal/store"
)

const (
	hostKeyIDExtension      = "filebrowser.user_id"
	keyIDExtension          = "filebrowser.ssh_key_id"
	keyFingerprintExtension = "filebrowser.ssh_key_fingerprint"
	authMethodExtension     = "filebrowser.auth_method"
	tokenVersionExtension   = "filebrowser.token_version"

	defaultHandshakeTimeout          = 30 * time.Second
	defaultSessionRevalidateInterval = 5 * time.Second
)

// Module 是 SFTP 功能模块。
type Module struct {
	app *core.App

	enabled      bool
	listen       string
	hostKeyPaths []string
	sshConfig    *ssh.ServerConfig

	handshakeTimeout   time.Duration
	revalidateInterval time.Duration

	mu       sync.Mutex
	listener net.Listener
	addr     string
	conns    map[net.Conn]struct{}
	stopping bool
}

// New 返回模块实例。
func New() core.Module {
	return &Module{
		conns:              make(map[net.Conn]struct{}),
		handshakeTimeout:   defaultHandshakeTimeout,
		revalidateInterval: defaultSessionRevalidateInterval,
	}
}

// Name 实现 core.Module。
func (*Module) Name() string { return "sftpd" }

// Init 迁移公钥表、注册公钥 API，并准备 SSH 服务。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.Cfg == nil || app.Auth == nil || app.API == nil || app.VFS == nil {
		return errors.New("SFTP 初始化参数无效")
	}
	m.app = app
	m.enabled = app.Cfg.SFTP.Enabled
	m.listen = app.Cfg.SFTP.Listen
	if m.listen == "" {
		m.listen = ":2022"
	}
	m.hostKeyPaths = append([]string(nil), app.Cfg.SFTP.HostKeys...)

	if err := app.Migrate(&store.SSHKey{}); err != nil {
		return fmt.Errorf("迁移 SFTP 公钥模型失败: %w", err)
	}
	m.registerKeyRoutes(app.API)
	app.SetFeature("sftp", m.enabled)

	if !m.enabled {
		return nil
	}

	cfg, err := m.buildSSHConfig()
	if err != nil {
		return err
	}
	m.sshConfig = cfg
	app.OnStart(m.start)
	app.OnStop(m.stop)
	return nil
}

// Addr 返回实际监听地址，供测试及启动日志使用。
func (m *Module) Addr() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addr
}

func (m *Module) start(ctx context.Context) error {
	ln, err := net.Listen("tcp", m.listen)
	if err != nil {
		return fmt.Errorf("监听 SFTP 地址 %s 失败: %w", m.listen, err)
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		_ = ln.Close()
		return errors.New("SFTP 服务正在停止")
	}
	m.listener = ln
	m.addr = ln.Addr().String()
	m.mu.Unlock()

	m.app.SetFeature("sftp_addr", m.addr)
	m.app.Log.Info("SFTP 服务已启动", "addr", m.addr)
	m.app.Go("sftpd.accept", func(runCtx context.Context) {
		m.accept(runCtx, ln)
	})
	return nil
}

func (m *Module) accept(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) && m.app.Log != nil {
				m.app.Log.Warn("接受 SFTP 连接失败", "err", err)
			}
			return
		}
		if !m.track(conn) {
			_ = conn.Close()
			return
		}
		m.app.Go("sftpd.connection", func(runCtx context.Context) {
			defer m.untrack(conn)
			defer conn.Close()
			if err := m.serveConn(runCtx, conn); err != nil && runCtx.Err() == nil && m.app.Log != nil {
				m.app.Log.Debug("SFTP 连接结束", "remote", conn.RemoteAddr().String(), "err", err)
			}
		})
	}
}

func (m *Module) track(conn net.Conn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return false
	}
	m.conns[conn] = struct{}{}
	return true
}

func (m *Module) untrack(conn net.Conn) {
	m.mu.Lock()
	delete(m.conns, conn)
	m.mu.Unlock()
}

func (m *Module) stop(context.Context) error {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil
	}
	m.stopping = true
	ln := m.listener
	conns := make([]net.Conn, 0, len(m.conns))
	for conn := range m.conns {
		conns = append(conns, conn)
	}
	m.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
	return nil
}

func (m *Module) registerKeyRoutes(r chi.Router) {
	r.Get("/sftp/keys", m.listKeys)
	r.Post("/sftp/keys", m.createKey)
	r.Get("/sftp/keys/{id}", m.getKey)
	r.Put("/sftp/keys/{id}", m.updateKey)
	r.Delete("/sftp/keys/{id}", m.deleteKey)
}

func resolveStatePath(dataDir, name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(dataDir, name)
}

func logAuthError(app *core.App, remote net.Addr, username string, err error) {
	if app != nil && app.Log != nil {
		app.Log.Debug("SFTP 认证失败", "remote", remote.String(), "username", username, "err", err)
	}
}

func remoteHost(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err == nil {
		return host
	}
	return addr.String()
}

func clientVersion(conn ssh.ConnMetadata) string {
	if conn == nil {
		return ""
	}
	return string(conn.ClientVersion())
}
