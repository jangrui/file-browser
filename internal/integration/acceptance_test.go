package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/modules/all"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// 通过真实路由装配验证：各模块初始化后仍保持统一鉴权和个人/只读空间隔离。
func TestFileWorkflowAndIsolationAcrossAllModules(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	const testPassword = "Workflow" + "-test-2026"
	alice := &store.User{Username: "alice", Role: store.RoleUser}
	bob := &store.User{Username: "bob", Role: store.RoleUser}
	for _, u := range []*store.User{alice, bob} {
		if err := a.Auth.CreateLocalUser(ctx, u, testPassword); err != nil {
			t.Fatal(err)
		}
	}
	a.Register(httpapi.New())
	a.Register(all.Modules()...)
	if err := a.Init(); err != nil {
		t.Fatal(err)
	}
	admin := &store.User{Username: "fixture-admin", Role: store.RoleAdmin}
	if err := a.Store.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	if service, ok := a.Service("quota.rescan"); ok {
		if err := service.(interface{ Rescan(context.Context) error }).Rescan(ctx); err != nil {
			t.Fatal(err)
		}
	}
	adminFS, err := a.UserFSFor(ctx, admin, vfs.ReqMeta{Protocol: vfs.ProtoSystem})
	if err != nil {
		t.Fatal(err)
	}
	w, err := adminFS.Create(ctx, "/public/reference.txt", vfs.CreateOptions{Size: 0})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Router)
	defer server.Close()
	for _, endpoint := range []string{"/api/v1/system/info", "/api/v1/auth/providers"} {
		response := send(t, server.URL, "GET", endpoint, "", "")
		assertStatus(t, response, 200)
	}
	login := func(username string) string {
		payload, _ := json.Marshal(map[string]string{"username": username, "password": testPassword})
		response := send(t, server.URL, "POST", "/api/v1/auth/login", "", string(payload))
		defer response.Body.Close()
		if response.StatusCode != 200 {
			b, _ := io.ReadAll(response.Body)
			t.Fatalf("登录失败: %d %s", response.StatusCode, b)
		}
		var result auth.LoginResult
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if result.Token == "" {
			t.Fatal("登录没有签发令牌")
		}
		return result.Token
	}
	aliceToken, bobToken := login("alice"), login("bob")
	directory := "/home/" + alice.Username + "/workspace"
	filePath := directory + "/experiment.py"
	response := send(t, server.URL, "POST", "/api/v1/fs/mkdir", aliceToken, encodeJSON(t, map[string]string{"path": directory}))
	assertStatus(t, response, 200, 201, 204)
	fileURL := "/api/v1/fs/content?path=" + url.QueryEscape(filePath)
	response = send(t, server.URL, "POST", "/api/v1/fs/touch", aliceToken, encodeJSON(t, map[string]string{"path": filePath}))
	assertStatus(t, response, 200, 201, 204)
	response = send(t, server.URL, "GET", fileURL, aliceToken, "")
	var initial struct {
		ETag string `json:"etag"`
	}
	if err := json.NewDecoder(response.Body).Decode(&initial); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	response = send(t, server.URL, "PUT", fileURL, aliceToken, `{"content":"print('hello')\n"}`, map[string]string{"If-Match": initial.ETag})
	assertStatus(t, response, 200, 201, 204)
	response = send(t, server.URL, "GET", fileURL, aliceToken, "")
	if response.StatusCode != 200 {
		assertStatus(t, response, 200)
	}
	content, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !strings.Contains(string(content), "hello") {
		t.Fatalf("文件内容未保存: %s", content)
	}
	response = send(t, server.URL, "GET", fileURL, bobToken, "")
	assertStatus(t, response, 403, 404)
	response = send(t, server.URL, "PUT", "/api/v1/fs/content?path="+url.QueryEscape("/public/reference.txt"), aliceToken, `{"content":"should not be stored"}`, map[string]string{"If-Match": "*"})
	assertStatus(t, response, 403)
	response = send(t, server.URL, "GET", "/api/v1/fs/content?path="+url.QueryEscape("/home/../home/bob/secret"), aliceToken, "")
	assertStatus(t, response, 400, 403)
	response = send(t, server.URL, "GET", "/api/v1/admin/users", aliceToken, "")
	assertStatus(t, response, 403)
	response = send(t, server.URL, "GET", "/api/v1/fs/list?path=%2Fhome", "", "")
	assertStatus(t, response, 401)
}

func encodeJSON(t *testing.T, value any) string {
	t.Helper()
	var buffer strings.Builder
	if err := json.NewEncoder(&buffer).Encode(value); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}

func send(t *testing.T, base, method, endpoint, token, body string, headers ...map[string]string) *http.Response {
	t.Helper()
	r, err := http.NewRequest(method, base+endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Requested-With", "XMLHttpRequest")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		r.Header.Set("Content-Type", "application/json")
	} else {
		r.Header.Set("Content-Type", "text/plain")
	}
	for _, values := range headers {
		for key, value := range values {
			r.Header.Set(key, value)
		}
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func assertStatus(t *testing.T, response *http.Response, statuses ...int) {
	t.Helper()
	defer response.Body.Close()
	for _, status := range statuses {
		if response.StatusCode == status {
			return
		}
	}
	b, _ := io.ReadAll(response.Body)
	t.Fatalf("HTTP %d (期望 %v): %s", response.StatusCode, statuses, b)
}
