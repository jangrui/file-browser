package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	netmail "net/mail"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-chi/chi/v5"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	flowTTL           = 10 * time.Minute
	logoutTTL         = 10 * time.Minute
	flowCookieName    = "fb_oidc_flow"
	logoutCookieName  = "fb_oidc_logout"
	flowCookiePath    = "/api/v1/auth/oidc"
	maxProviderError  = 200
	maxReturnPathSize = 1024
)

func (m *Module) handleLogin(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "provider")
	p, err := m.providerByName(r.Context(), name)
	if err != nil {
		fail(w, r, err)
		return
	}
	if !p.Enabled {
		fail(w, r, errs.NotFound("OIDC 提供方已停用"))
		return
	}
	redirectURL, err := m.callbackURL(r, p)
	if err != nil {
		fail(w, r, err)
		return
	}
	op, err := m.discover(r.Context(), p)
	if err != nil {
		fail(w, r, errs.New(http.StatusBadGateway, "oidc_discovery_failed", "无法连接 OIDC 提供方").Wrap(err))
		return
	}
	secret, err := m.clientSecret(r.Context(), p)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	scopes, err := providerScopes(p)
	if err != nil {
		fail(w, r, err)
		return
	}
	state, err := randomToken(32)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	nonce, err := randomToken(32)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	verifier, err := randomToken(32)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	verifierEnc, err := m.app.Settings.Encrypt([]byte(verifier))
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	now := time.Now().UTC()
	_ = m.db(r.Context()).Where("expires_at < ?", now).Delete(&authFlow{}).Error
	flow := authFlow{
		State: state, ProviderName: p.Name, Nonce: nonce, VerifierEnc: verifierEnc,
		RedirectURI: redirectURL, Next: safeNext(r.URL.Query().Get("next")),
		ExpiresAt: now.Add(flowTTL), CreatedAt: now,
	}
	if err := m.db(r.Context()).Create(&flow).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	setShortCookie(w, r, flowCookieName, state, flowCookiePath, now.Add(flowTTL))

	cfg, err := m.oauthConfig(op, p, secret, redirectURL, scopes)
	if err != nil {
		fail(w, r, err)
		return
	}
	options := []oauth2.AuthCodeOption{
		gooidc.Nonce(nonce),
		oauth2.SetAuthURLParam("code_challenge", pkceChallenge(verifier)),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	}
	if p.Prompt != "" {
		options = append(options, oauth2.SetAuthURLParam("prompt", p.Prompt))
	}
	if p.MaxAge > 0 {
		options = append(options, oauth2.SetAuthURLParam("max_age", strconv.Itoa(p.MaxAge)))
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, cfg.AuthCodeURL(state, options...), http.StatusFound)
}

