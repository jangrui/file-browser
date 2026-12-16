package auth

import (
	"net/http"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

// tokenFromRequest 提取 JWT：优先 Authorization: Bearer，其次 Cookie。
func (s *Service) tokenFromRequest(r *http.Request) (string, string) {
	if h := r.Header.Get("Authorization"); h != "" {
		if v, ok := strings.CutPrefix(h, "Bearer "); ok && strings.Count(v, ".") == 2 {
			return strings.TrimSpace(v), MethodBearer
		}
	}
	if c, err := r.Cookie(s.opts.CookieName); err == nil && c.Value != "" {
		return c.Value, MethodCookie
	}
	return "", ""
}

// Identify 识别请求身份：JWT（Bearer/Cookie）→ 已注册 Authenticator 链。未携带任何凭据返回 (nil, nil)。
func (s *Service) Identify(r *http.Request) (*Identity, error) {
	if tok, method := s.tokenFromRequest(r); tok != "" {
		id, err := s.IdentityFromToken(r.Context(), tok, method)
		if err == nil || method == MethodBearer {
			return id, err
		}
		// Cookie 失效时继续尝试其他认证方式
	}
	s.mu.RLock()
	auths := append([]Authenticator(nil), s.authenticators...)
	s.mu.RUnlock()
	for _, a := range auths {
		id, err := a.Authenticate(r)
		if err != nil {
			return nil, err
		}
		if id != nil && id.User != nil {
			if !id.User.Active() {
				return nil, errs.Unauthorized("账号已被禁用")
			}
			if id.Groups == nil {
				gs, err := s.st.UserMemberships(r.Context(), id.User.ID)
				if err != nil {
					return nil, err
				}
				id.Groups = gs
			}
			return id, nil
		}
	}
	if _, method := s.tokenFromRequest(r); method == MethodCookie {
		return nil, errs.Unauthorized("登录已失效，请重新登录")
	}
	return nil, nil
}

func isSafeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// CheckCSRF Cookie 认证的非安全方法必须携带 X-Requested-With: XMLHttpRequest。
func CheckCSRF(r *http.Request, id *Identity) error {
	if id != nil && id.Method == MethodCookie && !isSafeMethod(r.Method) {
		if !strings.EqualFold(r.Header.Get("X-Requested-With"), "XMLHttpRequest") {
			return errs.New(http.StatusForbidden, errs.CodeCSRF, "缺少 X-Requested-With 请求头（CSRF 防护）")
		}
	}
	return nil
}

// Middleware 要求登录：识别身份、执行 CSRF 检查并把身份放入 context。
func (s *Service) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := s.Identify(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if id == nil {
			httpx.Error(w, r, errs.Unauthorized("请先登录"))
			return
		}
		if err := CheckCSRF(r, id); err != nil {
			httpx.Error(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
	})
}

// OptionalMiddleware 可选登录：能识别则放入 context，失败或未登录时继续以匿名处理。
func (s *Service) OptionalMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, err := s.Identify(r); err == nil && id != nil && CheckCSRF(r, id) == nil {
			r = r.WithContext(WithIdentity(r.Context(), id))
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAdmin 要求管理员（需位于 Middleware 之后）。
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := FromContext(r.Context())
		if id == nil {
			httpx.Error(w, r, errs.Unauthorized("请先登录"))
			return
		}
		if !id.User.IsAdmin() {
			httpx.Error(w, r, errs.Forbidden("需要管理员权限"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Service) secure(r *http.Request) bool {
	switch s.opts.CookieSecure {
	case "true", "on":
		return true
	case "false", "off":
		return false
	}
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// SetSessionCookie 写入会话 Cookie（HttpOnly，SameSite=Lax）。
func (s *Service) SetSessionCookie(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: s.opts.CookieName, Value: token, Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure(r),
	})
}

// ClearSessionCookie 清除会话 Cookie。
func (s *Service) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: s.opts.CookieName, Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secure(r),
	})
}
