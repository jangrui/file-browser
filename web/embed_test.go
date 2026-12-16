package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesIndexWithSafeCaching(t *testing.T) {
	for _, route := range []string{"/", "/files/home", "/admin/users"} {
		t.Run(route, func(t *testing.T) {
			response := performRequest(t, http.MethodGet, route, "")
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
			}
			if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
				t.Fatalf("Content-Type = %q, want text/html", contentType)
			}
			if cache := response.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") {
				t.Fatalf("Cache-Control = %q, want no-store", cache)
			}
			assertSecurityHeaders(t, response)
		})
	}
}

func TestHandlerNeverFallsBackForAPI(t *testing.T) {
	for _, route := range []string{"/api", "/api/v1/missing", "/api/admin/missing"} {
		t.Run(route, func(t *testing.T) {
			response := performRequest(t, http.MethodGet, route, "")
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
			}
			if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", contentType)
			}
			var payload struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode JSON 404: %v", err)
			}
			if payload.Error.Code != "not_found" {
				t.Fatalf("error code = %q, want not_found", payload.Error.Code)
			}
			assertSecurityHeaders(t, response)
		})
	}
}

func TestHandlerServesRealAsset(t *testing.T) {
	entries, err := fs.ReadDir(embeddedFiles, "dist/assets")
	if err != nil {
		t.Fatalf("read embedded assets: %v", err)
	}
	var asset string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".js") {
			asset = entry.Name()
			break
		}
	}
	if asset == "" {
		t.Fatal("web/dist/assets has no JavaScript bundle")
	}

	response := performRequest(t, http.MethodGet, "/assets/"+asset, "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if contentType := response.Header().Get("Content-Type"); !strings.Contains(contentType, "javascript") {
		t.Fatalf("Content-Type = %q, want JavaScript", contentType)
	}
	if cache := response.Header().Get("Cache-Control"); !strings.Contains(cache, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", cache)
	}
	if response.Header().Get("ETag") == "" {
		t.Fatal("missing ETag")
	}
	assertSecurityHeaders(t, response)

	conditional := performRequest(t, http.MethodGet, "/assets/"+asset, response.Header().Get("ETag"))
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want %d", conditional.Code, http.StatusNotModified)
	}
	if conditional.Body.Len() != 0 {
		t.Fatalf("conditional response body = %d bytes, want 0", conditional.Body.Len())
	}
}

func TestHandlerRejectsUnsafePathsAndMethods(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		status int
	}{
		{name: "post does not fall back", method: http.MethodPost, path: "/files/home", status: http.StatusMethodNotAllowed},
		{name: "missing asset", method: http.MethodGet, path: "/assets/missing.js", status: http.StatusNotFound},
		{name: "hidden file", method: http.MethodGet, path: "/.env", status: http.StatusNotFound},
		{name: "traversal", method: http.MethodGet, path: "/../secret", status: http.StatusNotFound},
		{name: "backslash", method: http.MethodGet, path: `/\secret`, status: http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := performRequest(t, test.method, test.path, "")
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
		})
	}
}

func performRequest(t *testing.T, method, route, etag string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "http://example.test", nil)
	request.URL.Path = route
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	response := httptest.NewRecorder()
	Handler().ServeHTTP(response, request)
	return response
}

func assertSecurityHeaders(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if got := response.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
}
