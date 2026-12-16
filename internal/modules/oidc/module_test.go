package oidc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	stdjson "encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	oidcClientID     = "demo-client"
	oidcClientSecret = "oidc-test-secret"
	oidcPassword     = "Password123!"
)

type fakeOIDC struct {
	t          *testing.T
	server     *httptest.Server
	key        *rsa.PrivateKey
	mu         sync.Mutex
	claims     map[string]any
	nonce      string
	challenge  string
	redirect   string
	state      string
	code       string
	authParams url.Values
}

func newFakeOIDC(t *testing.T) *fakeOIDC {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOIDC{t: t, key: key, claims: map[string]any{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeOIDC) setClaims(claims map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = claims
}

func (f *fakeOIDC) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		w.Header().Set("Content-Type", "application/json")
		_ = stdjson.NewEncoder(w).Encode(map[string]any{
			"issuer": f.server.URL, "authorization_endpoint": f.server.URL + "/authorize",
			"token_endpoint": f.server.URL + "/token", "jwks_uri": f.server.URL + "/jwks",
			"end_session_endpoint":                  f.server.URL + "/logout",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/authorize":
		f.handleAuthorize(w, r)
	case "/token":
		f.handleToken(w, r)
	case "/jwks":
		public := f.key.PublicKey
		n := base64.RawURLEncoding.EncodeToString(public.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes())
		w.Header().Set("Content-Type", "application/json")
		_ = stdjson.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256", "n": n, "e": e,
		}}})
	case "/logout":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeOIDC) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != oidcClientID || q.Get("response_type") != "code" ||
		q.Get("state") == "" || q.Get("nonce") == "" || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.nonce = q.Get("nonce")
	f.challenge = q.Get("code_challenge")
	f.redirect = q.Get("redirect_uri")
	f.state = q.Get("state")
	f.code = "code-" + randomTestToken()
	f.authParams = cloneValues(q)
	code := f.code
	f.mu.Unlock()
	target, err := url.Parse(f.redirect)
	if err != nil {
		http.Error(w, "invalid redirect", http.StatusBadRequest)
		return
	}
	query := target.Query()
	query.Set("code", code)
	query.Set("state", f.state)
	target.RawQuery = query.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (f *fakeOIDC) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	code, challenge, nonce := f.code, f.challenge, f.nonce
	claims := cloneMap(f.claims)
	f.mu.Unlock()
	if r.Form.Get("grant_type") != "authorization_code" ||
		r.Form.Get("code") != code || r.Form.Get("client_id") != oidcClientID ||
		r.Form.Get("redirect_uri") == "" ||
		pkceChallenge(r.Form.Get("code_verifier")) != challenge {
		http.Error(w, "invalid token request", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	claims["iss"] = f.server.URL
	claims["aud"] = oidcClientID
	claims["nonce"] = nonce
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(5 * time.Minute).Unix()
	claims["auth_time"] = now.Unix()
	if _, ok := claims["sub"]; !ok {
		claims["sub"] = "subject-default"
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
	token.Header["kid"] = "test-key"
	signed, err := token.SignedString(f.key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = stdjson.NewEncoder(w).Encode(map[string]any{
		"access_token": "access-token", "token_type": "Bearer",
		"expires_in": 3600, "id_token": signed,
	})
}

func cloneValues(values url.Values) url.Values {
	out := url.Values{}
	for key, items := range values {
		out[key] = append([]string(nil), items...)
	}
	return out
}

func cloneMap(values map[string]any) map[string]any {
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func randomTestToken() string {
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

func createOIDCUser(t *testing.T, app *core.App, username, role, email string) *store.User {
	t.Helper()
	u := &store.User{
		Username: username, Email: email, Role: role, Status: store.StatusActive,
		Source: store.SourceLocal, Permissions: "*",
	}
	if err := app.Auth.CreateLocalUser(context.Background(), u, oidcPassword); err != nil {
		t.Fatal(err)
	}
	got, err := app.Store.GetUserByUsername(context.Background(), username)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func oidcLogin(t *testing.T, app *core.App, username string) *auth.LoginResult {
	t.Helper()
	res, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: username, Password: oidcPassword, IP: "192.0.2.30",
		Protocol: vfs.ProtoHTTP, Method: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func oidcRequest(t *testing.T, app *core.App, method, target, token string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var payload []byte
	if body != nil {
		var buf bytes.Buffer
		if err := stdjson.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
		payload = buf.Bytes()
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(payload))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	app.Router.ServeHTTP(rr, req)
	return rr
}

func providerBody(f *fakeOIDC, name string) map[string]any {
	return map[string]any{
		"name": name, "display_name": "Demo SSO", "issuer": f.server.URL,
		"client_id": oidcClientID, "client_secret": oidcClientSecret,
		"scopes":  []string{"openid", "profile", "email", "groups"},
		"enabled": true, "auto_create": true, "create_groups": true,
		"require_email_verified": true,
		"allow_insecure_http":    true,
		"username_claim":         "preferred_username", "email_claim": "email",
		"email_verified_claim": "email_verified", "display_name_claim": "name",
		"uid_claim": "uid", "gid_claim": "gid", "groups_claim": "groups",
		"role_claim": "roles", "quota_claim": "quota_bytes",
		"admin_role_values": []string{}, "allowed_groups": []string{"staff"},
		"group_mappings": map[string]string{},
		"prompt":         "login", "max_age": 300,
	}
}

func startOIDCFlow(t *testing.T, app *core.App, f *fakeOIDC) (*authFlow, *http.Cookie, string) {
	t.Helper()
	provider := "demo"
	if value := t.Name(); strings.HasPrefix(value, "TestOIDCInsecureHTTPPolicyPerProvider") {
		provider = "loopback-http"
	}
	login := oidcRequest(t, app, http.MethodGet,
		"http://files.example.test/api/v1/auth/oidc/"+provider+"/login?next=/files", "", nil, nil)
	if login.Code != http.StatusFound {
		t.Fatalf("login status=%d body=%s", login.Code, login.Body.String())
	}
	authURL := login.Header().Get("Location")
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	state := parsed.Query().Get("state")
	var flow authFlow
	if err := app.DB.Where("state = ?", state).First(&flow).Error; err != nil {
		t.Fatal(err)
	}
	verifier, err := app.Settings.Decrypt(flow.VerifierEnc)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Query().Get("nonce")) == 0 || parsed.Query().Get("nonce") != flow.Nonce ||
		parsed.Query().Get("code_challenge_method") != "S256" ||
		pkceChallenge(string(verifier)) != parsed.Query().Get("code_challenge") {
		t.Fatal("nonce or PKCE parameters are invalid")
	}
	if parsed.Query().Get("prompt") != "login" || parsed.Query().Get("max_age") != "300" {
		t.Fatal("prompt/max_age missing from authorization request")
	}
	client := f.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	authReq, err := http.NewRequest(http.MethodGet, authURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	authResp, err := client.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	defer authResp.Body.Close()
	callbackURL := authResp.Header.Get("Location")
	if callbackURL == "" {
		t.Fatalf("authorization endpoint did not redirect: %d", authResp.StatusCode)
	}
	var flowCookie *http.Cookie
	for _, c := range login.Result().Cookies() {
		if c.Name == flowCookieName {
			flowCookie = c
		}
	}
	if flowCookie == nil {
		t.Fatal("login flow cookie missing")
	}
	return &flow, flowCookie, callbackURL
}

func runOIDCCallback(t *testing.T, app *core.App, f *fakeOIDC, claims map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	f.setClaims(claims)
	_, cookie, callbackURL := startOIDCFlow(t, app, f)
	return oidcRequest(t, app, http.MethodGet, callbackURL, "", nil, cookie)
}

func TestOIDCProviderCRUDSecretAndPermissions(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.Server.HTTP.BaseURL = "https://files.example.test"
	f := newFakeOIDC(t)
	mod := New().(*Module)
	if mod.Name() != "oidc" {
		t.Fatalf("unexpected module name: %s", mod.Name())
	}
	if err := mod.Init(app); err != nil {
		t.Fatal(err)
	}
	admin := createOIDCUser(t, app, "admin", store.RoleAdmin, "admin1@example.test")
	member := createOIDCUser(t, app, "member", store.RoleUser, "member1@example.test")
	adminToken := oidcLogin(t, app, admin.Username).Token
	memberToken := oidcLogin(t, app, member.Username).Token

	forbidden := oidcRequest(t, app, http.MethodGet, "/api/v1/admin/oidc/providers", memberToken, nil, nil)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("member must not list providers: %d", forbidden.Code)
	}
	created := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, providerBody(f, "demo"), nil)
	if created.Code != http.StatusCreated {
		t.Fatalf("create provider status=%d body=%s", created.Code, created.Body.String())
	}
	var view providerView
	if err := stdjson.Unmarshal(created.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Enabled || !view.ClientSecretSet || view.LoginURL != "/api/v1/auth/oidc/demo/login" {
		t.Fatalf("unexpected provider view: %+v", view)
	}
	var stored providerRecord
	if err := app.DB.First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored.ClientSecretEnc, "enc:v1:") || strings.Contains(stored.ClientSecretEnc, oidcClientSecret) {
		t.Fatal("client secret was not encrypted at rest")
	}
	list := oidcRequest(t, app, http.MethodGet, "/api/v1/admin/oidc/providers", adminToken, nil, nil)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), oidcClientSecret) {
		t.Fatalf("provider list leaked secret or failed: %d %s", list.Code, list.Body.String())
	}
	if len(app.Auth.Providers()) == 0 || app.Auth.Providers()[0].ID != "demo" {
		t.Fatal("enabled provider was not registered with auth")
	}
	if app.Features()["oidc"] != true {
		t.Fatal("oidc feature should be enabled when a provider is enabled")
	}

	update := oidcRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/admin/oidc/providers/%d", view.ID), adminToken,
		map[string]any{"display_name": "Updated SSO", "clear_client_secret": true}, nil)
	if update.Code != http.StatusOK {
		t.Fatalf("update provider failed: %d %s", update.Code, update.Body.String())
	}
	updatedView := providerView{}
	if err := stdjson.Unmarshal(update.Body.Bytes(), &updatedView); err != nil {
		t.Fatal(err)
	}
	if updatedView.DisplayName != "Updated SSO" || updatedView.ClientSecretSet {
		t.Fatalf("secret was not hidden/cleared: %+v", updatedView)
	}
	deleted := oidcRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/admin/oidc/providers/%d", view.ID), adminToken, nil, nil)
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("delete provider failed: %d", deleted.Code)
	}
	if app.Features()["oidc"] != false || len(app.Auth.Providers()) != 0 {
		t.Fatal("provider deletion did not unregister the provider")
	}
}

func TestOIDCFlowPKCEMappingAndReplay(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.Server.HTTP.BaseURL = "https://files.example.test"
	f := newFakeOIDC(t)
	mod := New().(*Module)
	if err := mod.Init(app); err != nil {
		t.Fatal(err)
	}
	admin := createOIDCUser(t, app, "admin", store.RoleAdmin, "admin2@example.test")
	adminToken := oidcLogin(t, app, admin.Username).Token
	created := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, providerBody(f, "demo"), nil)
	if created.Code != http.StatusCreated {
		t.Fatalf("create provider: %d %s", created.Code, created.Body.String())
	}
	claims := map[string]any{
		"sub": "subject-1", "preferred_username": "alice", "email": "alice@example.test",
		"email_verified": true, "name": "Alice Example", "uid": float64(10001),
		"gid": float64(20001), "groups": []any{"staff"}, "roles": []any{"user"},
		"quota_bytes":         float64(123456),
		"group_display_names": map[string]any{"staff": "示例用户组", "other": "未授权组"},
	}
	f.setClaims(claims)
	_, flowCookie, callbackURL := startOIDCFlow(t, app, f)
	callback := oidcRequest(t, app, http.MethodGet, callbackURL, "", nil, flowCookie)
	if callback.Code != http.StatusFound || callback.Header().Get("Location") != "/files" {
		t.Fatalf("callback failed: %d location=%s body=%s", callback.Code, callback.Header().Get("Location"), callback.Body.String())
	}
	user, err := app.Store.GetUserByExternalID(context.Background(), store.SourceOIDC, "demo|subject-1")
	if err != nil {
		t.Fatal(err)
	}
	if user.Role != store.RoleUser || user.UID != 10001 || user.GID != 20001 || user.QuotaBytes != 123456 ||
		user.Email != "alice@example.test" || user.DisplayName != "Alice Example" {
		t.Fatalf("claim mapping failed: %+v", user)
	}
	memberships, err := app.Store.UserMemberships(context.Background(), user.ID)
	if err != nil || len(memberships) != 1 || memberships[0].Name != "oidc-demo-staff" {
		t.Fatalf("group mapping failed: %+v err=%v", memberships, err)
	}
	var group store.Group
	if err := app.DB.Where("name = ?", "oidc-demo-staff").First(&group).Error; err != nil || group.Source != store.SourceOIDC || group.DisplayName != "示例用户组" {
		t.Fatalf("OIDC group source/display name invalid: %+v err=%v", group, err)
	}
	var hint oidcSession
	if err := app.DB.First(&hint).Error; err != nil || !strings.HasPrefix(hint.IDTokenEnc, "enc:v1:") {
		t.Fatalf("ID token hint was not encrypted: %+v err=%v", hint, err)
	}
	sessionCookie := findCookie(callback.Result().Cookies(), app.Auth.Options().CookieName)
	if sessionCookie == nil || sessionCookie.Value == "" {
		t.Fatal("session cookie missing")
	}
	logout := oidcRequest(t, app, http.MethodPost, "/api/v1/auth/oidc/demo/logout", sessionCookie.Value, nil, nil)
	if logout.Code != http.StatusFound {
		t.Fatalf("logout failed: %d %s", logout.Code, logout.Body.String())
	}
	logoutTarget, err := url.Parse(logout.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if logoutTarget.Query().Get("id_token_hint") == "" || logoutTarget.Query().Get("state") == "" ||
		logoutTarget.Query().Get("post_logout_redirect_uri") != "https://files.example.test/api/v1/auth/oidc/logout/callback" {
		t.Fatalf("RP-initiated logout parameters invalid: %s", logoutTarget.String())
	}
	logoutCookie := findCookie(logout.Result().Cookies(), logoutCookieName)
	if logoutCookie == nil {
		t.Fatal("logout state cookie missing")
	}
	logoutCallback := oidcRequest(t, app, http.MethodGet,
		"https://files.example.test/api/v1/auth/oidc/logout/callback?state="+url.QueryEscape(logoutTarget.Query().Get("state")),
		"", nil, logoutCookie)
	if logoutCallback.Code != http.StatusFound || logoutCallback.Header().Get("Location") != "/" {
		t.Fatalf("logout callback failed: %d %s", logoutCallback.Code, logoutCallback.Body.String())
	}
	replay := oidcRequest(t, app, http.MethodGet, callbackURL, "", nil, flowCookie)
	if replay.Code != http.StatusUnauthorized {
		t.Fatalf("replayed callback must fail, got %d", replay.Code)
	}

	_, _, stateTestCallbackURL := startOIDCFlow(t, app, f)
	second := oidcRequest(t, app, http.MethodGet, stateTestCallbackURL, "", nil, nil)
	if second.Code != http.StatusUnauthorized {
		t.Fatalf("callback without state cookie must fail, got %d", second.Code)
	}
}

func TestOIDCRejectsIdentityCollisionsAndRoleEscalation(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.Server.HTTP.BaseURL = "https://files.example.test"
	f := newFakeOIDC(t)
	mod := New().(*Module)
	if err := mod.Init(app); err != nil {
		t.Fatal(err)
	}
	admin := createOIDCUser(t, app, "admin", store.RoleAdmin, "admin3@example.test")
	createOIDCUser(t, app, "taken", store.RoleUser, "taken1@example.test")
	createOIDCUser(t, app, "mail-owner", store.RoleUser, "shared1@example.test")
	adminToken := oidcLogin(t, app, admin.Username).Token
	created := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, providerBody(f, "demo"), nil)
	if created.Code != http.StatusCreated {
		t.Fatalf("create provider: %d %s", created.Code, created.Body.String())
	}
	var view providerView
	if err := stdjson.Unmarshal(created.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}

	usernameCollision := runOIDCCallback(t, app, f, map[string]any{
		"sub": "collision-name", "preferred_username": "taken", "email": "name1@example.test",
		"email_verified": true, "name": "Name Collision",
	})
	if usernameCollision.Code != http.StatusConflict {
		t.Fatalf("username collision must fail closed: %d %s", usernameCollision.Code, usernameCollision.Body.String())
	}
	emailCollision := runOIDCCallback(t, app, f, map[string]any{
		"sub": "collision-email", "preferred_username": "new-oidc-user", "email": "shared1@example.test",
		"email_verified": true, "name": "Email Collision",
	})
	if emailCollision.Code != http.StatusConflict {
		t.Fatalf("email collision must fail closed: %d %s", emailCollision.Code, emailCollision.Body.String())
	}
	roleRejected := runOIDCCallback(t, app, f, map[string]any{
		"sub": "collision-role", "preferred_username": "role-attempt", "email": "role1@example.test",
		"email_verified": true, "roles": []any{"admin"}, "name": "Role Attempt",
	})
	if roleRejected.Code != http.StatusForbidden {
		t.Fatalf("unapproved admin claim must fail closed: %d %s", roleRejected.Code, roleRejected.Body.String())
	}

	baseClaims := map[string]any{
		"sub": "subject-existing", "preferred_username": "role-existing", "email": "existing1@example.test",
		"email_verified": true, "roles": []any{"user"}, "name": "Existing User",
	}
	first := runOIDCCallback(t, app, f, baseClaims)
	if first.Code != http.StatusFound {
		t.Fatalf("initial external login failed: %d %s", first.Code, first.Body.String())
	}
	update := oidcRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/admin/oidc/providers/%d", view.ID), adminToken,
		map[string]any{"allow_admin_role": true, "admin_role_values": []string{"admin"}}, nil)
	if update.Code != http.StatusOK {
		t.Fatalf("enable admin mapping: %d %s", update.Code, update.Body.String())
	}
	baseClaims["roles"] = []any{"admin"}
	upgradeAttempt := runOIDCCallback(t, app, f, baseClaims)
	if upgradeAttempt.Code != http.StatusFound {
		t.Fatalf("existing user login with safe role handling failed: %d %s", upgradeAttempt.Code, upgradeAttempt.Body.String())
	}
	existing, err := app.Store.GetUserByExternalID(context.Background(), store.SourceOIDC, "demo|subject-existing")
	if err != nil {
		t.Fatal(err)
	}
	if existing.Role != store.RoleUser {
		t.Fatalf("existing user role was escalated by OIDC claim: %s", existing.Role)
	}
	newAdmin := runOIDCCallback(t, app, f, map[string]any{
		"sub": "subject-new-admin", "preferred_username": "new-admin", "email": "newadmin1@example.test",
		"email_verified": true, "roles": []any{"admin"}, "name": "New Admin",
	})
	if newAdmin.Code != http.StatusFound {
		t.Fatalf("explicit admin mapping failed: %d %s", newAdmin.Code, newAdmin.Body.String())
	}
	createdAdmin, err := app.Store.GetUserByExternalID(context.Background(), store.SourceOIDC, "demo|subject-new-admin")
	if err != nil || createdAdmin.Role != store.RoleAdmin {
		t.Fatalf("explicit admin mapping did not create admin: %+v err=%v", createdAdmin, err)
	}
}

