package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/modules/all"
	"filebrowser/internal/store"
)

// 以下用例遍历全部已注册路由，新增接口无需单独登记即受约束。
func routesApp(t *testing.T) (*core.App, []string) {
	t.Helper()
	app := coretest.New(t)
	app.Register(httpapi.New())
	app.Register(all.Modules()...)
	if err := app.Init(); err != nil {
		t.Fatal(err)
	}
	var routes []string
	err := chi.Walk(app.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*/", "/")
		if strings.HasPrefix(route, "/api/v1/") && !strings.HasSuffix(route, "/*") {
			routes = append(routes, method+" "+route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) < 30 {
		t.Fatalf("只发现 %d 条路由，检查遍历条件", len(routes))
	}
	slices.Sort(routes)
	return app, routes
}

func token(t *testing.T, app *core.App, name, role string) string {
	t.Helper()
	ctx := context.Background()
	const password = "Routes-test-2026"
	if err := app.Auth.CreateLocalUser(ctx, &store.User{Username: name, Role: role}, password); err != nil {
		t.Fatal(err)
	}
	res, err := app.Auth.Login(ctx, auth.LoginAttempt{Username: name, Password: password, IP: "192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	return res.Token
}

var requests atomic.Int64

func call(app *core.App, route, bearer string) *httptest.ResponseRecorder {
	method, path, _ := strings.Cut(route, " ")
	// 路径参数统一填 1
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if strings.HasPrefix(p, "{") {
			parts[i] = "1"
		}
	}
	req := httptest.NewRequest(method, strings.Join(parts, "/"), strings.NewReader(""))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	// 超时兜底长连接接口
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
	defer cancel()
	// 每个请求换一个来源地址，避开按 IP 限流
	n := requests.Add(1)
	req.RemoteAddr = fmt.Sprintf("[2001:db8::%x]:1234", n)
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

// 无需登录即可访问的接口。新增匿名接口要在这里显式登记。
var anonymous = []string{"/api/v1/auth/login", "/api/v1/auth/providers", "/api/v1/auth/oidc/", "/api/v1/system/info", "/api/v1/s/"}

func isAnonymous(route string) bool {
	_, path, _ := strings.Cut(route, " ")
	return slices.ContainsFunc(anonymous, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
}

func TestRoutesDenyUnauthorized(t *testing.T) {
	app, routes := routesApp(t)
	user := token(t, app, "member", store.RoleUser)
	for _, route := range routes {
		if isAnonymous(route) {
			continue
		}
		if code := call(app, route, "").Code; code != http.StatusUnauthorized {
			t.Errorf("匿名访问 %s 应返回 401，实际 %d；确需匿名访问时登记到 anonymous", route, code)
		}
		if strings.Contains(route, " /api/v1/admin/") {
			if code := call(app, route, user).Code; code != http.StatusForbidden {
				t.Errorf("普通用户访问 %s 应返回 403，实际 %d", route, code)
			}
		}
	}
}

func TestListResponsesUseItemsTotal(t *testing.T) {
	app, routes := routesApp(t)
	admin := token(t, app, "root", store.RoleAdmin)
	for _, route := range routes {
		if !strings.HasPrefix(route, "GET ") || strings.Contains(route, "{") {
			continue
		}
		rec := call(app, route, admin)
		if rec.Code == http.StatusOK && strings.HasPrefix(strings.TrimSpace(rec.Body.String()), "[") {
			t.Errorf("%s 返回裸数组：列表响应用 httpx.NewList 输出 {items,total}", route)
		}
	}
}
