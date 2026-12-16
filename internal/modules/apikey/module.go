// Package apikey 管理 API Key 的创建、撤销、权限范围和认证。
package apikey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// Module 实现 API Key 管理模块。
type Module struct {
	app *core.App
}

type cachedIdentityContextKey struct{}

type cachedIdentity struct {
	token    string
	identity *auth.Identity
}

type scopePayload struct {
	Scope  *string         `json:"scope"`
	Scopes json.RawMessage `json:"scopes"`
}

type createRequest struct {
	UserID    *uint           `json:"user_id"`
	Name      string          `json:"name"`
	Scope     *string         `json:"scope"`
	Scopes    json.RawMessage `json:"scopes"`
	ExpiresAt json.RawMessage `json:"expires_at"`
	ExpiresIn *string         `json:"expires_in"`
}

type updateRequest struct {
	Name      *string         `json:"name"`
	Scope     *string         `json:"scope"`
	Scopes    json.RawMessage `json:"scopes"`
	ExpiresAt json.RawMessage `json:"expires_at"`
	ExpiresIn *string         `json:"expires_in"`
}

type keyView struct {
	ID         uint       `json:"id"`
	UserID     uint       `json:"user_id"`
	Username   string     `json:"username"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Scope      string     `json:"scope"`
	Scopes     []string   `json:"scopes"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	Active     bool       `json:"active"`
}

type createdKeyView struct {
	keyView
	Token string `json:"token"`
}

// New 创建 API Key 模块。
func New() core.Module { return &Module{} }

func (*Module) Name() string { return "apikey" }

func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.API == nil || app.Admin == nil || app.Auth == nil || app.Store == nil {
		return errs.Internal(errors.New("apikey 初始化参数不完整"))
	}
	if err := app.Migrate(&Key{}); err != nil {
		return errs.Internal(err)
	}
	m.app = app
	app.Auth.AddAuthenticator(auth.AuthenticatorFunc(m.authenticate))
	app.Use(m.scopeMiddleware())

	app.API.Get("/apikeys", m.handle(m.listOwn))
	app.API.Post("/apikeys", m.handle(m.createOwn))
	app.API.Get("/apikeys/{id}", m.handle(m.getOwn))
	app.API.Put("/apikeys/{id}", m.handle(m.updateOwn))
	app.API.Patch("/apikeys/{id}", m.handle(m.updateOwn))
	app.API.Post("/apikeys/{id}/revoke", m.handle(m.revokeOwn))
	app.API.Delete("/apikeys/{id}", m.handle(m.deleteOwn))

	app.Admin.Get("/apikeys", m.handle(m.listAdmin))
	app.Admin.Post("/apikeys", m.handle(m.createAdmin))
	app.Admin.Get("/apikeys/{id}", m.handle(m.getAdmin))
	app.Admin.Put("/apikeys/{id}", m.handle(m.updateAdmin))
	app.Admin.Patch("/apikeys/{id}", m.handle(m.updateAdmin))
	app.Admin.Post("/apikeys/{id}/revoke", m.handle(m.revokeAdmin))
	app.Admin.Delete("/apikeys/{id}", m.handle(m.deleteAdmin))

	app.SetFeature("apikey", true)
	app.Provide("apikey", m)
	return nil
}