func (m *Module) handleCallback(w http.ResponseWriter, r *http.Request) {
	clearShortCookie(w, r, flowCookieName, flowCookiePath)
	providerName := chi.URLParam(r, "provider")
	now := time.Now().UTC()
	cookie, err := r.Cookie(flowCookieName)
	if err != nil || cookie.Value == "" {
		fail(w, r, errs.Unauthorized("OIDC 登录状态缺失，请重新发起登录"))
		return
	}
	state := r.URL.Query().Get("state")
	if state == "" || !constantTimeEqual(state, cookie.Value) {
		fail(w, r, errs.Unauthorized("OIDC state 校验失败"))
		return
	}
	var flow authFlow
	err = m.db(r.Context()).Where("state = ?", state).First(&flow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(w, r, errs.Unauthorized("OIDC 登录状态已失效"))
		return
	}
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if flow.ProviderName != providerName || !flow.ExpiresAt.After(now) {
		fail(w, r, errs.Unauthorized("OIDC 登录状态已失效"))
		return
	}
	res := m.db(r.Context()).Where(
		"state = ? AND provider_name = ? AND expires_at > ?", state, providerName, now,
	).Delete(&authFlow{})
	if res.Error != nil {
		fail(w, r, errs.Internal(res.Error))
		return
	}
	if res.RowsAffected != 1 {
		fail(w, r, errs.Unauthorized("OIDC 登录状态已被使用"))
		return
	}
	if providerError := r.URL.Query().Get("error"); providerError != "" {
		description := strings.TrimSpace(r.URL.Query().Get("error_description"))
		if description == "" {
			description = providerError
		}
		fail(w, r, errs.New(http.StatusUnauthorized, "oidc_provider_error", "OIDC 提供方拒绝登录：%s", shortText(description)))
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		fail(w, r, errs.BadRequest("OIDC 回调缺少授权码"))
		return
	}
	p, err := m.providerByName(r.Context(), providerName)
	if err != nil {
		fail(w, r, err)
		return
	}
	if !p.Enabled {
		fail(w, r, errs.NotFound("OIDC 提供方已停用"))
		return
	}
	op, err := m.discover(r.Context(), p)
	if err != nil {
		fail(w, r, errs.New(http.StatusBadGateway, "oidc_discovery_failed", "无法连接 OIDC 提供方").Wrap(err))
		return
	}
	secret, err := m.clientSecret(r.Context(), p)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	scopes, err := providerScopes(p)
	if err != nil {
		fail(w, r, err)
		return
	}
	verifier, err := m.app.Settings.Decrypt(flow.VerifierEnc)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	oauthCtx := context.WithValue(r.Context(), oauth2.HTTPClient, m.client)
	cfg, err := m.oauthConfig(op, p, secret, flow.RedirectURI, scopes)
	if err != nil {
		fail(w, r, err)
		return
	}
	token, err := cfg.Exchange(oauthCtx, code, oauth2.SetAuthURLParam("code_verifier", string(verifier)))
	if err != nil {
		fail(w, r, errs.New(http.StatusBadGateway, "oidc_exchange_failed", "OIDC 授权码交换失败").Wrap(err))
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		fail(w, r, errs.New(http.StatusBadGateway, "oidc_token_invalid", "OIDC 提供方未返回 ID Token"))
		return
	}
	idToken, err := op.Verifier(&gooidc.Config{ClientID: p.ClientID}).Verify(oauthCtx, rawIDToken)
	if err != nil {
		fail(w, r, errs.Unauthorized("OIDC ID Token 校验失败").Wrap(err))
		return
	}
	claims, err := validateIDToken(idToken, token.AccessToken, flow.Nonce, p, now)
	if err != nil {
		fail(w, r, err)
		return
	}

	if m.app.Locker == nil {
		fail(w, r, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "OIDC JIT 开户锁不可用"))
		return
	}
	var loginResult *auth.LoginResult
	ran, err := m.app.Locker.WithLock(r.Context(), "oidc-jit", 15*time.Second, func(lockCtx context.Context) error {
		ext, err := m.externalIdentity(lockCtx, p, idToken, claims)
		if err != nil {
			return err
		}
		loginResult, err = m.app.Auth.LoginExternal(lockCtx, ext, auth.LoginAttempt{
			IP: httpx.ClientIP(r), UserAgent: r.UserAgent(), Protocol: vfs.ProtoHTTP,
			Method: "external", Extra: map[string]any{"provider": p.Name, "subject": idToken.Subject},
		})
		return err
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	if !ran || loginResult == nil {
		fail(w, r, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "OIDC 开户正在处理，请重试"))
		return
	}
	if err := m.rememberSession(r.Context(), p, loginResult, rawIDToken); err != nil {
		revokeContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = m.app.Auth.RevokeSessions(revokeContext, loginResult.User)
		cancel()
		fail(w, r, errs.Internal(err))
		return
	}
	m.app.Auth.SetSessionCookie(w, r, loginResult.Token, loginResult.ExpiresAt)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, safeNext(flow.Next), http.StatusFound)
}

