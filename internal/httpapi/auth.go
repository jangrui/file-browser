package httpapi

import (
	"net/http"
	"strings"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type loginAttempt struct {
	Since    time.Time
	Failures int
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	OTP      string `json:"otp,omitempty"`
}

type meResponse struct {
	User        *store.User        `json:"user"`
	Groups      []store.Membership `json:"groups"`
	Permissions []string           `json:"permissions"`
	Provider    string             `json:"provider"`
	ExpiresAt   time.Time          `json:"expires_at,omitzero"`
}

func (m *Module) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	key := httpx.ClientIP(r) + "|" + strings.ToLower(strings.TrimSpace(req.Username))
	if !m.loginAllowed(key) {
		fail(w, r, errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "登录失败次数过多，请稍后再试"))
		return
	}
	res, err := m.app.Auth.Login(r.Context(), auth.LoginAttempt{
		Username: req.Username, Password: req.Password, OTP: req.OTP,
		IP: httpx.ClientIP(r), UserAgent: r.UserAgent(), Protocol: vfs.ProtoHTTP, Method: "password",
	})
	if err != nil {
		m.recordLoginFailure(key)
		fail(w, r, err)
		return
	}
	m.clearLoginFailures(key)
	m.app.Auth.SetSessionCookie(w, r, res.Token, res.ExpiresAt)
	httpx.OK(w, res)
}

func (m *Module) handleLogout(w http.ResponseWriter, r *http.Request) {
	id, err := m.currentUser(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := auth.CheckCSRF(r, id); err != nil {
		fail(w, r, err)
		return
	}
	m.app.Auth.Logout(r.Context(), id, httpx.ClientIP(r))
	m.app.Auth.ClearSessionCookie(w, r)
	httpx.NoContent(w)
}

func (m *Module) handleMe(w http.ResponseWriter, r *http.Request) {
	id, err := m.currentUser(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, meResponse{
		User: id.User, Groups: id.Groups, Permissions: vfs.ParsePerms(id.User.Permissions).List(),
		Provider: id.Method, ExpiresAt: id.ExpiresAt,
	})
}

func (m *Module) handleProviders(w http.ResponseWriter, r *http.Request) {
	providers := m.providers()
	httpx.OK(w, httpx.NewList(providers, int64(len(providers))))
}

func (m *Module) providers() []auth.Provider {
	out := []auth.Provider{{ID: "local", Name: "账号密码", Type: "local", LoginURL: "/api/v1/auth/login"}}
	out = append(out, m.app.Auth.Providers()...)
	return out
}

type passwordRequest struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

func (m *Module) handlePassword(w http.ResponseWriter, r *http.Request) {
	id, err := m.currentUser(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var req passwordRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Auth.ChangePassword(r.Context(), id.User, req.OldPassword, req.NewPassword); err != nil {
		fail(w, r, err)
		return
	}
	m.app.Auth.ClearSessionCookie(w, r)
	httpx.NoContent(w)
}

func (m *Module) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	cfg := m.app.Cfg
	upload := map[string]any{
		"max_file_size":  int64(cfg.Upload.MaxFileSize),
		"max_text_size":  m.maxTextSize(),
		"chunk_size":     int64(cfg.Upload.ChunkSize),
		"max_zip_files":  cfg.Upload.MaxZipFiles,
		"max_tree_items": cfg.Upload.MaxTreeItems,
	}
	branding := map[string]any{
		"name":          m.app.Settings.String("branding.name", cfg.Branding.Name),
		"logo_url":      m.app.Settings.String("branding.logo_url", cfg.Branding.LogoURL),
		"favicon_url":   m.app.Settings.String("branding.favicon_url", cfg.Branding.FaviconURL),
		"primary_color": m.app.Settings.String("branding.primary_color", cfg.Branding.PrimaryColor),
		"footer":        m.app.Settings.String("branding.footer", cfg.Branding.Footer),
		"login_notice":  m.app.Settings.String("branding.login_notice", cfg.Branding.LoginNotice),

		"subtitle":          m.app.Settings.String("branding.subtitle", cfg.Branding.Subtitle),
		"login_title":       m.app.Settings.String("branding.login_title", cfg.Branding.LoginTitle),
		"login_description": m.app.Settings.String("branding.login_description", cfg.Branding.LoginDesc),
		"default_theme":     m.app.Settings.String("branding.default_theme", cfg.Branding.DefaultTheme),
	}
	httpx.OK(w, map[string]any{
		"version":  core.Version,
		"branding": branding,
		"features": m.app.Features(),
		"upload":   upload,
		"auth": map[string]any{
			"providers":           m.providers(),
			"password_min_length": m.app.Settings.Int(auth.SettingPasswordMinLen, auth.MinPasswordLen),
			"session_ttl_seconds": int64(cfg.Auth.SessionTTL.Seconds()),
		},
	})
}

func (m *Module) loginAllowed(key string) bool {
	now := time.Now()
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	a, ok := m.loginAttempts[key]
	if !ok || now.Sub(a.Since) >= loginWindow {
		delete(m.loginAttempts, key)
		return true
	}
	return a.Failures < maxLoginFailures
}

func (m *Module) recordLoginFailure(key string) {
	now := time.Now()
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	a, ok := m.loginAttempts[key]
	if !ok || now.Sub(a.Since) >= loginWindow {
		a = loginAttempt{Since: now}
	}
	a.Failures++
	m.loginAttempts[key] = a
}

func (m *Module) clearLoginFailures(key string) {
	m.loginMu.Lock()
	delete(m.loginAttempts, key)
	m.loginMu.Unlock()
}