func (m *Module) authenticate(request *http.Request) (*auth.Identity, error) {
	token := strings.TrimSpace(request.Header.Get("X-API-Key"))
	if token == "" {
		return nil, nil
	}
	if cached, ok := request.Context().Value(cachedIdentityContextKey{}).(cachedIdentity); ok && cached.token == token {
		return cloneIdentity(cached.identity), nil
	}
	if !validTokenShape(token) {
		return nil, errs.Unauthorized("API Key 无效")
	}
	now := time.Now().UTC()
	var key Key
	err := m.app.DB.WithContext(request.Context()).Where("hash = ?", hashToken(token)).First(&key).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.Unauthorized("API Key 无效")
	}
	if err != nil {
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 存储暂不可用").Wrap(err)
	}
	if !key.active(now) {
		return nil, errs.Unauthorized("API Key 已撤销或过期")
	}
	scope, err := normalizeScope(key.ScopeLevel)
	if err != nil {
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 权限配置无效").Wrap(err)
	}
	var user store.User
	err = m.app.DB.WithContext(request.Context()).First(&user, key.UserID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.Unauthorized("API Key 无效")
	}
	if err != nil {
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "用户存储暂不可用").Wrap(err)
	}
	if !user.Active() {
		return nil, errs.Unauthorized("账号已被禁用")
	}
	groups, err := m.app.Store.UserMemberships(request.Context(), user.ID)
	if err != nil {
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "用户组信息暂不可用").Wrap(err)
	}
	if groups == nil {
		groups = []store.Membership{}
	}
	if scope == ScopeRead {
		user.Permissions = (vfs.ParsePerms(user.Permissions) & vfs.PermRead).String()
	}
	updateResult := m.app.DB.WithContext(request.Context()).Model(&Key{}).
		Where("id = ? AND revoked_at IS NULL", key.ID).
		Updates(map[string]any{"last_used_at": now, "updated_at": now})
	if updateResult.Error != nil {
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 状态更新失败").Wrap(updateResult.Error)
	}
	if updateResult.RowsAffected == 0 {
		return nil, errs.Unauthorized("API Key 已撤销")
	}
	key.LastUsedAt = &now
	identity := &auth.Identity{
		User:      &user,
		Groups:    groups,
		Method:    auth.MethodAPIKey,
		SessionID: fmt.Sprintf("apikey:%d", key.ID),
		ExpiresAt: time.Time{},
		Scopes:    []string{scope},
	}
	if key.ExpiresAt != nil {
		identity.ExpiresAt = *key.ExpiresAt
	}
	return identity, nil
}

func cloneIdentity(identity *auth.Identity) *auth.Identity {
	if identity == nil || identity.User == nil {
		return nil
	}
	userCopy := *identity.User
	return &auth.Identity{
		User:      &userCopy,
		Groups:    append([]store.Membership(nil), identity.Groups...),
		Method:    identity.Method,
		SessionID: identity.SessionID,
		ExpiresAt: identity.ExpiresAt,
		Scopes:    append([]string(nil), identity.Scopes...),
	}
}

func (m *Module) scopeMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			identity := auth.FromContext(request.Context())
			token := strings.TrimSpace(request.Header.Get("X-API-Key"))
			if token != "" {
				resolved, err := m.authenticate(request)
				if err != nil {
					httpx.Error(writer, request, err)
					return
				}
				identity = resolved
				contextWithIdentity := context.WithValue(request.Context(), cachedIdentityContextKey{}, cachedIdentity{token: token, identity: resolved})
				contextWithIdentity = auth.WithIdentity(contextWithIdentity, resolved)
				request = request.WithContext(contextWithIdentity)
			}
			if identity != nil && (identity.Method == auth.MethodAPIKey || len(identity.Scopes) > 0) {
				if err := checkScope(identity, request.Method, request.URL.Path); err != nil {
					httpx.Error(writer, request, err)
					return
				}
			}
			next.ServeHTTP(writer, request)
		})
	}
}

func checkScope(identity *auth.Identity, method, requestPath string) error {
	if identity == nil || identity.User == nil {
		return errs.Unauthorized("请先登录")
	}
	scope := ScopeRead
	for _, item := range identity.Scopes {
		if strings.EqualFold(item, ScopeWrite) {
			scope = ScopeWrite
			break
		}
	}
	if scope == ScopeRead && !safeMethod(method) {
		return errs.Forbidden("该 API Key 仅允许只读访问")
	}
	cleanPath := path.Clean("/" + strings.TrimPrefix(requestPath, "/"))
	if cleanPath == "/api/v1/admin" || strings.HasPrefix(cleanPath, "/api/v1/admin/") {
		return errs.Forbidden("API Key 不能访问管理接口")
	}
	if cleanPath != "/api/v1" && !strings.HasPrefix(cleanPath, "/api/v1/") {
		return errs.Forbidden("API Key 仅允许访问 /api/v1 接口")
	}
	if credentialCreationPath(cleanPath, method) {
		return errs.Forbidden("API Key 不能创建或升级二次凭据")
	}
	return nil
}

func safeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func credentialCreationPath(cleanPath, method string) bool {
	if strings.HasPrefix(cleanPath, "/api/v1/auth/") {
		if cleanPath == "/api/v1/auth/me" || cleanPath == "/api/v1/auth/providers" {
			return false
		}
		return true
	}
	for _, value := range []string{
		"/api/v1/mfa",
		"/api/v1/oidc",
		"/api/v1/login",
		"/api/v1/sessions",
		"/api/v1/wopi/open",
		"/api/v1/wopi/token",
	} {
		if cleanPath == value || strings.HasPrefix(cleanPath, value+"/") {
			return true
		}
	}
	if strings.HasPrefix(cleanPath, "/api/v1/ssh-keys") ||
		strings.HasPrefix(cleanPath, "/api/v1/public-keys") {
		return true
	}
	if strings.HasPrefix(cleanPath, "/api/v1/apikeys") && !safeMethod(method) && method != http.MethodDelete {
		return true
	}
	if strings.HasPrefix(cleanPath, "/api/v1/shares") && !safeMethod(method) {
		return true
	}
	if strings.HasPrefix(cleanPath, "/api/v1/s/") && !safeMethod(method) {
		return true
	}
	return false
}

func (m *Module) handle(next func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if err := next(writer, request); err != nil {
			httpx.Error(writer, request, err)
		}
	}
}

func (m *Module) currentIdentity(request *http.Request) (*auth.Identity, error) {
	identity := auth.FromContext(request.Context())
	if identity == nil || identity.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	return identity, nil
}

func (m *Module) listOwn(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.list(writer, request, identity.User.ID, false)
}

func (m *Module) listAdmin(writer http.ResponseWriter, request *http.Request) error {
	var userID uint
	if value := strings.TrimSpace(request.URL.Query().Get("user_id")); value != "" {
		parsed, err := strconv.ParseUint(value, 10, 64)
		if err != nil || parsed == 0 {
			return errs.BadRequest("user_id 无效")
		}
		userID = uint(parsed)
	}
	return m.list(writer, request, userID, true)
}

func (m *Module) list(writer http.ResponseWriter, request *http.Request, userID uint, admin bool) error {
	page := httpx.ParsePage(request)
	query := m.app.DB.WithContext(request.Context()).Model(&Key{})
	if userID != 0 {
		query = query.Where("user_id = ?", userID)
	}
	if !httpx.QueryBool(request, "include_revoked") {
		query = query.Where("revoked_at IS NULL")
	}
	if httpx.QueryBool(request, "active_only") {
		now := time.Now().UTC()
		query = query.Where("revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?)", now)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 列表暂不可用").Wrap(err)
	}
	var keys []Key
	if err := query.Order("id DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&keys).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 列表暂不可用").Wrap(err)
	}
	views, err := m.views(request.Context(), keys)
	if err != nil {
		return err
	}
	_ = admin
	httpx.OK(writer, httpx.NewList(views, total))
	return nil
}

func (m *Module) createOwn(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.create(writer, request, identity.User.ID, false)
}

func (m *Module) createAdmin(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.create(writer, request, identity.User.ID, true)
}

func (m *Module) create(writer http.ResponseWriter, request *http.Request, defaultUserID uint, admin bool) error {
	var input createRequest
	if err := decodeBody(request, &input); err != nil {
		return err
	}
	userID := defaultUserID
	if input.UserID != nil {
		if !admin && *input.UserID != defaultUserID {
			return errs.Forbidden("不能为其他用户创建 API Key")
		}
		userID = *input.UserID
	}
	if userID == 0 {
		return errs.BadRequest("user_id 无效")
	}
	user, err := m.app.Store.GetUser(request.Context(), userID)
	if err != nil {
		return err
	}
	if !user.Active() {
		return errs.Forbidden("不能为已禁用用户创建 API Key")
	}
	name, err := validateKeyName(input.Name)
	if err != nil {
		return err
	}
	scope, _, err := parseScope(scopePayload{Scope: input.Scope, Scopes: input.Scopes}, ScopeRead)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	expiry, _, err := expiryFromRaw(input.ExpiresAt, input.ExpiresIn, now)
	if err != nil {
		return err
	}
	token, prefix, hash, err := generateToken()
	if err != nil {
		return errs.Internal(err)
	}
	key := Key{
		UserID:     userID,
		Name:       name,
		Prefix:     prefix,
		Hash:       hash,
		ScopeLevel: scope,
		ExpiresAt:  expiry,
	}
	if err := m.app.DB.WithContext(request.Context()).Create(&key).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 创建失败").Wrap(err)
	}
	view := m.view(key, user.Username)
	httpx.Created(writer, createdKeyView{keyView: view, Token: token})
	return nil
}