func (m *Module) handleLogout(w http.ResponseWriter, r *http.Request) {
	identity, err := m.sessionIdentity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	name := chi.URLParam(r, "provider")
	p, err := m.providerByName(r.Context(), name)
	if err != nil {
		fail(w, r, err)
		return
	}
	endpoint, err := m.endSessionEndpoint(r.Context(), p)
	if err != nil {
		fail(w, r, err)
		return
	}
	hint, err := m.sessionHint(r.Context(), identity.SessionID)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	state, err := randomToken(32)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	now := time.Now().UTC()
	row := logoutState{
		State: state, ProviderName: p.Name, SessionID: identity.SessionID,
		UserID: identity.User.ID, ExpiresAt: now.Add(logoutTTL), CreatedAt: now,
	}
	if err := m.db(r.Context()).Create(&row).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	setShortCookie(w, r, logoutCookieName, state, flowCookiePath, row.ExpiresAt)
	m.app.Auth.Logout(r.Context(), identity, httpx.ClientIP(r))
	m.app.Auth.ClearSessionCookie(w, r)
	logoutCallback, err := m.logoutCallbackURL(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		fail(w, r, errs.New(http.StatusBadGateway, "oidc_logout_invalid", "OIDC 退出地址无效").Wrap(err))
		return
	}
	query := target.Query()
	query.Set("client_id", p.ClientID)
	query.Set("post_logout_redirect_uri", logoutCallback)
	query.Set("state", state)
	if hint != "" {
		query.Set("id_token_hint", hint)
	}
	target.RawQuery = query.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (m *Module) handleLogoutCallback(w http.ResponseWriter, r *http.Request) {
	clearShortCookie(w, r, logoutCookieName, flowCookiePath)
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	cookie, err := r.Cookie(logoutCookieName)
	if err != nil || state == "" || !constantTimeEqual(state, cookie.Value) {
		fail(w, r, errs.Unauthorized("OIDC 退出状态校验失败"))
		return
	}
	now := time.Now().UTC()
	var row logoutState
	err = m.db(r.Context()).Where("state = ?", state).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(w, r, errs.Unauthorized("OIDC 退出状态已失效"))
		return
	}
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if !row.ExpiresAt.After(now) {
		fail(w, r, errs.Unauthorized("OIDC 退出状态已过期"))
		return
	}
	res := m.db(r.Context()).Where("state = ? AND expires_at > ?", state, now).Delete(&logoutState{})
	if res.Error != nil {
		fail(w, r, errs.Internal(res.Error))
		return
	}
	if res.RowsAffected != 1 {
		fail(w, r, errs.Unauthorized("OIDC 退出状态已被使用"))
		return
	}
	m.app.Auth.ClearSessionCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/", http.StatusFound)
}

