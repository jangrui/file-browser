package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
)

func TestSessionRevocationAndCSRF(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	u := &store.User{Username: "alice"}
	if err := a.Auth.CreateLocalUser(ctx, u, "Initial-pass-2026"); err != nil {
		t.Fatal(err)
	}
	lr, err := a.Auth.Login(ctx, auth.LoginAttempt{Username: u.Username, Password: "Initial-pass-2026"})
	if err != nil {
		t.Fatal(err)
	}
	handler := a.Auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, tt := range []struct {
		method, header, tokenType string
		want                      int
	}{
		{"GET", "", "cookie", 204}, {"POST", "", "cookie", 403}, {"POST", "XMLHttpRequest", "cookie", 204}, {"POST", "", "bearer", 204},
	} {
		r := httptest.NewRequest(tt.method, "/protected", nil)
		if tt.tokenType == "cookie" {
			r.AddCookie(&http.Cookie{Name: "fb_token", Value: lr.Token})
		} else {
			r.Header.Set("Authorization", "Bearer "+lr.Token)
		}
		r.Header.Set("X-Requested-With", tt.header)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Fatalf("%+v: status %d: %s", tt, w.Code, w.Body.String())
		}
	}
	if err := a.Auth.SetPassword(ctx, u, "New-password-2026"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Auth.IdentityFromToken(ctx, lr.Token, auth.MethodBearer); err == nil {
		t.Fatal("改密后旧会话仍然有效")
	}
	lr, err = a.Auth.Login(ctx, auth.LoginAttempt{Username: u.Username, Password: "New-password-2026"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.UpdateUserFields(ctx, u.ID, map[string]any{"status": store.StatusDisabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Auth.IdentityFromToken(ctx, lr.Token, auth.MethodBearer); err == nil {
		t.Fatal("禁用后会话仍然有效")
	}
}

func TestExternalIdentityCannotClaimLocalAccount(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	u := &store.User{Username: "admin", Role: store.RoleAdmin}
	if err := a.Auth.CreateLocalUser(ctx, u, "Admin-test-2026"); err != nil {
		t.Fatal(err)
	}
	_, err := a.Auth.UpsertExternalUser(ctx, auth.ExternalIdentity{Source: store.SourceOIDC, Provider: "authentik", Subject: "unrelated", Username: "admin", AllowCreate: true})
	if err == nil {
		t.Fatal("外部身份冒认已有本地账号")
	}
	stored, err := a.Store.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ExternalID != "" {
		t.Fatal("冲突登录修改了已有用户")
	}
}

func TestConcurrentJWTInitializationUsesOneSecret(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	if err := a.Settings.Delete(ctx, auth.SettingJWTSecret); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	services := make([]*auth.Service, 4)
	errs := make([]error, 4)
	for i := range services {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			services[i], errs[i] = auth.New(ctx, a.Store, a.Settings, a.Bus, auth.Options{})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	u := &store.User{Username: "jwt-check"}
	if err := a.Store.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	lr, err := services[0].IssueSession(ctx, u, auth.LoginAttempt{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range services {
		if _, err := s.ParseToken(lr.Token); err != nil {
			t.Fatal("实例签名密钥不一致:", err)
		}
	}
}

func TestPasswordHashFormatAndMalformedParameters(t *testing.T) {
	hash, err := auth.HashPassword("Hash-test-2026")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$"+"argon2"+"id"+"$") {
		t.Fatal("哈希不是标准 Argon2id PHC 格式")
	}
	ok, err := auth.VerifyPassword(hash, "Hash-test-2026")
	if err != nil || !ok {
		t.Fatalf("校验失败: %v", err)
	}
	for _, bad := range []string{"invalid", strings.Replace(hash, "t=3", "t=0", 1), strings.Replace(hash, "p=2", "p=0", 1), strings.Replace(hash, "m=65536", "m=4294967295", 1)} {
		if ok, err := auth.VerifyPassword(bad, "x"); err == nil || ok {
			t.Fatalf("接受非法哈希 %q", bad)
		}
	}
}