func (m *Module) getOwn(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	key, err := m.getKey(request, identity.User.ID, false)
	if err != nil {
		return err
	}
	views, err := m.views(request.Context(), []Key{*key})
	if err != nil {
		return err
	}
	httpx.OK(writer, views[0])
	return nil
}

func (m *Module) getAdmin(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	key, err := m.getKey(request, identity.User.ID, true)
	if err != nil {
		return err
	}
	views, err := m.views(request.Context(), []Key{*key})
	if err != nil {
		return err
	}
	httpx.OK(writer, views[0])
	return nil
}

func (m *Module) getKey(request *http.Request, ownerID uint, admin bool) (*Key, error) {
	id, err := parseID(request)
	if err != nil {
		return nil, err
	}
	var key Key
	query := m.app.DB.WithContext(request.Context()).Where("id = ?", id)
	if !admin {
		query = query.Where("user_id = ?", ownerID)
	}
	if err := query.First(&key).Error; err != nil {
		return nil, statusForLookup(err)
	}
	return &key, nil
}

func (m *Module) updateOwn(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.update(writer, request, identity.User.ID, false)
}

func (m *Module) updateAdmin(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.update(writer, request, identity.User.ID, true)
}

func (m *Module) update(writer http.ResponseWriter, request *http.Request, ownerID uint, admin bool) error {
	key, err := m.getKey(request, ownerID, admin)
	if err != nil {
		return err
	}
	if key.RevokedAt != nil {
		return errs.Conflict("API Key 已撤销，不能修改")
	}
	var input updateRequest
	if err := decodeBody(request, &input); err != nil {
		return err
	}
	updates := map[string]any{}
	if input.Name != nil {
		name, err := validateKeyName(*input.Name)
		if err != nil {
			return err
		}
		updates["name"] = name
	}
	scope, scopeSet, err := parseScope(scopePayload{Scope: input.Scope, Scopes: input.Scopes}, "")
	if err != nil {
		return err
	}
	if scopeSet {
		updates["scope"] = scope
	}
	expiry, expirySet, err := expiryFromRaw(input.ExpiresAt, input.ExpiresIn, time.Now().UTC())
	if err != nil {
		return err
	}
	if expirySet {
		updates["expires_at"] = expiry
	}
	if len(updates) == 0 {
		return errs.BadRequest("没有可更新的字段")
	}
	if err := m.app.DB.WithContext(request.Context()).Model(&Key{}).Where("id = ?", key.ID).Updates(updates).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 更新失败").Wrap(err)
	}
	var updated Key
	if err := m.app.DB.WithContext(request.Context()).First(&updated, key.ID).Error; err != nil {
		return statusForLookup(err)
	}
	views, err := m.views(request.Context(), []Key{updated})
	if err != nil {
		return err
	}
	httpx.OK(writer, views[0])
	return nil
}

func (m *Module) revokeOwn(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.revoke(writer, request, identity.User.ID, false)
}

func (m *Module) revokeAdmin(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.revoke(writer, request, identity.User.ID, true)
}

func (m *Module) revoke(writer http.ResponseWriter, request *http.Request, ownerID uint, admin bool) error {
	key, err := m.getKey(request, ownerID, admin)
	if err != nil {
		return err
	}
	if key.RevokedAt == nil {
		now := time.Now().UTC()
		if err := m.app.DB.WithContext(request.Context()).Model(&Key{}).
			Where("id = ? AND revoked_at IS NULL", key.ID).
			Update("revoked_at", now).Error; err != nil {
			return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 撤销失败").Wrap(err)
		}
	}
	httpx.NoContent(writer)
	return nil
}

func (m *Module) deleteOwn(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.deleteKey(writer, request, identity.User.ID, false)
}

func (m *Module) deleteAdmin(writer http.ResponseWriter, request *http.Request) error {
	identity, err := m.currentIdentity(request)
	if err != nil {
		return err
	}
	return m.deleteKey(writer, request, identity.User.ID, true)
}