func (m *Module) discover(ctx context.Context, p *providerRecord) (*gooidc.Provider, error) {
	if err := validateHTTPURL(p.Issuer, "issuer", false, "", p.AllowInsecureHTTP); err != nil {
		return nil, errs.BadRequest("OIDC issuer 配置无效").Wrap(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	op, err := gooidc.NewProvider(context.WithValue(ctx, oauth2.HTTPClient, m.client), p.Issuer)
	if err != nil {
		return nil, err
	}
	if err := validateDiscoveryEndpoints(op, p); err != nil {
		return nil, err
	}
	return op, nil
}

func validateDiscoveryEndpoints(op *gooidc.Provider, p *providerRecord) error {
	var metadata struct {
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		JWKSURI               string `json:"jwks_uri"`
		UserInfoEndpoint      string `json:"userinfo_endpoint"`
		DeviceAuthURL         string `json:"device_authorization_endpoint"`
	}
	if err := op.Claims(&metadata); err != nil {
		return errs.New(http.StatusBadGateway, "oidc_discovery_invalid", "无法读取 OIDC 发现端点").Wrap(err)
	}
	endpoints := map[string]string{
		"authorization_endpoint":        metadata.AuthorizationEndpoint,
		"token_endpoint":                metadata.TokenEndpoint,
		"jwks_uri":                      metadata.JWKSURI,
		"userinfo_endpoint":             metadata.UserInfoEndpoint,
		"device_authorization_endpoint": metadata.DeviceAuthURL,
	}
	for field, raw := range endpoints {
		required := field != "userinfo_endpoint" && field != "device_authorization_endpoint"
		if raw == "" {
			if required {
				return errs.New(http.StatusBadGateway, "oidc_discovery_invalid", "OIDC 提供方未公布 %s", field)
			}
			continue
		}
		if err := validateHTTPURL(raw, field, false, "", p.AllowInsecureHTTP); err != nil {
			return errs.New(http.StatusBadGateway, "oidc_discovery_invalid", "OIDC 发现端点无效：%s", field).Wrap(err)
		}
	}
	return nil
}

func (m *Module) oauthConfig(
	op *gooidc.Provider, p *providerRecord, secret, redirectURL string, scopes []string,
) (oauth2.Config, error) {
	endpoint := op.Endpoint()
	endpoint.AuthURL = providerEndpointURL(endpoint.AuthURL, p)
	endpoint.TokenURL = providerEndpointURL(endpoint.TokenURL, p)
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	if endpoint.AuthURL == "" || endpoint.TokenURL == "" {
		return oauth2.Config{}, errs.New(http.StatusBadGateway, "oidc_discovery_invalid", "OIDC 授权或令牌端点无效")
	}
	return oauth2.Config{
		ClientID: p.ClientID, ClientSecret: secret, RedirectURL: redirectURL,
		Endpoint: endpoint, Scopes: scopes,
	}, nil
}

func (m *Module) callbackURL(r *http.Request, p *providerRecord) (string, error) {
	if strings.TrimSpace(p.RedirectURL) != "" {
		if err := validateHTTPURL(p.RedirectURL, "redirect_url", true, p.Name, p.AllowInsecureHTTP); err != nil {
			return "", err
		}
		return p.RedirectURL, nil
	}
	base, err := m.baseURL(r)
	if err != nil {
		return "", err
	}
	return base + "/api/v1/auth/oidc/" + p.Name + "/callback", nil
}

func (m *Module) logoutCallbackURL(r *http.Request) (string, error) {
	base, err := m.baseURL(r)
	if err != nil {
		return "", err
	}
	return base + "/api/v1/auth/oidc/logout/callback", nil
}

func (m *Module) baseURL(r *http.Request) (string, error) {
	if configured := strings.TrimSpace(m.app.Cfg.Server.HTTP.BaseURL); configured != "" {
		configured = strings.TrimRight(configured, "/")
		if err := validateHTTPURL(configured, "server.http.base_url", false, "", false); err != nil {
			return "", err
		}
		return configured, nil
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" || strings.ContainsAny(host, "\r\n/@") {
		return "", errs.BadRequest("请求 Host 无效，请配置 server.http.base_url")
	}
	return scheme + "://" + host, nil
}

func (m *Module) endSessionEndpoint(ctx context.Context, p *providerRecord) (string, error) {
	if p.EndSessionEndpoint != "" {
		if err := validateHTTPURL(p.EndSessionEndpoint, "end_session_endpoint", false, "", p.AllowInsecureHTTP); err != nil {
			return "", err
		}
		return p.EndSessionEndpoint, nil
	}
	op, err := m.discover(ctx, p)
	if err != nil {
		return "", errs.New(http.StatusBadGateway, "oidc_discovery_failed", "无法连接 OIDC 提供方").Wrap(err)
	}
	var metadata struct {
		EndSessionEndpoint string `json:"end_session_endpoint"`
	}
	if err := op.Claims(&metadata); err != nil {
		return "", errs.New(http.StatusBadGateway, "oidc_logout_invalid", "无法读取 OIDC 退出端点").Wrap(err)
	}
	if metadata.EndSessionEndpoint == "" {
		return "", errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "OIDC 提供方未公布 end_session_endpoint")
	}
	if err := validateHTTPURL(metadata.EndSessionEndpoint, "end_session_endpoint", false, "", p.AllowInsecureHTTP); err != nil {
		return "", err
	}
	issuerURL, err := url.Parse(p.Issuer)
	if err != nil {
		return "", errs.Internal(err)
	}
	endURL, err := url.Parse(metadata.EndSessionEndpoint)
	if err != nil || !strings.EqualFold(issuerURL.Host, endURL.Host) {
		return "", errs.Forbidden("OIDC 退出端点与 issuer 主机不一致，请显式配置 end_session_endpoint")
	}
	return metadata.EndSessionEndpoint, nil
}

func providerEndpointURL(raw string, p *providerRecord) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" {
		return ""
	}
	if err := validateHTTPURL(raw, "oidc_discovery_endpoint", false, "", p.AllowInsecureHTTP); err != nil {
		return ""
	}
	return raw
}

