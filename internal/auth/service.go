// Package auth 提供本地登录、JWT 会话、认证中间件、密码哈希与扩展点：
//
//   - Authenticator：附加认证方式（apikey 模块注册 X-API-Key）；
//   - LoginHook：登录前检查 / 凭据校验后的二次校验 / 成功与失败回调（mfa、security 模块注册）；
//   - LoginExternal：外部身份登录入口（oidc 模块调用，完成 JIT 开户与会话签发）；
//   - Provider：登录页展示的外部登录方式（oidc 模块注册）。
package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/settings"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// 设置键。
const (
	SettingJWTSecret      = "auth.jwt_secret"
	SettingPasswordMinLen = "auth.password_min_length"
)

// 认证方式。
const (
	MethodCookie = "cookie"
	MethodBearer = "bearer"
	MethodAPIKey = "apikey"
)

// Options 认证服务选项。
type Options struct {
	SessionTTL   time.Duration
	CookieName   string
	CookieSecure string // auto|true|false
}

// Service 认证服务。
type Service struct {
	st       *store.Store
	settings *settings.Store
	bus      *bus.Bus
	opts     Options
	secret   []byte

	mu             sync.RWMutex
	hooks          []LoginHook
	authenticators []Authenticator
	providers      []Provider
}

// New 创建认证服务；JWT 密钥首次启动随机生成并加密存入设置。
func New(ctx context.Context, st *store.Store, ss *settings.Store, b *bus.Bus, o Options) (*Service, error) {
	if o.SessionTTL <= 0 {
		o.SessionTTL = 24 * time.Hour
	}
	if o.CookieName == "" {
		o.CookieName = "fb_token"
	}
	if b == nil {
		b = bus.New()
	}
	s := &Service{st: st, settings: ss, bus: b, opts: o}
	// 多实例首次启动只能生成一份签名密钥，否则各实例签发的会话互不兼容。
	initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	locker := store.NewLocker(st.DB, "")
	var sec string
	for {
		ran, err := locker.WithLock(initCtx, "auth.initialize-jwt", 10*time.Second, func(ctx context.Context) error {
			if err := ss.Reload(ctx); err != nil {
				return err
			}
			value, ok, err := ss.Secret(SettingJWTSecret)
			if err != nil {
				return fmt.Errorf("读取 JWT 密钥失败: %w", err)
			}
			if !ok || value == "" {
				buf := make([]byte, 48)
				if _, err := rand.Read(buf); err != nil {
					return err
				}
				value = base64.StdEncoding.EncodeToString(buf)
				if err := ss.SetSecret(ctx, SettingJWTSecret, value); err != nil {
					return fmt.Errorf("保存 JWT 密钥失败: %w", err)
				}
			}
			sec = value
			return nil
		})
		if err != nil {
			return nil, err
		}
		if ran {
			break
		}
		select {
		case <-initCtx.Done():
			return nil, fmt.Errorf("等待 JWT 初始化锁: %w", initCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	s.secret = []byte(sec)
	return s, nil
}

// Options 返回选项。
func (s *Service) Options() Options { return s.opts }

// Store 返回仓储。
func (s *Service) Store() *store.Store { return s.st }

// ---------- 扩展点 ----------

// LoginAttempt 一次登录尝试。Hook 可读写 Extra 传递信息。
type LoginAttempt struct {
	Username  string
	Password  string
	OTP       string // 二次校验码（TOTP 或恢复码），由 mfa 钩子校验
	IP        string
	UserAgent string
	Protocol  string // http|sftp|webdav|...
	Method    string // password|publickey|external|apikey
	Extra     map[string]any
}

// LoginHook 登录钩子。
type LoginHook interface {
	// BeforeLogin 在校验凭据前调用（security：IP 封禁检查）；返回错误即拒绝。
	BeforeLogin(ctx context.Context, a *LoginAttempt) error
	// AfterCredentials 凭据校验通过后调用（mfa：需要二次校验时返回 CodeMFARequired 错误）。
	AfterCredentials(ctx context.Context, a *LoginAttempt, u *store.User) error
	// OnFailure 登录失败（不含 mfa_required）时调用（security：失败计数）。
	OnFailure(ctx context.Context, a *LoginAttempt, err error)
	// OnSuccess 登录成功时调用。
	OnSuccess(ctx context.Context, a *LoginAttempt, u *store.User)
}

// LoginHookFuncs 以函数字段实现 LoginHook，未设置的字段为空操作。
type LoginHookFuncs struct {
	Before  func(ctx context.Context, a *LoginAttempt) error
	After   func(ctx context.Context, a *LoginAttempt, u *store.User) error
	Failure func(ctx context.Context, a *LoginAttempt, err error)
	Success func(ctx context.Context, a *LoginAttempt, u *store.User)
}

// BeforeLogin 实现 LoginHook。
func (f LoginHookFuncs) BeforeLogin(ctx context.Context, a *LoginAttempt) error {
	if f.Before != nil {
		return f.Before(ctx, a)
	}
	return nil
}

// AfterCredentials 实现 LoginHook。
func (f LoginHookFuncs) AfterCredentials(ctx context.Context, a *LoginAttempt, u *store.User) error {
	if f.After != nil {
		return f.After(ctx, a, u)
	}
	return nil
}

// OnFailure 实现 LoginHook。
func (f LoginHookFuncs) OnFailure(ctx context.Context, a *LoginAttempt, err error) {
	if f.Failure != nil {
		f.Failure(ctx, a, err)
	}
}

// OnSuccess 实现 LoginHook。
func (f LoginHookFuncs) OnSuccess(ctx context.Context, a *LoginAttempt, u *store.User) {
	if f.Success != nil {
		f.Success(ctx, a, u)
	}
}

// AddLoginHook 注册登录钩子（按注册顺序执行）。
func (s *Service) AddLoginHook(h LoginHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = append(s.hooks, h)
}

func (s *Service) loginHooks() []LoginHook {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]LoginHook(nil), s.hooks...)
}

// Authenticator 附加 HTTP 认证方式。返回 (nil, nil) 表示请求不适用此方式（继续尝试下一个）。
// 返回的 Identity 至少需设置 User 与 Method；Groups 为空时由服务补全。
type Authenticator interface {
	Authenticate(r *http.Request) (*Identity, error)
}

// AuthenticatorFunc 函数适配器。
type AuthenticatorFunc func(r *http.Request) (*Identity, error)

// Authenticate 实现 Authenticator。
func (f AuthenticatorFunc) Authenticate(r *http.Request) (*Identity, error) { return f(r) }

// AddAuthenticator 注册附加认证方式（apikey 模块）。
func (s *Service) AddAuthenticator(a Authenticator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authenticators = append(s.authenticators, a)
}

// Provider 外部登录方式（展示在登录页）。
type Provider struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // oidc|...
	LoginURL string `json:"login_url"`
	Icon     string `json:"icon,omitempty"`
}

