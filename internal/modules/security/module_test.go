package security

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type securityFixture struct {
	app         *core.App
	module      *Module
	adminToken  string
	memberToken string
}

func newSecurityFixture(t *testing.T) *securityFixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	memberUser := &store.User{Username: "member", Role: store.RoleUser}
	if err := app.Auth.CreateLocalUser(ctx, adminUser, "{{SECRET_qzpv4xaa}}"); err != nil {
		t.Fatalf("创建管理员失败: %v", err)
	}
	if err := app.Auth.CreateLocalUser(ctx, memberUser, "{{SECRET_vb5x7rbv}}"); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}
	moduleValue := New()
	module, ok := moduleValue.(*Module)
	if !ok {
		t.Fatalf("New 返回类型错误: %T", moduleValue)
	}
	if err := module.Init(app); err != nil {
		t.Fatalf("初始化安全模块失败: %v", err)
	}
	app.Public.Get("/security-probe", func(writer http.ResponseWriter, request *http.Request) {
		httpx.OK(writer, map[string]any{"ok": true})
	})
	return &securityFixture{
		app:         app,
		module:      module,
		adminToken:  loginSecurityToken(t, app, "admin", "{{SECRET_qzpv4xaa}}"),
		memberToken: loginSecurityToken(t, app, "member", "{{SECRET_vb5x7rbv}}"),
	}
}

func loginSecurityToken(t *testing.T, app *core.App, username, password string) string {
	t.Helper()
	result, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: username,
		Password: password,
		IP:       "127.0.0.1",
		Protocol: vfs.ProtoHTTP,
		Method:   "password",
	})
	if err != nil {
		t.Fatalf("登录 %s 失败: %v", username, err)
	}
	return result.Token
}

func performSecurityRequest(t *testing.T, fixture *securityFixture, method, target, token, body, remoteAddress string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, target, reader)
	request.RemoteAddr = remoteAddress
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	fixture.app.Router.ServeHTTP(response, request)
	return response
}

func assertSecurityError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("状态码 %d，期望 %d；响应 %s", response.Code, status, response.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误响应失败: %v；响应 %s", err, response.Body.String())
	}
	if body.Error.Code != code {
		t.Fatalf("错误码 %q，期望 %q；响应 %s", body.Error.Code, code, response.Body.String())
	}
}

func TestFailedLoginBanPersistsAcrossModuleReload(t *testing.T) {
	fixture := newSecurityFixture(t)
	ctx := context.Background()
	if err := fixture.app.Settings.Set(ctx, settingMaxLoginFailures, 2); err != nil {
		t.Fatalf("设置失败阈值: %v", err)
	}
	if err := fixture.app.Settings.Set(ctx, settingFailureWindow, "5m"); err != nil {
		t.Fatalf("设置失败窗口: %v", err)
	}
	if err := fixture.app.Settings.Set(ctx, settingBanDuration, "1h"); err != nil {
		t.Fatalf("设置封禁时长: %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		loginAttempt := auth.LoginAttempt{
			Username: "member",
			Password: "wrong-password",
			IP:       "198.51.100.77",
			Protocol: vfs.ProtoHTTP,
			Method:   "password",
		}
		_, err := fixture.app.Auth.Authenticate(ctx, &loginAttempt)
		if !errs.IsCode(err, errs.CodeInvalidCredentials) {
			t.Fatalf("第 %d 次失败密码结果错误: %v", attempt+1, err)
		}
	}
	loginAttempt := auth.LoginAttempt{
		Username: "member",
		Password: "{{SECRET_vb5x7rbv}}",
		IP:       "198.51.100.77",
		Protocol: vfs.ProtoHTTP,
		Method:   "password",
	}
	_, err := fixture.app.Auth.Authenticate(ctx, &loginAttempt)
	if !errs.IsCode(err, errs.CodeRateLimited) {
		t.Fatalf("达到阈值后正确密码仍可登录: %v", err)
	}
	var bans []Ban
	if err := fixture.app.DB.Where("kind = ? AND subject = ?", BanIP, "198.51.100.77").Find(&bans).Error; err != nil {
		t.Fatalf("读取持久化封禁失败: %v", err)
	}
	if len(bans) != 1 || !bans[0].active(time.Now().UTC()) {
		t.Fatalf("登录失败未持久化封禁: %+v", bans)
	}

	freshValue := New()
	fresh := freshValue.(*Module)
	fresh.app = fixture.app
	fresh.states = map[string]*failureState{}
	fresh.rateWindows = map[string]*rateWindow{}
	if err := fresh.loadBans(ctx); err != nil {
		t.Fatalf("重新加载封禁失败: %v", err)
	}
	if err := fresh.beforeLogin(ctx, &auth.LoginAttempt{
		Username: "member",
		Password: "{{SECRET_vb5x7rbv}}",
		IP:       "198.51.100.77",
		Protocol: vfs.ProtoHTTP,
	}); !errs.IsCode(err, errs.CodeRateLimited) {
		t.Fatalf("新实例未读取持久化封禁: %v", err)
	}
}