func (m *Module) rememberSession(ctx context.Context, p *providerRecord, result *auth.LoginResult, rawIDToken string) error {
	if result == nil || result.SessionID == "" {
		return errors.New("OIDC 会话信息不完整")
	}
	enc, err := m.app.Settings.Encrypt([]byte(rawIDToken))
	if err != nil {
		return err
	}
	row := oidcSession{
		SessionID: result.SessionID, ProviderName: p.Name, UserID: result.User.ID,
		IDTokenEnc: enc, ExpiresAt: result.ExpiresAt, CreatedAt: time.Now().UTC(),
	}
	return m.db(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "session_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"provider_name", "user_id", "id_token_enc", "expires_at"}),
	}).Create(&row).Error
}

func (m *Module) sessionHint(ctx context.Context, sessionID string) (string, error) {
	if sessionID == "" {
		return "", nil
	}
	var row oidcSession
	err := m.db(ctx).Where("session_id = ? AND expires_at > ?", sessionID, time.Now().UTC()).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	plain, err := m.app.Settings.Decrypt(row.IDTokenEnc)
	if err != nil {
		return "", errors.New("OIDC 会话 ID Token 解密失败: " + err.Error())
	}
	return string(plain), nil
}

func validateIDToken(idToken *gooidc.IDToken, accessToken, expectedNonce string, p *providerRecord, now time.Time) (map[string]any, error) {
	if idToken == nil || strings.TrimSpace(idToken.Subject) == "" {
		return nil, errs.Unauthorized("OIDC ID Token 缺少 subject")
	}
	if !constantTimeEqual(idToken.Nonce, expectedNonce) {
		return nil, errs.Unauthorized("OIDC nonce 校验失败")
	}
	if idToken.AccessTokenHash != "" {
		if err := idToken.VerifyAccessToken(accessToken); err != nil {
			return nil, errs.Unauthorized("OIDC access token 与 ID Token 不匹配").Wrap(err)
		}
	}
	claims := map[string]any{}
	if err := idToken.Claims(&claims); err != nil {
		return nil, errs.Unauthorized("OIDC 声明解析失败").Wrap(err)
	}
	if len(idToken.Audience) > 1 {
		azp, ok := claims["azp"].(string)
		if !ok || !constantTimeEqual(azp, p.ClientID) {
			return nil, errs.Unauthorized("OIDC azp 校验失败")
		}
	}
	if p.MaxAge > 0 {
		raw, ok := claims["auth_time"]
		if !ok {
			return nil, errs.Unauthorized("OIDC 提供方未返回 auth_time，无法满足 max_age")
		}
		authUnix, err := int64Value(raw)
		if err != nil {
			return nil, errs.Unauthorized("OIDC auth_time 格式无效")
		}
		authTime := time.Unix(authUnix, 0).UTC()
		if authTime.After(now.Add(time.Minute)) || now.Sub(authTime) > time.Duration(p.MaxAge)*time.Second+time.Minute {
			return nil, errs.Unauthorized("OIDC 登录认证时间超过 max_age")
		}
	}
	return claims, nil
}