// RegisterProvider 注册/更新外部登录方式（按 ID 去重）。
func (s *Service) RegisterProvider(p Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.providers {
		if s.providers[i].ID == p.ID {
			s.providers[i] = p
			return
		}
	}
	s.providers = append(s.providers, p)
}

// UnregisterProvider 移除外部登录方式。
func (s *Service) UnregisterProvider(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.providers {
		if s.providers[i].ID == id {
			s.providers = append(s.providers[:i], s.providers[i+1:]...)
			return
		}
	}
}

// Providers 返回外部登录方式。
func (s *Service) Providers() []Provider {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Provider{}, s.providers...)
}

// ---------- 身份 ----------

// Identity 已认证身份（存于请求 context）。
type Identity struct {
	User      *store.User
	Groups    []store.Membership
	Method    string // cookie|bearer|apikey|...
	SessionID string
	ExpiresAt time.Time
	// Scopes 受限凭据（如 API Key）的权限范围，nil 表示不受限；由签发模块解释。
	Scopes []string
}

// Principal 构造 vfs 主体。
func (id *Identity) Principal() *vfs.Principal { return vfs.NewPrincipal(id.User, id.Groups) }

type ctxKey struct{}

// WithIdentity 把身份放入 context。
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext 取出身份；未认证返回 nil。
func FromContext(ctx context.Context) *Identity {
	id, _ := ctx.Value(ctxKey{}).(*Identity)
	return id
}

