package webdav

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/webdav"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

type handler struct {
	app    *core.App
	prefix string
	logKey struct{}
}

type requestLog struct {
	err error
}

// newHandler 创建每次请求独立 UserFS 的 WebDAV 处理器。
func newHandler(app *core.App, prefix string) http.Handler {
	return &handler{app: app, prefix: prefix}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := h.identify(r)
	if err != nil {
		h.setAuthChallenge(w)
		httpx.Error(w, r, err)
		return
	}
	if id == nil || id.User == nil {
		h.setAuthChallenge(w)
		httpx.Error(w, r, errs.Unauthorized("WebDAV 请求未认证"))
		return
	}
	r = r.WithContext(auth.WithIdentity(r.Context(), id))
	requestCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	r = r.WithContext(requestCtx)
	meta := vfs.ReqMeta{
		Protocol:  vfs.ProtoWebDAV,
		IP:        httpx.ClientIP(r),
		UserAgent: r.UserAgent(),
		SessionID: id.SessionID,
	}
	userFS := h.app.VFS.For(r.Context(), id.Principal(), meta)
	if err := h.authorize(r, userFS); err != nil {
		httpx.Error(w, r, err)
		return
	}
	lockSystem := newDBLockSystem(h.app, userFS, lockNamespace(id), r.Method, requestCtx, cancel)
	defer lockSystem.close()

	state := &requestLog{}
	r = r.WithContext(context.WithValue(r.Context(), h.logKey, state))
	davHandler := &webdav.Handler{
		Prefix:     h.prefix,
		FileSystem: &davFS{fs: userFS},
		LockSystem: lockSystem,
		Logger: func(r *http.Request, err error) {
			if state, ok := r.Context().Value(h.logKey).(*requestLog); ok {
				state.err = err
			}
			if err != nil {
				h.app.Log.Warn("WebDAV 请求处理失败", "method", r.Method, "path", r.URL.Path, "err", err)
			}
		},
	}
	dw := &davResponseWriter{ResponseWriter: w}
	davHandler.ServeHTTP(dw, r)
	if lockSystem.lost.Load() && !dw.committed {
		dw.pendingStatus = http.StatusLocked
	}
	if dw.pendingStatus != 0 {
		header := w.Header()
		header.Del("Content-Length")
		header.Del("Content-Type")
		httpx.Error(w, r, webDAVError(dw.pendingStatus, state.err))
	}
}

func (h *handler) setAuthChallenge(w http.ResponseWriter) {
	w.Header().Add("WWW-Authenticate", `Basic realm="FileBrowser WebDAV", charset="UTF-8"`)
	w.Header().Add("WWW-Authenticate", `Bearer realm="FileBrowser WebDAV"`)
}

func (h *handler) identify(r *http.Request) (*auth.Identity, error) {
	if _, _, ok := r.BasicAuth(); ok {
		username, password, _ := r.BasicAuth()
		attempt := auth.LoginAttempt{
			Username:  username,
			Password:  password,
			OTP:       firstHeader(r, "X-FileBrowser-OTP", "X-OTP", "X-MFA-Code"),
			IP:        httpx.ClientIP(r),
			UserAgent: r.UserAgent(),
			Protocol:  vfs.ProtoWebDAV,
			Method:    "password",
		}
		u, err := h.app.Auth.Authenticate(r.Context(), &attempt)
		if err != nil {
			return nil, err
		}
		return h.app.Auth.LoadIdentity(r.Context(), u, "password")
	}
	id, err := h.app.Auth.Identify(r)
	if err != nil || id == nil {
		return id, err
	}
	if id.Method != auth.MethodBearer {
		return nil, errs.Unauthorized("WebDAV 仅支持 Basic 或 Bearer 认证")
	}
	return id, nil
}

