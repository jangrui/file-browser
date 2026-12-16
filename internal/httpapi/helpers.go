package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

func decodeStrict(r *http.Request, dst any) error {
	if r.Body == nil {
		return errs.BadRequest("请求体不能为空")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, httpx.MaxJSONBody+1))
	if err != nil {
		return errs.BadRequest("读取请求体失败：%v", err)
	}
	if len(raw) > httpx.MaxJSONBody {
		return errs.TooLarge("请求体超过 4MB")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errs.BadRequest("请求体不能为空")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errs.BadRequest("请求体 JSON 格式错误：%v", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errs.BadRequest("请求体只能包含一个 JSON 值")
		}
		return errs.BadRequest("请求体 JSON 格式错误：%v", err)
	}
	return nil
}

func (m *Module) currentUser(r *http.Request) (*auth.Identity, error) {
	id := auth.FromContext(r.Context())
	if id == nil || id.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	return id, nil
}

func parseID(r *http.Request, name string) (uint, error) {
	raw := chi.URLParam(r, name)
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 {
		return 0, errs.BadRequest("资源 ID 无效")
	}
	return uint(n), nil
}

func pathQuery(r *http.Request, required bool) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		if required {
			return "", errs.BadRequest("缺少 path 参数")
		}
		return "/", nil
	}
	return p, nil
}

func pageQuery(r *http.Request) (offset, limit int) {
	p := httpx.ParsePage(r)
	return p.Offset(), p.Limit()
}

func fail(w http.ResponseWriter, r *http.Request, err error) {
	httpx.Error(w, r, err)
}

func normalizedKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}