// LoadIdentity 根据用户构造身份（补全组成员关系）。
func (s *Service) LoadIdentity(ctx context.Context, u *store.User, method string) (*Identity, error) {
	gs, err := s.st.UserMemberships(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return &Identity{User: u, Groups: gs, Method: method}, nil
}

// ---------- 登录 ----------

// LoginResult 登录结果。
type LoginResult struct {
	Token     string      `json:"token"`
	ExpiresAt time.Time   `json:"expires_at"`
	User      *store.User `json:"user"`
	SessionID string      `json:"-"`
}

// ErrInvalidCredentials 用户名或密码错误。
func ErrInvalidCredentials() *errs.Error {
	return errs.New(http.StatusUnauthorized, errs.CodeInvalidCredentials, "用户名或密码错误")
}

// ErrMFARequired 需要二次校验（mfa 钩子返回）。
func ErrMFARequired() *errs.Error {
	return errs.New(http.StatusUnauthorized, errs.CodeMFARequired, "需要输入两步验证码")
}

// Login 用户名密码登录并签发会话。
func (s *Service) Login(ctx context.Context, a LoginAttempt) (*LoginResult, error) {
	u, err := s.Authenticate(ctx, &a)
	if err != nil {
		return nil, err
	}
	return s.IssueSession(ctx, u, a)
}

// Authenticate 校验用户名密码并执行全部登录钩子，但不签发会话（SFTP / WebDAV 使用）。
func (s *Service) Authenticate(ctx context.Context, a *LoginAttempt) (*store.User, error) {
	if a.Method == "" {
		a.Method = "password"
	}
	if a.Extra == nil {
		a.Extra = map[string]any{}
	}
	hooks := s.loginHooks()
	fail := func(err error) (*store.User, error) {
		if !errs.IsCode(err, errs.CodeMFARequired) {
			for _, h := range hooks {
				h.OnFailure(ctx, a, err)
			}
			s.publishLogin(bus.LoginFailed, a, nil, err)
		}
		return nil, err
	}
	for _, h := range hooks {
		if err := h.BeforeLogin(ctx, a); err != nil {
			return fail(err)
		}
	}
	u, err := s.st.GetUserByUsername(ctx, a.Username)
	if err != nil {
		if errs.IsCode(err, errs.CodeNotFound) {
			_, _ = VerifyPassword(dummyHash, a.Password)
			return fail(ErrInvalidCredentials())
		}
		return nil, err
	}
	if u.PasswordHash == "" {
		_, _ = VerifyPassword(dummyHash, a.Password)
		return fail(ErrInvalidCredentials())
	}
	ok, err := VerifyPassword(u.PasswordHash, a.Password)
	if err != nil || !ok {
		return fail(ErrInvalidCredentials())
	}
	if !u.Active() {
		return fail(errs.New(http.StatusForbidden, "account_disabled", "账号已被禁用"))
	}
	for _, h := range hooks {
		if err := h.AfterCredentials(ctx, a, u); err != nil {
			return fail(err)
		}
	}
	for _, h := range hooks {
		h.OnSuccess(ctx, a, u)
	}
	return u, nil
}

// VerifyUser 为非密码方式（如 SFTP 公钥）已确认身份的用户执行登录钩子与状态检查。
func (s *Service) VerifyUser(ctx context.Context, a *LoginAttempt, u *store.User) error {
	if a.Extra == nil {
		a.Extra = map[string]any{}
	}
	hooks := s.loginHooks()
	fail := func(err error) error {
		if !errs.IsCode(err, errs.CodeMFARequired) {
			for _, h := range hooks {
				h.OnFailure(ctx, a, err)
			}
			s.publishLogin(bus.LoginFailed, a, u, err)
		}
		return err
	}
	for _, h := range hooks {
		if err := h.BeforeLogin(ctx, a); err != nil {
			return fail(err)
		}
	}
	if !u.Active() {
		return fail(errs.New(http.StatusForbidden, "account_disabled", "账号已被禁用"))
	}
	for _, h := range hooks {
		if err := h.AfterCredentials(ctx, a, u); err != nil {
			return fail(err)
		}
	}
	for _, h := range hooks {
		h.OnSuccess(ctx, a, u)
	}
	if a.Protocol != "" && a.Protocol != vfs.ProtoHTTP {
		s.publishLogin(bus.Login, a, u, nil)
	}
	return nil
}

// Claims JWT 声明。
type Claims struct {
	jwt.RegisteredClaims
	Username     string `json:"usr"`
	Role         string `json:"role"`
	TokenVersion int    `json:"tv"`
}

// IssueSession 为用户签发会话 JWT，更新最近登录时间并发布 login 事件。
func (s *Service) IssueSession(ctx context.Context, u *store.User, a LoginAttempt) (*LoginResult, error) {
	now := time.Now().UTC()
	sid := uuid.NewString()
	exp := now.Add(s.opts.SessionTTL)
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: strconv.FormatUint(uint64(u.ID), 10), ID: sid, Issuer: "filebrowser",
			IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(exp),
		},
		Username: u.Username, Role: u.Role, TokenVersion: u.TokenVersion,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return nil, err
	}
	_ = s.st.UpdateUserFields(ctx, u.ID, map[string]any{"last_login_at": now})
	u.LastLoginAt = &now
	s.publishLogin(bus.Login, &a, u, nil)
	return &LoginResult{Token: tok, ExpiresAt: exp, User: u, SessionID: sid}, nil
}