func firstHeader(r *http.Request, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(r.Header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func (h *handler) authorize(r *http.Request, fs vfs.UserFS) error {
	target, targetErr := h.requestPath(r.URL.Path)
	switch r.Method {
	case "PUT":
		if targetErr != nil {
			return targetErr
		}
		return fs.Check(r.Context(), target, vfs.PermUpload, true)
	case "MKCOL":
		if targetErr != nil {
			return targetErr
		}
		return fs.Check(r.Context(), target, vfs.PermMkdir, true)
	case "DELETE":
		if targetErr != nil {
			return targetErr
		}
		return fs.Check(r.Context(), target, vfs.PermDelete, true)
	case "LOCK":
		if targetErr != nil {
			return targetErr
		}
		return fs.Check(r.Context(), target, vfs.PermUpload, true)
	case "PROPPATCH":
		if targetErr != nil {
			return targetErr
		}
		return fs.Check(r.Context(), target, vfs.PermUpload, true)
	case "COPY":
		if targetErr != nil {
			return targetErr
		}
		dst, err := h.destinationPath(r)
		if err != nil {
			return err
		}
		if err := fs.Check(r.Context(), dst, vfs.PermUpload, true); err != nil {
			return err
		}
		info, statErr := fs.Stat(r.Context(), target)
		if statErr == nil && info.IsDir && dst != target && vfs.IsPathUnder(dst, target) {
			return errs.BadRequest("不能复制目录到其自身或子目录")
		}
	case "MOVE":
		if targetErr != nil {
			return targetErr
		}
		dst, err := h.destinationPath(r)
		if err != nil {
			return err
		}
		if err := fs.Check(r.Context(), target, vfs.PermRename, true); err != nil {
			return err
		}
		if err := fs.Check(r.Context(), dst, vfs.PermRename, true); err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) requestPath(raw string) (string, error) {
	if raw == h.prefix {
		return "/", nil
	}
	if !strings.HasPrefix(raw, h.prefix+"/") {
		return "", errs.NotFound("WebDAV 路径不存在")
	}
	name := strings.TrimPrefix(raw, h.prefix)
	clean, err := vfs.CleanPath(name)
	if err != nil {
		return "", err
	}
	return clean, nil
}

func (h *handler) destinationPath(r *http.Request) (string, error) {
	raw := strings.TrimSpace(r.Header.Get("Destination"))
	if raw == "" {
		return "", errs.BadRequest("缺少 Destination 请求头")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errs.BadRequest("Destination 请求头无效")
	}
	if u.Host != "" && !strings.EqualFold(u.Host, r.Host) {
		return "", errs.Forbidden("拒绝跨主机 WebDAV 目标")
	}
	return h.requestPath(u.Path)
}

type davResponseWriter struct {
	http.ResponseWriter
	pendingStatus int
	committed     bool
}

func (w *davResponseWriter) WriteHeader(status int) {
	if w.committed || w.pendingStatus != 0 {
		return
	}
	if status >= 400 {
		w.pendingStatus = status
		return
	}
	w.committed = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *davResponseWriter) Write(p []byte) (int, error) {
	if w.pendingStatus != 0 {
		return len(p), nil
	}
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func webDAVError(status int, cause error) error {
	if cause != nil {
		if e := errs.As(cause); e.Status == status {
			return e
		}
	}
	code := "dav_request_failed"
	message := http.StatusText(status)
	switch status {
	case http.StatusBadRequest:
		code, message = errs.CodeBadRequest, "WebDAV 请求格式错误"
	case http.StatusUnauthorized:
		code, message = errs.CodeUnauthorized, "WebDAV 未认证"
	case http.StatusForbidden:
		code, message = errs.CodeForbidden, "WebDAV 操作被拒绝"
	case http.StatusNotFound:
		code, message = errs.CodeNotFound, "WebDAV 资源不存在"
	case http.StatusMethodNotAllowed:
		code, message = "method_not_allowed", "WebDAV 方法不受支持"
	case http.StatusConflict:
		code, message = errs.CodeConflict, "WebDAV 资源状态冲突"
	case http.StatusPreconditionFailed:
		code, message = errs.CodePreconditionFailed, "WebDAV 前置条件失败"
	case http.StatusLocked:
		code, message = "locked", "WebDAV 资源已被锁定"
	case http.StatusFailedDependency:
		code, message = "failed_dependency", "WebDAV 依赖操作失败"
	case http.StatusInternalServerError:
		code, message = errs.CodeInternal, "WebDAV 服务器内部错误"
	case http.StatusNotImplemented:
		code, message = errs.CodeNotSupported, "WebDAV 功能不受支持"
	case http.StatusBadGateway:
		code, message = "bad_gateway", "WebDAV 上游目标无效"
	case http.StatusServiceUnavailable:
		code, message = errs.CodeUnavailable, "WebDAV 服务暂不可用"
	case http.StatusInsufficientStorage:
		code, message = errs.CodeQuotaExceeded, "存储空间不足"
	}
	e := errs.New(status, code, "%s", message)
	if cause != nil {
		e = e.Wrap(cause)
	}
	return e
}

func (w *davResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.pendingStatus != 0 {
		return io.Copy(io.Discard, r)
	}
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
}