func TestIPRulesRateLimitAndSettings(t *testing.T) {
	fixture := newSecurityFixture(t)
	denyBody := `{"type":"deny","cidr":"203.0.113.0/24","note":"blocked"}`
	response := performSecurityRequest(t, fixture, http.MethodPost, "/api/v1/admin/security/ip-lists", fixture.adminToken, denyBody, "127.0.0.1:20001")
	if response.Code != http.StatusCreated {
		t.Fatalf("创建拒绝 CIDR 失败: %d %s", response.Code, response.Body.String())
	}
	assertSecurityError(t, performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "203.0.113.9:20002"), http.StatusForbidden, errs.CodeForbidden)

	loopbackAllowBody := `{"type":"allow","cidr":"127.0.0.1/32","note":"admin"}`
	response = performSecurityRequest(t, fixture, http.MethodPost, "/api/v1/admin/security/ip-lists", fixture.adminToken, loopbackAllowBody, "127.0.0.1:20002")
	if response.Code != http.StatusCreated {
		t.Fatalf("创建回环允许 CIDR 失败: %d %s", response.Code, response.Body.String())
	}
	allowBody := `{"type":"allow","cidr":"198.51.100.0/24","note":"allowed"}`
	response = performSecurityRequest(t, fixture, http.MethodPost, "/api/v1/admin/security/ip-lists", fixture.adminToken, allowBody, "127.0.0.1:20003")
	if response.Code != http.StatusCreated {
		t.Fatalf("创建允许 CIDR 失败: %d %s", response.Code, response.Body.String())
	}
	response = performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "198.51.100.9:20004")
	if response.Code != http.StatusOK {
		t.Fatalf("允许 CIDR 未放行: %d %s", response.Code, response.Body.String())
	}
	assertSecurityError(t, performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "192.0.2.9:20005"), http.StatusForbidden, errs.CodeForbidden)

	settingsBody := `{"rate_limit_requests":2,"rate_limit_window":"1m","rate_limit_enabled":true}`
	response = performSecurityRequest(t, fixture, http.MethodPut, "/api/v1/admin/security/settings", fixture.adminToken, settingsBody, "127.0.0.1:20006")
	if response.Code != http.StatusOK {
		t.Fatalf("更新安全设置失败: %d %s", response.Code, response.Body.String())
	}
	for attempt := 0; attempt < 2; attempt++ {
		response = performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "198.51.100.10:20007")
		if response.Code != http.StatusOK {
			t.Fatalf("限流前第 %d 次请求失败: %d %s", attempt+1, response.Code, response.Body.String())
		}
	}
	assertSecurityError(t, performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "198.51.100.10:20008"), http.StatusTooManyRequests, errs.CodeRateLimited)

	badRule := performSecurityRequest(t, fixture, http.MethodPost, "/api/v1/admin/security/ip-lists", fixture.adminToken, `{"type":"deny","cidr":"not-a-cidr"}`, "198.51.100.11:20009")
	assertSecurityError(t, badRule, http.StatusBadRequest, errs.CodeBadRequest)

	nonAdmin := performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/admin/security/settings", fixture.memberToken, "", "198.51.100.12:20010")
	assertSecurityError(t, nonAdmin, http.StatusForbidden, errs.CodeForbidden)
}

func TestAdminBanAndUnban(t *testing.T) {
	fixture := newSecurityFixture(t)
	banBody := `{"kind":"network","subject":"203.0.113.0/24","permanent":true,"reason":"manual"}`
	response := performSecurityRequest(t, fixture, http.MethodPost, "/api/v1/admin/security/bans", fixture.adminToken, banBody, "127.0.0.1:21001")
	if response.Code != http.StatusCreated {
		t.Fatalf("创建手工封禁失败: %d %s", response.Code, response.Body.String())
	}
	var created banView
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析封禁响应失败: %v", err)
	}
	assertSecurityError(t, performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "203.0.113.4:21002"), http.StatusForbidden, errs.CodeForbidden)

	response = performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/admin/security/bans", fixture.adminToken, "", "127.0.0.1:21003")
	if response.Code != http.StatusOK {
		t.Fatalf("列出封禁失败: %d %s", response.Code, response.Body.String())
	}
	response = performSecurityRequest(t, fixture, http.MethodDelete, "/api/v1/admin/security/bans/"+strconv.FormatUint(uint64(created.ID), 10), fixture.adminToken, "", "127.0.0.1:21004")
	if response.Code != http.StatusNoContent {
		t.Fatalf("解除封禁失败: %d %s", response.Code, response.Body.String())
	}
	response = performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "203.0.113.4:21005")
	if response.Code != http.StatusOK {
		t.Fatalf("解除封禁后仍未放行: %d %s", response.Code, response.Body.String())
	}
}

func TestSecurityFailsClosedWhenRuleStorageUnavailable(t *testing.T) {
	fixture := newSecurityFixture(t)
	if err := fixture.app.DB.Migrator().DropTable(&IPRule{}); err != nil {
		t.Fatalf("删除 IP 规则表失败: %v", err)
	}
	assertSecurityError(t, performSecurityRequest(t, fixture, http.MethodGet, "/api/v1/security-probe", "", "", "127.0.0.1:22001"), http.StatusServiceUnavailable, errs.CodeUnavailable)
}