// ParseToken 校验 JWT 并返回声明（不检查用户状态）。
func (s *Service) ParseToken(tok string) (*Claims, error) {
	var c Claims
	_, err := jwt.ParseWithClaims(tok, &c, func(t *jwt.Token) (any, error) {
		return s.secret, nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("filebrowser"), jwt.WithExpirationRequired())
	if err != nil {
		return nil, errs.Unauthorized("登录已失效，请重新登录").Wrap(err)
	}
	return &c, nil
}

// IdentityFromToken 校验 JWT、用户状态与令牌版本，返回身份。
func (s *Service) IdentityFromToken(ctx context.Context, tok, method string) (*Identity, error) {
	c, err := s.ParseToken(tok)
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseUint(c.Subject, 10, 64)
	if err != nil {
		return nil, errs.Unauthorized("登录已失效，请重新登录")
	}
	u, err := s.st.GetUser(ctx, uint(id))
	if err != nil {
		if errs.IsCode(err, errs.CodeNotFound) {
			return nil, errs.Unauthorized("登录已失效，请重新登录")
		}
		return nil, err
	}
	if !u.Active() || u.TokenVersion != c.TokenVersion {
		return nil, errs.Unauthorized("登录已失效，请重新登录")
	}
	ident, err := s.LoadIdentity(ctx, u, method)
	if err != nil {
		return nil, err
	}
	ident.SessionID = c.ID
	if c.ExpiresAt != nil {
		ident.ExpiresAt = c.ExpiresAt.Time
	}
	return ident, nil
}

// SetPassword 设置用户密码（校验强度），并使已有会话失效。
func (s *Service) SetPassword(ctx context.Context, u *store.User, pw string) error {
	if err := ValidatePasswordStrength(pw, s.settings.Int(SettingPasswordMinLen, MinPasswordLen)); err != nil {
		return err
	}
	h, err := HashPassword(pw)
	if err != nil {
		return err
	}
	u.PasswordHash = h
	u.TokenVersion++
	return s.st.UpdateUserFields(ctx, u.ID, map[string]any{"password_hash": h, "token_version": u.TokenVersion})
}

// ChangePassword 用户自助修改密码（需校验旧密码）。
func (s *Service) ChangePassword(ctx context.Context, u *store.User, oldPw, newPw string) error {
	if u.PasswordHash == "" {
		return errs.BadRequest("外部身份账号不能修改本地密码")
	}
	ok, err := VerifyPassword(u.PasswordHash, oldPw)
	if err != nil || !ok {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidCredentials, "原密码错误")
	}
	return s.SetPassword(ctx, u, newPw)
}

// RevokeSessions 使用户全部会话失效（禁用账号、强制下线时调用）。
func (s *Service) RevokeSessions(ctx context.Context, u *store.User) error {
	u.TokenVersion++
	return s.st.UpdateUserFields(ctx, u.ID, map[string]any{"token_version": u.TokenVersion})
}

