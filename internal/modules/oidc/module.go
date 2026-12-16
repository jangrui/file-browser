// Package oidc 实现多提供方 OpenID Connect 登录、JIT 开户与声明映射。
package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

var providerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var claimPathPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:/-]*$`)

// Module 实现 OIDC 登录、声明映射和自动开户。
type Module struct {
	app    *core.App
	client *http.Client
}

// New 创建 OIDC 模块。
func New() core.Module {
	return &Module{client: &http.Client{Timeout: 15 * time.Second}}
}

func (m *Module) Name() string { return "oidc" }

func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.Auth == nil || app.Settings == nil ||
		app.Public == nil || app.API == nil || app.Admin == nil || app.Locker == nil {
		return errors.New("oidc 模块依赖不完整")
	}
	m.app = app
	if m.client == nil {
		m.client = &http.Client{Timeout: 15 * time.Second}
	}
	if err := app.Migrate(&providerRecord{}, &authFlow{}, &oidcSession{}, &logoutState{}); err != nil {
		return err
	}

	app.Public.Get("/auth/oidc/logout/callback", m.handleLogoutCallback)
	app.Public.Get("/auth/oidc/{provider}/login", m.handleLogin)
	app.Public.Get("/auth/oidc/{provider}/callback", m.handleCallback)
	app.API.Post("/auth/oidc/{provider}/logout", m.handleLogout)

	app.Admin.Get("/oidc/providers", m.handleListProviders)
	app.Admin.Post("/oidc/providers", m.handleCreateProvider)
	app.Admin.Get("/oidc/providers/{id}", m.handleGetProvider)
	app.Admin.Put("/oidc/providers/{id}", m.handleUpdateProvider)
	app.Admin.Delete("/oidc/providers/{id}", m.handleDeleteProvider)

	var rows []providerRecord
	if err := m.db(context.Background()).Where("enabled = ?", true).Order("name").Find(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		m.registerProvider(&rows[i])
	}
	if err := m.refreshFeature(context.Background()); err != nil {
		return err
	}
	app.OnStart(func(context.Context) error {
		app.Go("oidc-cleanup", m.cleanupLoop)
		app.Go("oidc-provider-sync", func(ctx context.Context) {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := m.syncProviders(ctx); err != nil {
						app.Log.Warn("OIDC 提供方同步失败")
					}
				}
			}
		})
		return nil
	})
	return nil
}

type providerRecord struct {
	ID                   uint   `gorm:"primaryKey"`
	Name                 string `gorm:"size:64;uniqueIndex;not null"`
	DisplayName          string `gorm:"size:255"`
	Icon                 string `gorm:"size:1024"`
	Issuer               string `gorm:"size:512;not null"`
	ClientID             string `gorm:"size:255;not null"`
	ClientSecretEnc      string `gorm:"type:text"`
	ScopesJSON           string `gorm:"type:text;not null"`
	RedirectURL          string `gorm:"size:1024"`
	EndSessionEndpoint   string `gorm:"size:1024"`
	Prompt               string `gorm:"size:128"`
	MaxAge               int    `gorm:"not null;default:0"`
	AllowInsecureHTTP    bool   `gorm:"not null;default:false"`
	Enabled              bool   `gorm:"not null;default:false"`
	AutoCreate           bool   `gorm:"not null;default:true"`
	CreateGroups         bool   `gorm:"not null;default:true"`
	RequireEmailVerified bool   `gorm:"not null;default:true"`
	AllowAdminRole       bool   `gorm:"not null;default:false"`
	AdminRoleValuesJSON  string `gorm:"type:text"`
	AllowedGroupsJSON    string `gorm:"type:text"`
	GroupMappingsJSON    string `gorm:"type:text"`
	GroupPrefix          string `gorm:"size:128"`
	UsernameClaim        string `gorm:"size:255"`
	EmailClaim           string `gorm:"size:255"`
	EmailVerifiedClaim   string `gorm:"size:255"`
	DisplayNameClaim     string `gorm:"size:255"`
	UIDClaim             string `gorm:"size:255"`
	GIDClaim             string `gorm:"size:255"`
	GroupsClaim          string `gorm:"size:255"`
	RoleClaim            string `gorm:"size:255"`
	QuotaClaim           string `gorm:"size:255"`
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

func (providerRecord) TableName() string { return "oidc_providers" }

type authFlow struct {
	State        string    `gorm:"primaryKey;size:128"`
	ProviderName string    `gorm:"size:64;not null;index"`
	Nonce        string    `gorm:"size:128;not null"`
	VerifierEnc  string    `gorm:"type:text;not null"`
	RedirectURI  string    `gorm:"size:1024;not null"`
	Next         string    `gorm:"size:1024"`
	ExpiresAt    time.Time `gorm:"not null;index"`
	CreatedAt    time.Time
}

func (authFlow) TableName() string { return "oidc_auth_flows" }

type oidcSession struct {
	SessionID    string    `gorm:"primaryKey;size:128"`
	ProviderName string    `gorm:"size:64;not null;index"`
	UserID       uint      `gorm:"not null;index"`
	IDTokenEnc   string    `gorm:"type:text;not null"`
	ExpiresAt    time.Time `gorm:"not null;index"`
	CreatedAt    time.Time
}

func (oidcSession) TableName() string { return "oidc_sessions" }

type logoutState struct {
	State        string    `gorm:"primaryKey;size:128"`
	ProviderName string    `gorm:"size:64;not null;index"`
	SessionID    string    `gorm:"size:128;not null;index"`
	UserID       uint      `gorm:"not null"`
	ExpiresAt    time.Time `gorm:"not null;index"`
	CreatedAt    time.Time
}

func (logoutState) TableName() string { return "oidc_logout_states" }

type providerInput struct {
	Name                 *string            `json:"name"`
	DisplayName          *string            `json:"display_name"`
	Icon                 *string            `json:"icon"`
	Issuer               *string            `json:"issuer"`
	ClientID             *string            `json:"client_id"`
	ClientSecret         *string            `json:"client_secret"`
	ClearClientSecret    *bool              `json:"clear_client_secret"`
	Scopes               *[]string          `json:"scopes"`
	RedirectURL          *string            `json:"redirect_url"`
	EndSessionEndpoint   *string            `json:"end_session_endpoint"`
	Prompt               *string            `json:"prompt"`
	MaxAge               *int               `json:"max_age"`
	AllowInsecureHTTP    *bool              `json:"allow_insecure_http"`
	Enabled              *bool              `json:"enabled"`
	AutoCreate           *bool              `json:"auto_create"`
	CreateGroups         *bool              `json:"create_groups"`
	RequireEmailVerified *bool              `json:"require_email_verified"`
	AllowAdminRole       *bool              `json:"allow_admin_role"`
	AdminRoleValues      *[]string          `json:"admin_role_values"`
	AllowedGroups        *[]string          `json:"allowed_groups"`
	GroupMappings        *map[string]string `json:"group_mappings"`
	UsernameClaim        *string            `json:"username_claim"`
	EmailClaim           *string            `json:"email_claim"`
	EmailVerifiedClaim   *string            `json:"email_verified_claim"`
	DisplayNameClaim     *string            `json:"display_name_claim"`
	UIDClaim             *string            `json:"uid_claim"`
	GIDClaim             *string            `json:"gid_claim"`
	GroupsClaim          *string            `json:"groups_claim"`
	RoleClaim            *string            `json:"role_claim"`
	QuotaClaim           *string            `json:"quota_claim"`
}

type providerView struct {
	ID                   uint              `json:"id"`
	Name                 string            `json:"name"`
	DisplayName          string            `json:"display_name"`
	Icon                 string            `json:"icon,omitempty"`
	Issuer               string            `json:"issuer"`
	ClientID             string            `json:"client_id"`
	ClientSecretSet      bool              `json:"client_secret_set"`
	Scopes               []string          `json:"scopes"`
	RedirectURL          string            `json:"redirect_url"`
	EndSessionEndpoint   string            `json:"end_session_endpoint"`
	Prompt               string            `json:"prompt"`
	MaxAge               int               `json:"max_age"`
	AllowInsecureHTTP    bool              `json:"allow_insecure_http"`
	Enabled              bool              `json:"enabled"`
	AutoCreate           bool              `json:"auto_create"`
	CreateGroups         bool              `json:"create_groups"`
	RequireEmailVerified bool              `json:"require_email_verified"`
	AllowAdminRole       bool              `json:"allow_admin_role"`
	AdminRoleValues      []string          `json:"admin_role_values"`
	AllowedGroups        []string          `json:"allowed_groups"`
	GroupMappings        map[string]string `json:"group_mappings"`
	GroupPrefix          string            `json:"group_prefix"`
	UsernameClaim        string            `json:"username_claim"`
	EmailClaim           string            `json:"email_claim"`
	EmailVerifiedClaim   string            `json:"email_verified_claim"`
	DisplayNameClaim     string            `json:"display_name_claim"`
	UIDClaim             string            `json:"uid_claim"`
	GIDClaim             string            `json:"gid_claim"`
	GroupsClaim          string            `json:"groups_claim"`
	RoleClaim            string            `json:"role_claim"`
	QuotaClaim           string            `json:"quota_claim"`
	LoginURL             string            `json:"login_url"`
	CreatedAt            time.Time         `json:"created_at"`
	UpdatedAt            time.Time         `json:"updated_at"`
}

func defaultProviderRecord() providerRecord {
	return providerRecord{
		ScopesJSON:           encodeStrings([]string{"openid", "profile", "email"}),
		AutoCreate:           true,
		CreateGroups:         true,
		RequireEmailVerified: true,
		AdminRoleValuesJSON:  encodeStrings(nil),
		AllowedGroupsJSON:    encodeStrings(nil),
		GroupMappingsJSON:    encodeMap(nil),
		UsernameClaim:        "preferred_username",
		EmailClaim:           "email",
		EmailVerifiedClaim:   "email_verified",
		DisplayNameClaim:     "name",
		UIDClaim:             "uid",
		GIDClaim:             "gid",
		GroupsClaim:          "groups",
		RoleClaim:            "roles",
		QuotaClaim:           "quota_bytes",
	}
}

func (m *Module) db(ctx context.Context) *gorm.DB { return m.app.DB.WithContext(ctx) }

func fail(w http.ResponseWriter, r *http.Request, err error) { httpx.Error(w, r, err) }

func (m *Module) adminIdentity(r *http.Request) (*auth.Identity, error) {
	id := auth.FromContext(r.Context())
	if id == nil || id.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	if id.Method == auth.MethodAPIKey {
		return nil, errs.Forbidden("API Key 不能管理 OIDC 提供方")
	}
	if err := auth.CheckCSRF(r, id); err != nil {
		return nil, err
	}
	if !id.User.IsAdmin() {
		return nil, errs.Forbidden("需要管理员权限")
	}
	return id, nil
}

func (m *Module) sessionIdentity(r *http.Request) (*auth.Identity, error) {
	id := auth.FromContext(r.Context())
	if id == nil || id.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	if id.Method == auth.MethodAPIKey {
		return nil, errs.Forbidden("API Key 不能发起 OIDC 退出")
	}
	if err := auth.CheckCSRF(r, id); err != nil {
		return nil, err
	}
	return id, nil
}

func decodeProviderID(r *http.Request) (uint, error) {
	n, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil || n == 0 {
		return 0, errs.BadRequest("提供方 ID 无效")
	}
	return uint(n), nil
}

func (m *Module) providerByID(ctx context.Context, id uint) (*providerRecord, error) {
	var p providerRecord
	err := m.db(ctx).First(&p, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.NotFound("OIDC 提供方不存在")
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (m *Module) providerByName(ctx context.Context, name string) (*providerRecord, error) {
	var p providerRecord
	err := m.db(ctx).Where("name = ?", name).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.NotFound("OIDC 提供方不存在")
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (m *Module) handleListProviders(w http.ResponseWriter, r *http.Request) {
	if _, err := m.adminIdentity(r); err != nil {
		fail(w, r, err)
		return
	}
	page := httpx.ParsePage(r)
	var total int64
	if err := m.db(r.Context()).Model(&providerRecord{}).Count(&total).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	var rows []providerRecord
	if err := m.db(r.Context()).Order("name").Limit(page.Limit()).Offset(page.Offset()).Find(&rows).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	views := make([]providerView, 0, len(rows))
	for i := range rows {
		view, err := makeProviderView(&rows[i])
		if err != nil {
			fail(w, r, errs.Internal(err))
			return
		}
		views = append(views, view)
	}
	httpx.OK(w, httpx.NewList(views, total))
}

func (m *Module) handleGetProvider(w http.ResponseWriter, r *http.Request) {
	if _, err := m.adminIdentity(r); err != nil {
		fail(w, r, err)
		return
	}
	id, err := decodeProviderID(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	p, err := m.providerByID(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	view, err := makeProviderView(p)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, view)
}

func (m *Module) handleCreateProvider(w http.ResponseWriter, r *http.Request) {
	id, err := m.adminIdentity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var input providerInput
	if err := httpx.DecodeJSON(r, &input); err != nil {
		fail(w, r, err)
		return
	}
	p := defaultProviderRecord()
	if err := m.applyProviderInput(r.Context(), &p, input, true); err != nil {
		fail(w, r, err)
		return
	}
	if err := validateProvider(&p); err != nil {
		fail(w, r, err)
		return
	}
	flags := map[string]any{
		"enabled": p.Enabled, "auto_create": p.AutoCreate, "create_groups": p.CreateGroups,
		"require_email_verified": p.RequireEmailVerified, "allow_admin_role": p.AllowAdminRole,
		"allow_insecure_http": p.AllowInsecureHTTP,
	}
	if err := m.db(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&p).Error; err != nil {
			return err
		}
		if err := tx.Model(&p).Updates(flags).Error; err != nil {
			return err
		}
		return tx.First(&p, p.ID).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			fail(w, r, errs.AlreadyExists("OIDC 提供方名称已存在"))
			return
		}
		fail(w, r, errs.Internal(err))
		return
	}
	m.registerProvider(&p)
	if err := m.refreshFeature(r.Context()); err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	m.publishProviderChange(r, id, "create", &p)
	view, err := makeProviderView(&p)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.Created(w, view)
}

func (m *Module) handleUpdateProvider(w http.ResponseWriter, r *http.Request) {
	id, err := m.adminIdentity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	providerID, err := decodeProviderID(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	p, err := m.providerByID(r.Context(), providerID)
	if err != nil {
		fail(w, r, err)
		return
	}
	var input providerInput
	if err := httpx.DecodeJSON(r, &input); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.applyProviderInput(r.Context(), p, input, false); err != nil {
		fail(w, r, err)
		return
	}
	if err := validateProvider(p); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.db(r.Context()).Save(p).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	m.registerProvider(p)
	if !p.Enabled {
		if err := m.purgeProviderState(r.Context(), p.Name); err != nil {
			fail(w, r, errs.Internal(err))
			return
		}
		m.app.Auth.UnregisterProvider(p.Name)
	}
	if err := m.refreshFeature(r.Context()); err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	m.publishProviderChange(r, id, "update", p)
	view, err := makeProviderView(p)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, view)
}

func (m *Module) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	id, err := m.adminIdentity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	providerID, err := decodeProviderID(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	p, err := m.providerByID(r.Context(), providerID)
	if err != nil {
		fail(w, r, err)
		return
	}
	err = m.db(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("provider_name = ?", p.Name).Delete(&authFlow{}).Error; err != nil {
			return err
		}
		if err := tx.Where("provider_name = ?", p.Name).Delete(&oidcSession{}).Error; err != nil {
			return err
		}
		if err := tx.Where("provider_name = ?", p.Name).Delete(&logoutState{}).Error; err != nil {
			return err
		}
		return tx.Delete(&providerRecord{}, p.ID).Error
	})
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	m.app.Auth.UnregisterProvider(p.Name)
	if err := m.refreshFeature(r.Context()); err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	m.publishProviderChange(r, id, "delete", p)
	httpx.NoContent(w)
}

func (m *Module) applyProviderInput(ctx context.Context, p *providerRecord, in providerInput, create bool) error {
	if !create {
		if in.Name != nil && *in.Name != p.Name {
			return errs.BadRequest("提供方名称不可修改，以免破坏外部身份绑定")
		}
		if in.Issuer != nil && strings.TrimSpace(*in.Issuer) != p.Issuer {
			return errs.BadRequest("issuer 不可修改，以免同名 subject 冒认已有账号")
		}
	}
	if in.Name != nil {
		p.Name = strings.TrimSpace(*in.Name)
	}
	if in.DisplayName != nil {
		p.DisplayName = strings.TrimSpace(*in.DisplayName)
	}
	if in.Icon != nil {
		p.Icon = strings.TrimSpace(*in.Icon)
	}
	if in.Issuer != nil {
		p.Issuer = strings.TrimSpace(*in.Issuer)
	}
	if in.ClientID != nil {
		p.ClientID = strings.TrimSpace(*in.ClientID)
	}
	if in.Scopes != nil {
		p.ScopesJSON = encodeStrings(*in.Scopes)
	}
	if in.RedirectURL != nil {
		p.RedirectURL = strings.TrimSpace(*in.RedirectURL)
	}
	if in.EndSessionEndpoint != nil {
		p.EndSessionEndpoint = strings.TrimSpace(*in.EndSessionEndpoint)
	}
	if in.Prompt != nil {
		p.Prompt = strings.TrimSpace(*in.Prompt)
	}
	if in.MaxAge != nil {
		p.MaxAge = *in.MaxAge
	}
	if in.AllowInsecureHTTP != nil {
		p.AllowInsecureHTTP = *in.AllowInsecureHTTP
	}
	if in.Enabled != nil {
		p.Enabled = *in.Enabled
	}
	if in.AutoCreate != nil {
		p.AutoCreate = *in.AutoCreate
	}
	if in.CreateGroups != nil {
		p.CreateGroups = *in.CreateGroups
	}
	if in.RequireEmailVerified != nil {
		p.RequireEmailVerified = *in.RequireEmailVerified
	}
	if in.AllowAdminRole != nil {
		p.AllowAdminRole = *in.AllowAdminRole
	}
	if in.AdminRoleValues != nil {
		p.AdminRoleValuesJSON = encodeStrings(*in.AdminRoleValues)
	}
	if in.AllowedGroups != nil {
		p.AllowedGroupsJSON = encodeStrings(*in.AllowedGroups)
	}
	if in.GroupMappings != nil {
		p.GroupMappingsJSON = encodeMap(*in.GroupMappings)
	}
	if in.UsernameClaim != nil {
		p.UsernameClaim = strings.TrimSpace(*in.UsernameClaim)
	}
	if in.EmailClaim != nil {
		p.EmailClaim = strings.TrimSpace(*in.EmailClaim)
	}
	if in.EmailVerifiedClaim != nil {
		p.EmailVerifiedClaim = strings.TrimSpace(*in.EmailVerifiedClaim)
	}
	if in.DisplayNameClaim != nil {
		p.DisplayNameClaim = strings.TrimSpace(*in.DisplayNameClaim)
	}
	if in.UIDClaim != nil {
		p.UIDClaim = strings.TrimSpace(*in.UIDClaim)
	}
	if in.GIDClaim != nil {
		p.GIDClaim = strings.TrimSpace(*in.GIDClaim)
	}
	if in.GroupsClaim != nil {
		p.GroupsClaim = strings.TrimSpace(*in.GroupsClaim)
	}
	if in.RoleClaim != nil {
		p.RoleClaim = strings.TrimSpace(*in.RoleClaim)
	}
	if in.QuotaClaim != nil {
		p.QuotaClaim = strings.TrimSpace(*in.QuotaClaim)
	}
	clearSecret := in.ClearClientSecret != nil && *in.ClearClientSecret
	hasNewSecret := in.ClientSecret != nil && *in.ClientSecret != "" && *in.ClientSecret != "******"
	if clearSecret && hasNewSecret {
		return errs.BadRequest("不能同时清除和更新 client secret")
	}
	if clearSecret {
		p.ClientSecretEnc = ""
	} else if hasNewSecret {
		enc, err := m.app.Settings.Encrypt([]byte(*in.ClientSecret))
		if err != nil {
			return errs.Internal(err)
		}
		p.ClientSecretEnc = enc
	}
	if p.DisplayName == "" {
		p.DisplayName = p.Name
	}
	if p.Name != "" {
		p.GroupPrefix = "oidc-" + p.Name + "-"
	}
	return nil
}

func validateProvider(p *providerRecord) error {
	if !providerNamePattern.MatchString(p.Name) || strings.Contains(p.Name, "..") {
		return errs.BadRequest("提供方名称只能包含小写字母、数字、. _ -，且以字母或数字开头")
	}
	if p.Name == "logout" {
		return errs.BadRequest("提供方名称 logout 为保留值")
	}
	if err := validateHTTPURL(p.Issuer, "issuer", false, "", p.AllowInsecureHTTP); err != nil {
		return err
	}
	if strings.TrimSpace(p.ClientID) == "" || len(p.ClientID) > 255 {
		return errs.BadRequest("client_id 不能为空且不能超过 255 字节")
	}
	if len(p.ClientSecretEnc) > 8192 {
		return errs.BadRequest("client secret 过长")
	}
	scopes, err := decodeStrings(p.ScopesJSON)
	if err != nil {
		return errs.BadRequest("scopes 配置损坏")
	}
	hasOpenID := false
	for _, scope := range scopes {
		if scope == "openid" {
			hasOpenID = true
			break
		}
	}
	if !hasOpenID {
		return errs.BadRequest("scopes 必须包含 openid")
	}
	if p.RedirectURL != "" {
		if err := validateHTTPURL(p.RedirectURL, "redirect_url", true, p.Name, p.AllowInsecureHTTP); err != nil {
			return err
		}
	}
	if p.EndSessionEndpoint != "" {
		if err := validateHTTPURL(p.EndSessionEndpoint, "end_session_endpoint", false, "", p.AllowInsecureHTTP); err != nil {
			return err
		}
	}
	if p.Prompt != "" {
		for _, value := range strings.Fields(p.Prompt) {
			switch value {
			case "none", "login", "consent", "select_account":
			default:
				return errs.BadRequest("prompt 包含不支持的值 %q", value)
			}
		}
	}
	if p.MaxAge < 0 {
		return errs.BadRequest("max_age 不能为负数")
	}
	for name, value := range map[string]string{
		"username_claim": p.UsernameClaim, "email_claim": p.EmailClaim,
		"email_verified_claim": p.EmailVerifiedClaim, "display_name_claim": p.DisplayNameClaim,
		"uid_claim": p.UIDClaim, "gid_claim": p.GIDClaim, "groups_claim": p.GroupsClaim,
		"role_claim": p.RoleClaim, "quota_claim": p.QuotaClaim,
	} {
		if value == "" && (name == "role_claim" || name == "quota_claim") {
			continue
		}
		if err := validateClaimPath(value); err != nil {
			return errs.BadRequest("%s 无效", name)
		}
	}
	adminValues, err := decodeStrings(p.AdminRoleValuesJSON)
	if err != nil {
		return errs.BadRequest("admin_role_values 配置损坏")
	}
	if p.AllowAdminRole {
		if len(adminValues) == 0 {
			return errs.BadRequest("启用管理员角色映射时必须配置 admin_role_values")
		}
		if !p.RequireEmailVerified {
			return errs.BadRequest("启用管理员角色映射时必须要求邮箱已验证")
		}
	}
	allowed, err := decodeStrings(p.AllowedGroupsJSON)
	if err != nil {
		return errs.BadRequest("allowed_groups 配置损坏")
	}
	mappings, err := decodeMap(p.GroupMappingsJSON)
	if err != nil {
		return errs.BadRequest("group_mappings 配置损坏")
	}
	for _, raw := range allowed {
		if len(raw) == 0 || len(raw) > 256 {
			return errs.BadRequest("allowed_groups 含无效值")
		}
	}
	for external, local := range mappings {
		if strings.TrimSpace(external) == "" || len(external) > 256 {
			return errs.BadRequest("group_mappings 含无效外部组名")
		}
		name := p.GroupPrefix + strings.ToLower(strings.TrimSpace(local))
		if local == "" {
			return errs.BadRequest("group_mappings 的目标组名不能为空")
		}
		if err := auth.ValidateGroupName(name); err != nil {
			return errs.BadRequest("group_mappings 目标组名 %q 无效", local)
		}
	}
	if err := auth.ValidateGroupName(p.GroupPrefix + "probe"); err != nil {
		return errs.BadRequest("提供方组名前缀无效")
	}
	return nil
}

func validateClaimPath(value string) error {
	if value == "" || len(value) > 255 || strings.Contains(value, "..") || !claimPathPattern.MatchString(value) {
		return errors.New("invalid claim path")
	}
	return nil
}

func validateHTTPURL(raw, field string, callback bool, providerName string, allowInsecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errs.BadRequest("%s 不是有效 URL", field)
	}
	if u.Scheme != "https" {
		if u.Scheme != "http" {
			return errs.BadRequest("%s 必须使用 https", field)
		}
		if !insecureHTTPAllowed(u.Hostname(), allowInsecure) {
			return errs.BadRequest("%s 必须使用 https；启用 allow_insecure_http 后也仅允许本机或私网 IP", field)
		}
	}
	if callback && providerName != "" {
		suffix := "/api/v1/auth/oidc/" + providerName + "/callback"
		if !strings.HasSuffix(u.Path, suffix) {
			return errs.BadRequest("redirect_url 必须指向本应用的回调路径")
		}
	}
	return nil
}

func insecureHTTPAllowed(hostname string, allowInsecure bool) bool {
	if !allowInsecure {
		return isLoopbackIP(hostname)
	}
	ip := net.ParseIP(hostname)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func isLoopbackIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func makeProviderView(p *providerRecord) (providerView, error) {
	scopes, err := decodeStrings(p.ScopesJSON)
	if err != nil {
		return providerView{}, err
	}
	adminValues, err := decodeStrings(p.AdminRoleValuesJSON)
	if err != nil {
		return providerView{}, err
	}
	allowed, err := decodeStrings(p.AllowedGroupsJSON)
	if err != nil {
		return providerView{}, err
	}
	mappings, err := decodeMap(p.GroupMappingsJSON)
	if err != nil {
		return providerView{}, err
	}
	return providerView{
		ID: p.ID, Name: p.Name, DisplayName: p.DisplayName, Icon: p.Icon,
		Issuer: p.Issuer, ClientID: p.ClientID, ClientSecretSet: p.ClientSecretEnc != "",
		Scopes: scopes, RedirectURL: p.RedirectURL, EndSessionEndpoint: p.EndSessionEndpoint,
		Prompt: p.Prompt, MaxAge: p.MaxAge, AllowInsecureHTTP: p.AllowInsecureHTTP,
		Enabled: p.Enabled, AutoCreate: p.AutoCreate,
		CreateGroups: p.CreateGroups, RequireEmailVerified: p.RequireEmailVerified,
		AllowAdminRole: p.AllowAdminRole, AdminRoleValues: adminValues,
		AllowedGroups: allowed, GroupMappings: mappings, GroupPrefix: p.GroupPrefix,
		UsernameClaim: p.UsernameClaim, EmailClaim: p.EmailClaim,
		EmailVerifiedClaim: p.EmailVerifiedClaim, DisplayNameClaim: p.DisplayNameClaim,
		UIDClaim: p.UIDClaim, GIDClaim: p.GIDClaim, GroupsClaim: p.GroupsClaim,
		RoleClaim: p.RoleClaim, QuotaClaim: p.QuotaClaim,
		LoginURL:  "/api/v1/auth/oidc/" + p.Name + "/login",
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}, nil
}

func (m *Module) registerProvider(p *providerRecord) {
	if p.Enabled {
		name := p.DisplayName
		if name == "" {
			name = p.Name
		}
		m.app.Auth.RegisterProvider(auth.Provider{
			ID: p.Name, Name: name, Type: "oidc",
			LoginURL: "/api/v1/auth/oidc/" + p.Name + "/login", Icon: p.Icon,
		})
		return
	}
	m.app.Auth.UnregisterProvider(p.Name)
}

func (m *Module) refreshFeature(ctx context.Context) error {
	var count int64
	if err := m.db(ctx).Model(&providerRecord{}).Where("enabled = ?", true).Count(&count).Error; err != nil {
		return err
	}
	m.app.SetFeature("oidc", count > 0)
	return nil
}

func (m *Module) publishProviderChange(r *http.Request, actor *auth.Identity, action string, p *providerRecord) {
	if m.app.Bus == nil || actor == nil || actor.User == nil {
		return
	}
	m.app.Bus.Publish(r.Context(), core.Event{
		Type: bus.ConfigChange, Username: actor.User.Username, UserID: actor.User.ID,
		Protocol: "http", IP: httpx.ClientIP(r),
		Extra: map[string]any{"kind": "oidc-provider", "action": action, "provider": p.Name},
	})
}

func (m *Module) purgeProviderState(ctx context.Context, name string) error {
	return m.db(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("provider_name = ?", name).Delete(&authFlow{}).Error; err != nil {
			return err
		}
		if err := tx.Where("provider_name = ?", name).Delete(&oidcSession{}).Error; err != nil {
			return err
		}
		return tx.Where("provider_name = ?", name).Delete(&logoutState{}).Error
	})
}

func (m *Module) cleanupLoop(ctx context.Context) {
	m.cleanup(ctx)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.cleanup(ctx)
		}
	}
}

func (m *Module) cleanup(ctx context.Context) {
	if m.app == nil || m.app.DB == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	now := time.Now().UTC()
	_ = m.db(cctx).Where("expires_at < ?", now).Delete(&authFlow{}).Error
	_ = m.db(cctx).Where("expires_at < ?", now).Delete(&oidcSession{}).Error
	_ = m.db(cctx).Where("expires_at < ?", now).Delete(&logoutState{}).Error
}

func encodeStrings(values []string) string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func decodeStrings(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return []string{}, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func encodeMap(values map[string]string) string {
	if values == nil {
		values = map[string]string{}
	}
	b, _ := json.Marshal(values)
	return string(b)
}

func decodeMap(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *Module) clientSecret(ctx context.Context, p *providerRecord) (string, error) {
	if p.ClientSecretEnc == "" {
		return "", nil
	}
	plain, err := m.app.Settings.Decrypt(p.ClientSecretEnc)
	if err != nil {
		return "", fmt.Errorf("解密 OIDC client secret: %w", err)
	}
	return string(plain), nil
}

func providerScopes(p *providerRecord) ([]string, error) {
	scopes, err := decodeStrings(p.ScopesJSON)
	if err != nil {
		return nil, err
	}
	for _, scope := range scopes {
		if scope == "openid" {
			return scopes, nil
		}
	}
	return nil, errs.BadRequest("OIDC scopes 缺少 openid")
}

func providerAllowsGroup(p *providerRecord, raw string) bool {
	allowed, err := decodeStrings(p.AllowedGroupsJSON)
	if err != nil || len(allowed) == 0 {
		return err == nil
	}
	for _, value := range allowed {
		if value == raw {
			return true
		}
	}
	return false
}

func (m *Module) syncProviders(ctx context.Context) error {
	var rows []providerRecord
	if err := m.db(ctx).Where("enabled = ?", true).Find(&rows).Error; err != nil {
		return err
	}
	enabled := make(map[string]bool, len(rows))
	for i := range rows {
		enabled[rows[i].Name] = true
		m.registerProvider(&rows[i])
	}
	for _, provider := range m.app.Auth.Providers() {
		if provider.Type == "oidc" && !enabled[provider.ID] {
			m.app.Auth.UnregisterProvider(provider.ID)
		}
	}
	m.app.SetFeature("oidc", len(rows) > 0)
	return nil
}