func (m *Module) externalIdentity(ctx context.Context, p *providerRecord, idToken *gooidc.IDToken, claims map[string]any) (auth.ExternalIdentity, error) {
	subject := strings.TrimSpace(idToken.Subject)
	if subject == "" || len(subject) > 512 {
		return auth.ExternalIdentity{}, errs.Unauthorized("OIDC subject 无效")
	}
	externalID := p.Name + "|" + subject
	existing, err := m.app.Store.GetUserByExternalID(ctx, store.SourceOIDC, externalID)
	if err != nil && !errs.IsCode(err, errs.CodeNotFound) {
		return auth.ExternalIdentity{}, err
	}
	email, hasEmail, err := claimScalarString(claims, p.EmailClaim)
	if err != nil {
		return auth.ExternalIdentity{}, errs.Unauthorized("OIDC email 声明格式无效")
	}
	email, err = normalizeEmail(email)
	if err != nil {
		return auth.ExternalIdentity{}, err
	}
	verified, verifiedPresent, err := claimBool(claims, p.EmailVerifiedClaim)
	if err != nil {
		return auth.ExternalIdentity{}, errs.Unauthorized("OIDC email_verified 声明格式无效")
	}
	if p.RequireEmailVerified && (!hasEmail || email == "" || !verifiedPresent || !verified) {
		return auth.ExternalIdentity{}, errs.Forbidden("OIDC 邮箱缺失或未验证")
	}
	username, hasUsername, err := claimScalarString(claims, p.UsernameClaim)
	if err != nil {
		return auth.ExternalIdentity{}, errs.Unauthorized("OIDC username 声明格式无效")
	}
	if !hasUsername || strings.TrimSpace(username) == "" {
		username = p.Name + "-" + subjectUsername(subject)
	}
	username = strings.TrimSpace(username)
	if err := auth.ValidateUsername(username); err != nil {
		return auth.ExternalIdentity{}, errs.Forbidden("OIDC username 声明不合法")
	}
	displayName := strings.TrimSpace(claimString(claims, p.DisplayNameClaim))
	if len(displayName) > 255 {
		displayName = displayName[:255]
	}

	uid, hasUID, err := claimOptionalInt64(claims, p.UIDClaim)
	if err != nil || (hasUID && (uid <= 0 || uid > math.MaxInt32)) {
		return auth.ExternalIdentity{}, errs.Forbidden("OIDC uid 声明无效")
	}
	gid, hasGID, err := claimOptionalInt64(claims, p.GIDClaim)
	if err != nil || (hasGID && (gid <= 0 || gid > math.MaxInt32)) {
		return auth.ExternalIdentity{}, errs.Forbidden("OIDC gid 声明无效")
	}
	quota, hasQuota, err := claimOptionalInt64(claims, p.QuotaClaim)
	if err != nil || (hasQuota && quota < 0) {
		return auth.ExternalIdentity{}, errs.Forbidden("OIDC quota 声明无效")
	}
	if err := m.checkUserCollisions(ctx, username, email, existing, hasEmail, hasUID, uid, hasGID, gid); err != nil {
		return auth.ExternalIdentity{}, err
	}

	adminRequested := false
	if p.RoleClaim != "" {
		roles, present, err := claimStringList(claims, p.RoleClaim)
		if err != nil {
			return auth.ExternalIdentity{}, errs.Unauthorized("OIDC role 声明格式无效")
		}
		if present {
			adminValues, err := decodeStrings(p.AdminRoleValuesJSON)
			if err != nil {
				return auth.ExternalIdentity{}, errs.Internal(err)
			}
			if len(adminValues) == 0 {
				adminValues = []string{"admin", "administrator", "superadmin"}
			}
			for _, role := range roles {
				if stringInFold(adminValues, role) {
					adminRequested = true
					break
				}
			}
		}
	}
	role := ""
	if adminRequested {
		if !p.AllowAdminRole {
			return auth.ExternalIdentity{}, errs.Forbidden("OIDC 返回管理员角色，但提供方未允许角色映射")
		}
		if !verifiedPresent || !verified {
			return auth.ExternalIdentity{}, errs.Forbidden("管理员角色映射要求已验证邮箱")
		}
		if existing == nil {
			role = store.RoleAdmin
		}
	}

	groupsRaw, groupsPresent, err := claimStringList(claims, p.GroupsClaim)
	if err != nil {
		return auth.ExternalIdentity{}, errs.Unauthorized("OIDC groups 声明格式无效")
	}
	var groups []string
	var groupDisplayNames map[string]string
	if groupsPresent {
		groups, groupDisplayNames, err = m.mapGroups(ctx, p, groupsRaw, claimGroupDisplayNames(claims))
		if err != nil {
			return auth.ExternalIdentity{}, err
		}
	}
	if existing == nil && !p.AutoCreate {
		return auth.ExternalIdentity{}, errs.Forbidden("OIDC 账号不存在且未开启 JIT 开户")
	}

	ext := auth.ExternalIdentity{
		Source: store.SourceOIDC, Provider: p.Name, Subject: subject,
		Username: username, Email: email, DisplayName: displayName, Role: role,
		Groups: groups, GroupDisplayNames: groupDisplayNames, CreateGroups: p.CreateGroups, AllowCreate: p.AutoCreate,
		LinkByUsername: false,
	}
	if hasUID {
		value := int(uid)
		ext.UID = &value
	}
	if hasGID {
		value := int(gid)
		ext.GID = &value
	}
	if hasQuota {
		value := quota
		ext.QuotaBytes = &value
	}
	return ext, nil
}

