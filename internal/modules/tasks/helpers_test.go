package tasks

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
)

const testPassword = "Tasks-test-2026"

func newTaskApp(t *testing.T) *core.App {
	t.Helper()
	return coretest.New(t)
}

func createTestUser(t *testing.T, app *core.App, username, role string) (*store.User, *auth.Identity) {
	t.Helper()
	user := &store.User{Username: username, Role: role}
	if err := app.Auth.CreateLocalUser(app.Context(), user, testPassword); err != nil {
		t.Fatalf("创建测试用户: %v", err)
	}
	identity, err := app.Auth.LoadIdentity(app.Context(), user, auth.MethodBearer)
	if err != nil {
		t.Fatalf("构造身份: %v", err)
	}
	return user, identity
}

func newTestServer(app *core.App) *httptest.Server {
	return httptest.NewServer(app.Router)
}

func jsonRequest(t *testing.T, app *core.App, server *httptest.Server, identity *auth.Identity, method, target, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, server.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if identity != nil && identity.User != nil {
		result, err := app.Auth.IssueSession(app.Context(), identity.User, auth.LoginAttempt{Username: identity.User.Username})
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+result.Token)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	b := new(bytes.Buffer)
	if _, err := b.ReadFrom(resp.Body); err == nil {
		_ = json.Unmarshal(b.Bytes(), &out)
		resp.Body = io.NopCloser(bytes.NewReader(b.Bytes()))
	}
	return resp, out
}

func jsonBody(value map[string]any) string {
	b, _ := json.Marshal(value)
	return string(b)
}