// Logout 发布 logout 事件（JWT 无状态，客户端清除 Cookie 即可）。
func (s *Service) Logout(ctx context.Context, id *Identity, ip string) {
	if id == nil || id.User == nil {
		return
	}
	s.bus.Publish(ctx, bus.Event{Type: bus.Logout, Username: id.User.Username, UserID: id.User.ID, Protocol: vfs.ProtoHTTP, IP: ip})
}

func (s *Service) publishLogin(typ string, a *LoginAttempt, u *store.User, err error) {
	ev := bus.Event{Type: typ, Username: a.Username, Protocol: a.Protocol, IP: a.IP,
		Extra: map[string]any{"method": a.Method, "user_agent": a.UserAgent}}
	if ev.Protocol == "" {
		ev.Protocol = vfs.ProtoHTTP
	}
	if u != nil {
		ev.UserID, ev.Username = u.ID, u.Username
	}
	if err != nil {
		ev.Status, ev.Error = bus.StatusFailed, errs.As(err).Message
	}
	s.bus.Publish(context.Background(), ev)
}

// ---------- 外部身份 ----------

// ExternalIdentity 外部身份（OIDC 等）。指针字段为 nil 表示不修改。
type ExternalIdentity struct {
	Source      string // oidc|ldap
	Provider    string // 提供方 ID
	Subject     string // 提供方内唯一标识
	Username    string
	Email       string
	DisplayName string
	UID         *int
	GID         *int
	Role        string // admin|user，空表示不修改（新建时为 user）
	// Groups 组名列表；nil 表示不同步组，非 nil 时用户的组成员关系被替换为这些组。
	Groups       []string
	CreateGroups bool // 组不存在时自动创建
	// GroupDisplayNames 组名 → 显示名称（来自身份源）；非空值会写入对应组，缺省时保留现有显示名称。
	GroupDisplayNames map[string]string
	QuotaBytes        *int64
	// AllowCreate 允许首次登录自动开户（JIT）。
	AllowCreate bool
	// LinkByUsername 未按外部 ID 找到用户时，允许按用户名关联已存在账号。
	LinkByUsername bool
}

// LoginExternal 外部身份登录：查找/开户、同步属性与组、执行登录钩子并签发会话。
func (s *Service) LoginExternal(ctx context.Context, ext ExternalIdentity, a LoginAttempt) (*LoginResult, error) {
	u, err := s.UpsertExternalUser(ctx, ext)
	if err != nil {
		return nil, err
	}
	a.Username = u.Username
	if a.Method == "" {
		a.Method = "external"
	}
	if err := s.VerifyUser(ctx, &a, u); err != nil {
		return nil, err
	}
	return s.IssueSession(ctx, u, a)
}