func (m *Module) checkUserCollisions(
	ctx context.Context,
	username, email string,
	existing *store.User,
	hasEmail, hasUID bool,
	uid int64,
	hasGID bool,
	gid int64,
) error {
	existingID := uint(0)
	if existing != nil {
		existingID = existing.ID
	}
	if existing == nil {
		var row store.User
		err := m.db(ctx).Where("lower(username) = lower(?)", username).First(&row).Error
		if err == nil {
			return errs.Conflict("OIDC 用户名与现有账号冲突，已拒绝自动关联")
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if hasEmail && email != "" {
		var row store.User
		err := m.db(ctx).Where("id <> ? AND lower(email) = ?", existingID, email).First(&row).Error
		if err == nil {
			return errs.Conflict("OIDC 邮箱与现有账号冲突，已拒绝自动关联")
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if hasUID {
		var row store.User
		err := m.db(ctx).Where("id <> ? AND uid = ?", existingID, uid).First(&row).Error
		if err == nil {
			return errs.Conflict("OIDC uid 与现有账号冲突")
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if hasGID {
		var group store.Group
		err := m.db(ctx).Where("gid = ? AND source <> ?", gid, store.SourceOIDC).First(&group).Error
		if err == nil {
			return errs.Conflict("OIDC gid 与本地组冲突")
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	return nil
}

// GroupDisplayNamesClaim 身份源下发组显示名称的声明：{"外部组名": "显示名称"}。
const GroupDisplayNamesClaim = "group_display_names"

// claimGroupDisplayNames 读取组显示名称声明；缺失或格式不符时返回空，忽略非字符串与超长值。
func claimGroupDisplayNames(claims map[string]any) map[string]string {
	raw, ok := claims[GroupDisplayNamesClaim].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		name, ok := v.(string)
		name = strings.TrimSpace(name)
		if !ok || name == "" || len(name) > 255 {
			continue
		}
		out[strings.TrimSpace(k)] = name
	}
	return out
}

func (m *Module) mapGroups(ctx context.Context, p *providerRecord, raw []string, displays map[string]string) ([]string, map[string]string, error) {
	mappings, err := decodeMap(p.GroupMappingsJSON)
	if err != nil {
		return nil, nil, errs.Internal(err)
	}
	out := make([]string, 0, len(raw))
	outDisplays := map[string]string{}
	seen := map[string]bool{}
	for _, external := range raw {
		external = strings.TrimSpace(external)
		if external == "" || !providerAllowsGroup(p, external) {
			continue
		}
		local := external
		if mapped, ok := mappings[external]; ok {
			local = mapped
		}
		local = strings.ToLower(strings.TrimSpace(local))
		if local == "" {
			return nil, nil, errs.Forbidden("OIDC 组声明映射为空")
		}
		name := p.GroupPrefix + local
		if err := auth.ValidateGroupName(name); err != nil {
			return nil, nil, errs.Forbidden("OIDC 组声明 %q 映射后名称不合法", external)
		}
		var group store.Group
		err := m.db(ctx).Where("name = ?", name).First(&group).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if !p.CreateGroups {
				return nil, nil, errs.Forbidden("OIDC 组 %s 不存在且未开启自动创建", name)
			}
		} else if err != nil {
			return nil, nil, err
		} else if group.Source != store.SourceOIDC {
			return nil, nil, errs.Forbidden("OIDC 组 %s 与本地组冲突", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		if dn := displays[external]; dn != "" {
			outDisplays[name] = dn
		}
	}
	return out, outDisplays, nil
}

func validateIDTokenSubject(idToken *gooidc.IDToken, claims map[string]any) error {
	if idToken == nil || strings.TrimSpace(idToken.Subject) == "" {
		return errs.Unauthorized("OIDC subject 缺失")
	}
	if raw, ok := claims["sub"].(string); ok && raw != "" && raw != idToken.Subject {
		return errs.Unauthorized("OIDC subject 不一致")
	}
	return nil
}

func lookupClaim(claims map[string]any, claimPath string) (any, bool) {
	if claimPath == "" {
		return nil, false
	}
	if value, ok := claims[claimPath]; ok {
		return value, true
	}
	var current any = claims
	for _, part := range strings.Split(claimPath, ".") {
		obj, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func claimString(claims map[string]any, claimPath string) string {
	value, ok := lookupClaim(claims, claimPath)
	if !ok {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}

func claimScalarString(claims map[string]any, claimPath string) (string, bool, error) {
	value, ok := lookupClaim(claims, claimPath)
	if !ok || value == nil {
		return "", false, nil
	}
	switch v := value.(type) {
	case string:
		return v, true, nil
	case json.Number:
		return v.String(), true, nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true, nil
	default:
		return "", true, errors.New("claim is not scalar")
	}
}

func claimStringList(claims map[string]any, claimPath string) ([]string, bool, error) {
	value, ok := lookupClaim(claims, claimPath)
	if !ok || value == nil {
		return nil, false, nil
	}
	switch v := value.(type) {
	case string:
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out, true, nil
	case []string:
		return append([]string{}, v...), true, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			text, ok := item.(string)
			if !ok {
				return nil, true, errors.New("claim list contains non-string")
			}
			if text = strings.TrimSpace(text); text != "" {
				out = append(out, text)
			}
		}
		return out, true, nil
	default:
		return nil, true, errors.New("claim is not a list")
	}
}

func claimBool(claims map[string]any, claimPath string) (bool, bool, error) {
	value, ok := lookupClaim(claims, claimPath)
	if !ok || value == nil {
		return false, false, nil
	}
	switch v := value.(type) {
	case bool:
		return v, true, nil
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		return parsed, true, err
	case float64:
		if v == 1 {
			return true, true, nil
		}
		if v == 0 {
			return false, true, nil
		}
		return false, true, errors.New("invalid boolean number")
	default:
		return false, true, errors.New("claim is not boolean")
	}
}

func claimOptionalInt64(claims map[string]any, claimPath string) (int64, bool, error) {
	if claimPath == "" {
		return 0, false, nil
	}
	value, ok := lookupClaim(claims, claimPath)
	if !ok || value == nil || value == "" {
		return 0, false, nil
	}
	n, err := int64Value(value)
	return n, true, err
}

func int64Value(value any) (int64, error) {
	switch v := value.(type) {
	case int:
		return int64(v), nil
	case int64:
		return v, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 0 || v > float64(math.MaxInt64-1024) {
			return 0, errors.New("invalid number")
		}
		return int64(v), nil
	case json.Number:
		return strconv.ParseInt(v.String(), 10, 64)
	case string:
		return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	default:
		return 0, errors.New("invalid number type")
	}
}

func normalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" {
		return "", nil
	}
	if len(email) > 255 || strings.ContainsAny(email, "\r\n\t ") {
		return "", errs.Forbidden("OIDC 邮箱格式无效")
	}
	address, err := netmail.ParseAddress(email)
	if err != nil || !strings.EqualFold(address.Address, email) {
		return "", errs.Forbidden("OIDC 邮箱格式无效")
	}
	return email, nil
}

func subjectUsername(subject string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(subject) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		out = "user"
	}
	if out[0] < 'a' || out[0] > 'z' {
		out = "u" + out
	}
	if len(out) > 96 {
		out = out[:96]
	}
	return out
}

func stringInFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

func randomToken(bytesCount int) (string, error) {
	buf := make([]byte, bytesCount)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func constantTimeEqual(left, right string) bool {
	if len(left) != len(right) || len(left) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}

func shortText(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > maxProviderError {
		return value[:maxProviderError]
	}
	return value
}

func safeNext(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maxReturnPathSize || strings.ContainsAny(value, "\r\n\\") {
		return "/"
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Scheme != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") {
		return "/"
	}
	parsed.Path = path.Clean(parsed.Path)
	if parsed.Path == "." || !strings.HasPrefix(parsed.Path, "/") {
		return "/"
	}
	return parsed.RequestURI()
}

func setShortCookie(w http.ResponseWriter, r *http.Request, name, value, cookiePath string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: cookiePath, Expires: expires,
		MaxAge: int(time.Until(expires).Seconds()), HttpOnly: true,
		Secure: requestIsHTTPS(r), SameSite: http.SameSiteLaxMode,
	})
}

func clearShortCookie(w http.ResponseWriter, r *http.Request, name, cookiePath string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: cookiePath, Expires: time.Unix(0, 0), MaxAge: -1,
		HttpOnly: true, Secure: requestIsHTTPS(r), SameSite: http.SameSiteLaxMode,
	})
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