func (m *Module) deleteKey(writer http.ResponseWriter, request *http.Request, ownerID uint, admin bool) error {
	key, err := m.getKey(request, ownerID, admin)
	if err != nil {
		return err
	}
	if err := m.app.DB.WithContext(request.Context()).Delete(&Key{}, key.ID).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 删除失败").Wrap(err)
	}
	httpx.NoContent(writer)
	return nil
}

func (m *Module) views(ctx context.Context, keys []Key) ([]keyView, error) {
	userIDs := make([]uint, 0, len(keys))
	seen := map[uint]bool{}
	for _, key := range keys {
		if !seen[key.UserID] {
			seen[key.UserID] = true
			userIDs = append(userIDs, key.UserID)
		}
	}
	usernames := map[uint]string{}
	if len(userIDs) > 0 {
		var users []store.User
		if err := m.app.DB.WithContext(ctx).Where("id IN ?", userIDs).Find(&users).Error; err != nil {
			return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "用户信息暂不可用").Wrap(err)
		}
		for _, user := range users {
			usernames[user.ID] = user.Username
		}
	}
	now := time.Now().UTC()
	views := make([]keyView, 0, len(keys))
	for _, key := range keys {
		views = append(views, m.viewWithUsername(key, usernames[key.UserID], now))
	}
	return views, nil
}

func (m *Module) view(key Key, username string) keyView {
	return m.viewWithUsername(key, username, time.Now().UTC())
}

func (m *Module) viewWithUsername(key Key, username string, now time.Time) keyView {
	return keyView{
		ID:         key.ID,
		UserID:     key.UserID,
		Username:   username,
		Name:       key.Name,
		Prefix:     key.Prefix,
		Scope:      key.ScopeLevel,
		Scopes:     key.scopes(),
		ExpiresAt:  key.ExpiresAt,
		RevokedAt:  key.RevokedAt,
		LastUsedAt: key.LastUsedAt,
		CreatedAt:  key.CreatedAt,
		UpdatedAt:  key.UpdatedAt,
		Active:     key.active(now),
	}
}

func parseScope(payload scopePayload, fallback string) (string, bool, error) {
	level := ""
	hasValue := false
	if payload.Scope != nil {
		normalized, err := normalizeScope(*payload.Scope)
		if err != nil {
			return "", true, err
		}
		level = normalized
		hasValue = true
	}
	if len(payload.Scopes) > 0 && string(payload.Scopes) != "null" {
		var single string
		if err := jsonUnmarshal(payload.Scopes, &single); err == nil {
			normalized, err := normalizeScope(single)
			if err != nil {
				return "", true, err
			}
			if hasValue && level != normalized {
				return "", true, errs.BadRequest("scope 和 scopes 不一致")
			}
			level = normalized
			hasValue = true
		} else {
			var list []string
			if err := jsonUnmarshal(payload.Scopes, &list); err != nil {
				return "", true, errs.BadRequest("scopes 必须是字符串或字符串数组")
			}
			normalized, err := normalizeScopes(list)
			if err != nil {
				return "", true, err
			}
			if hasValue && level != normalized {
				return "", true, errs.BadRequest("scope 和 scopes 不一致")
			}
			level = normalized
			hasValue = true
		}
	}
	if hasValue {
		return level, true, nil
	}
	return fallback, false, nil
}

func parseID(request *http.Request) (uint, error) {
	value := chi.URLParam(request, "id")
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil || parsed == 0 {
		return 0, errs.BadRequest("API Key ID 无效")
	}
	return uint(parsed), nil
}

func decodeBody(request *http.Request, destination any) error {
	if request.Body == nil {
		return errs.BadRequest("请求体不能为空")
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, httpx.MaxJSONBody+1))
	if err != nil {
		return errs.BadRequest("读取请求体失败：%v", err)
	}
	if len(body) > httpx.MaxJSONBody {
		return errs.TooLarge("请求体超过 4MB")
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return errs.BadRequest("请求体不能为空")
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return errs.BadRequest("请求体 JSON 格式错误：%v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errs.BadRequest("请求体只能包含一个 JSON 值")
	}
	return nil
}