// UpsertExternalUser 查找或创建外部身份对应的用户并同步属性/组（不签发会话）。
func (s *Service) UpsertExternalUser(ctx context.Context, ext ExternalIdentity) (*store.User, error) {
	if ext.Source == "" {
		ext.Source = store.SourceOIDC
	}
	if ext.Subject == "" {
		return nil, errs.BadRequest("外部身份缺少 subject")
	}
	extID := ext.Provider + "|" + ext.Subject
	u, err := s.st.GetUserByExternalID(ctx, ext.Source, extID)
	if err != nil && !errs.IsCode(err, errs.CodeNotFound) {
		return nil, err
	}
	created := false
	if u == nil {
		if err := ValidateUsername(ext.Username); err != nil {
			return nil, err
		}
		existing, err := s.st.GetUserByUsername(ctx, ext.Username)
		if err != nil && !errs.IsCode(err, errs.CodeNotFound) {
			return nil, err
		}
		switch {
		case existing != nil && ext.LinkByUsername:
			u = existing
			u.ExternalID = extID
			if u.Source == store.SourceLocal && u.PasswordHash == "" {
				u.Source = ext.Source
			}
		case existing != nil:
			return nil, errs.Conflict("用户名 %s 已被其他账号占用", ext.Username)
		case !ext.AllowCreate:
			return nil, errs.Forbidden("账号不存在且未开启自动开户")
		default:
			u = &store.User{Username: ext.Username, Role: store.RoleUser, Status: store.StatusActive,
				Source: ext.Source, ExternalID: extID, Permissions: "*"}
			created = true
		}
	}
	if ext.Email != "" {
		u.Email = ext.Email
	}
	if ext.DisplayName != "" {
		u.DisplayName = ext.DisplayName
	}
	if ext.UID != nil {
		u.UID = *ext.UID
	}
	if ext.GID != nil {
		u.GID = *ext.GID
	}
	if ext.Role == store.RoleAdmin || ext.Role == store.RoleUser {
		u.Role = ext.Role
	}
	if ext.QuotaBytes != nil {
		u.QuotaBytes = *ext.QuotaBytes
	}
	if created {
		if err := s.st.CreateUser(ctx, u); err != nil {
			return nil, err
		}
		s.bus.Publish(ctx, bus.Event{Type: bus.UserCreate, Username: u.Username, UserID: u.ID, Protocol: vfs.ProtoHTTP,
			Extra: map[string]any{"source": ext.Source, "provider": ext.Provider, "jit": true}})
	} else if err := s.st.SaveUser(ctx, u); err != nil {
		return nil, err
	}
	if ext.Groups != nil {
		if err := s.SyncGroups(ctx, u, ext.Groups, ext.GroupDisplayNames, ext.CreateGroups, ext.Source); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// SyncGroups 把用户的组成员关系替换为 names（保留已有成员关系的只读/组管理员标记）；
// displayNames 中给出的显示名称会同步到对应组。
func (s *Service) SyncGroups(ctx context.Context, u *store.User, names []string, displayNames map[string]string, create bool, source string) error {
	cur, err := s.st.UserMemberships(ctx, u.ID)
	if err != nil {
		return err
	}
	old := map[uint]store.Membership{}
	for _, m := range cur {
		old[m.GroupID] = m
	}
	var ms []store.UserGroup
	seen := map[uint]bool{}
	for _, n := range names {
		g, err := s.st.GetGroupByName(ctx, n)
		if errs.IsCode(err, errs.CodeNotFound) {
			if !create || ValidateGroupName(n) != nil {
				continue
			}
			g = &store.Group{Name: n, Source: source}
			if err := s.st.CreateGroup(ctx, g); err != nil {
				if errs.IsCode(err, errs.CodeAlreadyExists) {
					if g, err = s.st.GetGroupByName(ctx, n); err != nil {
						return err
					}
				} else {
					return err
				}
			} else {
				s.bus.Publish(ctx, bus.Event{Type: bus.GroupCreate, Username: u.Username, UserID: u.ID, Extra: map[string]any{"group": n, "source": source}})
			}
		} else if err != nil {
			return err
		}
		if seen[g.ID] {
			continue
		}
		seen[g.ID] = true
		if dn := displayNames[n]; dn != "" && dn != g.DisplayName {
			g.DisplayName = dn
			if err := s.st.SaveGroup(ctx, g); err != nil {
				return err
			}
		}
		m := store.UserGroup{GroupID: g.ID}
		if o, ok := old[g.ID]; ok {
			m.ReadOnly, m.IsAdmin = o.ReadOnly, o.IsAdmin
		}
		ms = append(ms, m)
	}
	return s.st.SetUserGroups(ctx, u.ID, ms)
}

// CreateLocalUser 创建本地用户（admin create 子命令与管理端 API 共用）。
func (s *Service) CreateLocalUser(ctx context.Context, u *store.User, password string) error {
	if err := ValidateUsername(u.Username); err != nil {
		return err
	}
	if password != "" {
		if err := ValidatePasswordStrength(password, s.settings.Int(SettingPasswordMinLen, MinPasswordLen)); err != nil {
			return err
		}
		h, err := HashPassword(password)
		if err != nil {
			return err
		}
		u.PasswordHash = h
	}
	if u.Source == "" {
		u.Source = store.SourceLocal
	}
	if err := s.st.CreateUser(ctx, u); err != nil {
		if errs.IsCode(err, errs.CodeAlreadyExists) {
			return errs.AlreadyExists("用户名 %s 已存在", u.Username)
		}
		return err
	}
	s.bus.Publish(ctx, bus.Event{Type: bus.UserCreate, Username: u.Username, UserID: u.ID, Extra: map[string]any{"source": u.Source}})
	return nil
}

// IsInvalidCredentials 判断是否为凭据错误。
func IsInvalidCredentials(err error) bool {
	var e *errs.Error
	return errors.As(err, &e) && e.Code == errs.CodeInvalidCredentials
}
