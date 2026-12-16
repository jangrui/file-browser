// Package web serves the embedded single-page application build.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed all:dist
var embeddedFiles embed.FS

// Handler returns the production web handler. Real files are served directly;
// other browser routes receive index.html so React Router can handle them.
// API requests are deliberately never rewritten to the SPA.
func Handler() http.Handler {
	dist, err := fs.Sub(embeddedFiles, "dist")
	if err != nil {
		return brokenHandler("embedded web/dist is unavailable")
	}

	indexBody, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return brokenHandler("embedded web/dist/index.html is unavailable; run npm run build in web/")
	}
	index := newCachedFile("index.html", indexBody)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)

		requestedPath, ok := sanitizeURLPath(r.URL.Path)
		if !ok {
			writeNotFound(w, r, false)
			return
		}
		if isAPIRequest(requestedPath) {
			writeNotFound(w, r, true)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		name := strings.TrimPrefix(requestedPath, "/")
		if name == "" {
			serveIndex(w, r, index)
			return
		}

		info, statErr := fs.Stat(dist, name)
		switch {
		case statErr == nil && !info.IsDir():
			body, readErr := fs.ReadFile(dist, name)
			if readErr != nil {
				http.Error(w, "failed to read embedded asset", http.StatusInternalServerError)
				return
			}
			serveAsset(w, r, newCachedFile(name, body))
			return
		case statErr != nil && !isNotExist(statErr):
			http.Error(w, "failed to inspect embedded asset", http.StatusInternalServerError)
			return
		}

		// Missing fingerprinted assets indicate a stale build. Returning index.html
		// here would produce misleading MIME errors in the browser.
		if strings.HasPrefix(name, "assets/") {
			writeNotFound(w, r, false)
			return
		}
		serveIndex(w, r, index)
	})
}

type cachedFile struct {
	name string
	body []byte
	etag string
}

func newCachedFile(name string, body []byte) cachedFile {
	sum := sha256.Sum256(body)
	return cachedFile{
		name: name,
		body: body,
		etag: `"` + hex.EncodeToString(sum[:]) + `"`,
	}
}

func serveIndex(w http.ResponseWriter, r *http.Request, index cachedFile) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	serveCachedFile(w, r, index)
}

func serveAsset(w http.ResponseWriter, r *http.Request, file cachedFile) {
	if strings.HasPrefix(file.name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	serveCachedFile(w, r, file)
}

func serveCachedFile(w http.ResponseWriter, r *http.Request, file cachedFile) {
	w.Header().Set("ETag", file.etag)
	http.ServeContent(w, r, file.name, time.Time{}, bytes.NewReader(file.body))
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
}

func sanitizeURLPath(raw string) (string, bool) {
	if raw == "" {
		return "/", true
	}
	if !strings.HasPrefix(raw, "/") || strings.ContainsRune(raw, '\\') || strings.ContainsRune(raw, 0) {
		return "", false
	}

	for _, segment := range strings.Split(strings.TrimPrefix(raw, "/"), "/") {
		if segment == "." || segment == ".." || strings.HasPrefix(segment, ".") {
			return "", false
		}
	}

	clean := path.Clean(raw)
	if clean == "." {
		clean = "/"
	}
	if clean == "/" {
		return clean, true
	}
	if !fs.ValidPath(strings.TrimPrefix(clean, "/")) {
		return "", false
	}
	return clean, true
}

func isAPIRequest(requestPath string) bool {
	return requestPath == "/api" || strings.HasPrefix(requestPath, "/api/")
}

func writeNotFound(w http.ResponseWriter, r *http.Request, jsonResponse bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !jsonResponse {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "not_found",
				"message": "API route not found",
			},
		})
	}
}

func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

func brokenHandler(message string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		setSecurityHeaders(w)
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, message, http.StatusServiceUnavailable)
	})
}