func TestOIDCInsecureHTTPPolicyPerProvider(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.Server.HTTP.BaseURL = "https://files.example.test"
	f := newFakeOIDC(t)
	mod := New().(*Module)
	if err := mod.Init(app); err != nil {
		t.Fatal(err)
	}
	admin := createOIDCUser(t, app, "admin", store.RoleAdmin, "admin4@example.test")
	adminToken := oidcLogin(t, app, admin.Username).Token

	body := providerBody(f, "private-http")
	body["issuer"] = "http://10.20.30.40"
	body["allow_insecure_http"] = false
	rejected := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, body, nil)
	if rejected.Code != http.StatusBadRequest {
		t.Fatalf("HTTP issuer must be rejected by default: %d %s", rejected.Code, rejected.Body.String())
	}

	body["allow_insecure_http"] = true
	created := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, body, nil)
	if created.Code != http.StatusCreated {
		t.Fatalf("private HTTP issuer with explicit flag must be accepted: %d %s", created.Code, created.Body.String())
	}
	var privateView providerView
	if err := stdjson.Unmarshal(created.Body.Bytes(), &privateView); err != nil {
		t.Fatal(err)
	}
	if !privateView.AllowInsecureHTTP {
		t.Fatal("allow_insecure_http was not returned in provider view")
	}
	var privateRecord providerRecord
	if err := app.DB.First(&privateRecord, privateView.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !privateRecord.AllowInsecureHTTP {
		t.Fatal("allow_insecure_http was not persisted")
	}

	privateProvider := &providerRecord{Name: "private-http", AllowInsecureHTTP: true}
	secureProvider := &providerRecord{Name: "secure-peer", AllowInsecureHTTP: false}
	if got := providerEndpointURL("http://10.20.30.40/token", secureProvider); got != "" {
		t.Fatalf("secure provider accepted HTTP discovery endpoint: %s", got)
	}
	if got := providerEndpointURL("http://10.20.30.40/token", privateProvider); got != "http://10.20.30.40/token" {
		t.Fatalf("private provider lost its HTTP discovery endpoint: %q", got)
	}
	if got := providerEndpointURL("https://10.20.30.40/jwks", secureProvider); got != "https://10.20.30.40/jwks" {
		t.Fatalf("HTTPS discovery rules changed: %q", got)
	}

	for field, value := range map[string]string{
		"public IP":      "http://203.0.113.10/.well-known/openid-configuration",
		"DNS hostname":   "http://authentik.example.test/.well-known/openid-configuration",
		"userinfo":       "http://user@10.20.30.40/token",
		"fragment":       "http://10.20.30.40/token#fragment",
		"non-HTTP":       "ftp://10.20.30.40/token",
		"public logout":  "http://203.0.113.10/logout",
		"invalid escape": "http://10.20.30.40/%zz/token",
	} {
		if got := providerEndpointURL(value, privateProvider); got != "" {
			t.Fatalf("%s must stay rejected with allow_insecure_http, got %q", field, got)
		}
	}

	secureBody := providerBody(f, "secure-peer")
	secureBody["issuer"] = "https://authentik.example.test"
	secureBody["allow_insecure_http"] = false
	secureCreated := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, secureBody, nil)
	if secureCreated.Code != http.StatusCreated {
		t.Fatalf("HTTPS issuer must remain accepted: %d %s", secureCreated.Code, secureCreated.Body.String())
	}

	loopbackBody := providerBody(f, "loopback-http")
	loopbackBody["issuer"] = f.server.URL
	loopbackCreated := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", adminToken, loopbackBody, nil)
	if loopbackCreated.Code != http.StatusCreated {
		t.Fatalf("loopback HTTP with flag must be accepted: %d %s", loopbackCreated.Code, loopbackCreated.Body.String())
	}
	loopbackFlow, _, callbackURL := startOIDCFlow(t, app, f)
	if loopbackFlow.ProviderName != "loopback-http" || callbackURL == "" {
		t.Fatal("loopback HTTP discovery flow failed")
	}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func TestProviderCreatePreservesFalseFlagsAndRegistrySyncsFromDB(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.Server.HTTP.BaseURL = "https://files.example.test"
	fake := newFakeOIDC(t)
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	admin := createOIDCUser(t, app, "sync-admin", store.RoleAdmin, "sync-admin@example.test")
	token := oidcLogin(t, app, admin.Username).Token
	body := providerBody(fake, "sync-provider")
	body["enabled"], body["auto_create"], body["create_groups"], body["require_email_verified"] = false, false, false, false
	response := oidcRequest(t, app, http.MethodPost, "/api/v1/admin/oidc/providers", token, body, nil)
	if response.Code != http.StatusCreated {
		t.Fatalf("创建提供方 %d %s", response.Code, response.Body.String())
	}
	var view providerView
	if err := stdjson.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Enabled || view.AutoCreate || view.CreateGroups || view.RequireEmailVerified {
		t.Fatalf("显式 false 被数据库默认值覆盖: %+v", view)
	}
	if len(app.Auth.Providers()) != 0 {
		t.Fatal("未启用的提供方出现在登录入口")
	}
	if err := app.DB.Model(&providerRecord{}).Where("id = ?", view.ID).Update("enabled", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := module.syncProviders(context.Background()); err != nil {
		t.Fatal(err)
	}
	providers := app.Auth.Providers()
	if len(providers) != 1 || providers[0].ID != "sync-provider" {
		t.Fatalf("数据库变化未同步: %+v", providers)
	}
	if err := app.DB.Model(&providerRecord{}).Where("id = ?", view.ID).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := module.syncProviders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(app.Auth.Providers()) != 0 {
		t.Fatal("已停用的提供方未从登录入口移除")
	}
}
