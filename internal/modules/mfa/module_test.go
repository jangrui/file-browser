package mfa

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const testPassword = "Password123!"

func createTestUser(t *testing.T, app *core.App, username, role string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{Username: username, Role: role, Status: store.StatusActive, Source: store.SourceLocal, Permissions: "*"}
	if err := app.Auth.CreateLocalUser(ctx, u, testPassword); err != nil {
		t.Fatal(err)
	}
	got, err := app.Auth.Store().GetUserByUsername(ctx, username)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func loginToken(t *testing.T, app *core.App, username, otp string) *auth.LoginResult {
	t.Helper()
	res, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: username, Password: testPassword, OTP: otp, IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func doJSON(t *testing.T, app *core.App, method, target, token, cookie string, body any, withCSRF bool) *httptest.ResponseRecorder {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		payload, err = stdjson.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(payload))
	req.RemoteAddr = "192.0.2.10:1234"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "fb_token", Value: cookie})
	}
	if withCSRF {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	rr := httptest.NewRecorder()
	app.Router.ServeHTTP(rr, req)
	return rr
}

func TestMFAEndToEnd(t *testing.T) {
	app := coretest.New(t)
	mod := New().(*Module)
	if mod.Name() != "mfa" {
		t.Fatalf("unexpected module name: %s", mod.Name())
	}
	if err := mod.Init(app); err != nil {
		t.Fatal(err)
	}
	member := createTestUser(t, app, "member", store.RoleUser)
	admin := createTestUser(t, app, "admin", store.RoleAdmin)
	memberLogin := loginToken(t, app, member.Username, "")

	setup := doJSON(t, app, http.MethodPost, "/api/v1/auth/mfa/setup", memberLogin.Token, "", map[string]string{"password": testPassword}, false)
	if setup.Code != http.StatusOK {
		t.Fatalf("setup status=%d body=%s", setup.Code, setup.Body.String())
	}
	var setupResult setupView
	if err := stdjson.Unmarshal(setup.Body.Bytes(), &setupResult); err != nil {
		t.Fatal(err)
	}
	if setupResult.Secret == "" || !strings.Contains(setupResult.OTPAuthURL, "otpauth://") {
		t.Fatalf("setup did not return a usable secret: %+v", setupResult)
	}
	code, err := totp.GenerateCode(setupResult.Secret, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	enable := doJSON(t, app, http.MethodPost, "/api/v1/auth/mfa/enable", memberLogin.Token, "", map[string]string{
		"code": code, "password": testPassword,
	}, false)
	if enable.Code != http.StatusOK {
		t.Fatalf("enable status=%d body=%s", enable.Code, enable.Body.String())
	}
	var enableResult enableView
	if err := stdjson.Unmarshal(enable.Body.Bytes(), &enableResult); err != nil {
		t.Fatal(err)
	}
	if !enableResult.Enabled || len(enableResult.RecoveryCodes) != recoveryCodeCount {
		t.Fatalf("enable result invalid: %+v", enableResult)
	}

	var config mfaConfig
	if err := app.DB.First(&config).Error; err != nil {
		t.Fatal(err)
	}
	if !config.Enabled || !strings.HasPrefix(config.SecretEnc, "enc:v1:") || strings.Contains(config.SecretEnc, setupResult.Secret) {
		t.Fatalf("MFA secret was not encrypted at rest")
	}
	var recoveryRows []recoveryCode
	if err := app.DB.Find(&recoveryRows).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range recoveryRows {
		if row.Hash == enableResult.RecoveryCodes[0] || row.Salt == enableResult.RecoveryCodes[0] {
			t.Fatal("recovery code was stored in plaintext")
		}
	}
	if app.Features()["mfa"] != true {
		t.Fatal("mfa feature should be enabled")
	}

	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); !errs.IsCode(err, errs.CodeMFARequired) {
		t.Fatalf("missing OTP should require MFA, got %v", err)
	}
	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, OTP: "000000", IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); err == nil {
		t.Fatal("invalid OTP must be rejected")
	}

	freshCode, err := totp.GenerateCode(setupResult.Secret, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, OTP: freshCode, IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); err != nil {
		t.Fatalf("valid OTP rejected: %v", err)
	}
	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, OTP: freshCode, IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); err == nil {
		t.Fatal("replayed OTP must be rejected")
	}
	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, OTP: enableResult.RecoveryCodes[0], IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); err != nil {
		t.Fatalf("recovery code rejected: %v", err)
	}
	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, OTP: enableResult.RecoveryCodes[0], IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); err == nil {
		t.Fatal("recovery code must be one-time")
	}

	csrf := doJSON(t, app, http.MethodPost, "/api/v1/auth/mfa/setup", "", memberLogin.Token, map[string]string{"password": testPassword}, false)
	if csrf.Code != http.StatusForbidden || !strings.Contains(csrf.Body.String(), errs.CodeCSRF) {
		t.Fatalf("cookie CSRF failure expected, got status=%d body=%s", csrf.Code, csrf.Body.String())
	}

	memberAdminToken := loginToken(t, app, member.Username, enableResult.RecoveryCodes[1])
	forbidden := doJSON(t, app, http.MethodPost, "/api/v1/admin/mfa/reset", memberAdminToken.Token, "", map[string]uint{"user_id": admin.ID}, false)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("member reset should be forbidden, got %d", forbidden.Code)
	}
	adminLogin := loginToken(t, app, admin.Username, "")
	reset := doJSON(t, app, http.MethodPost, "/api/v1/admin/mfa/reset", adminLogin.Token, "", map[string]uint{"user_id": member.ID}, false)
	if reset.Code != http.StatusNoContent {
		t.Fatalf("admin reset failed: %d %s", reset.Code, reset.Body.String())
	}
	if _, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: member.Username, Password: testPassword, IP: "192.0.2.10",
		Protocol: vfs.ProtoHTTP, Method: "password",
	}); err != nil {
		t.Fatalf("reset should allow password login again: %v", err)
	}
}
