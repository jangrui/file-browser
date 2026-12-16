// Package httpx 提供统一的 JSON 响应、错误输出、请求解码、分页与客户端 IP 工具。
//
// 它不依赖 core，auth / httpapi / 各功能模块都可直接使用。
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"filebrowser/internal/core/errs"
)

// MaxJSONBody 是 DecodeJSON 默认允许的最大请求体（4MB）。
const MaxJSONBody = 4 << 20

// JSON 写出任意 JSON 响应。
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// OK 200 + 数据本体。
func OK(w http.ResponseWriter, v any) { JSON(w, http.StatusOK, v) }

// Created 201 + 数据本体。
func Created(w http.ResponseWriter, v any) { JSON(w, http.StatusCreated, v) }

// NoContent 204。
func NoContent(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

// ErrorBody 是错误响应体的结构。
type ErrorBody struct {
	Error ErrorPayload `json:"error"`
}

// ErrorPayload 契约第 6 节的错误对象。
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

// Error 把任意错误写为契约格式；5xx 会记录日志（不向客户端泄露底层原因）。
func Error(w http.ResponseWriter, r *http.Request, err error) {
	e := errs.As(err)
	if e.Status >= 500 {
		attrs := []any{"code", e.Code, "err", err}
		if r != nil {
			attrs = append(attrs, "method", r.Method, "path", r.URL.Path)
		}
		slog.Error("请求处理失败", attrs...)
	}
	status := e.Status
	if status < 400 || status > 599 {
		if status != 499 {
			status = http.StatusInternalServerError
		}
	}
	JSON(w, status, ErrorBody{Error: ErrorPayload{Code: e.Code, Message: e.Message, Details: e.Details}})
}

// DecodeJSON 解码 JSON 请求体到 v（限制 MaxJSONBody，拒绝未知格式）。
func DecodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return errs.BadRequest("请求体不能为空")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, MaxJSONBody))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errs.BadRequest("请求体不能为空")
		}
		return errs.BadRequest("请求体 JSON 格式错误：%v", err)
	}
	return nil
}

// List 是列表响应的统一结构 {"items": [...], "total": n}。
type List[T any] struct {
	Items []T   `json:"items"`
	Total int64 `json:"total"`
}

// NewList 构造列表响应，保证 items 不为 null。
func NewList[T any](items []T, total int64) List[T] {
	if items == nil {
		items = []T{}
	}
	return List[T]{Items: items, Total: total}
}

// Page 分页参数。
type Page struct {
	Page     int // 从 1 开始
	PageSize int
}

// 分页默认值。
const (
	DefaultPageSize = 50
	MaxPageSize     = 1000
)

// ShowHidden 解析 ?show_hidden=1|true：Web 列表、目录树与搜索默认隐藏以 "." 开头的条目。
func ShowHidden(r *http.Request) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("show_hidden")))
	return v == "1" || v == "true"
}

// ParsePage 解析 ?page=&page_size=；page_size=0 或缺省为 50，最大 1000。
func ParsePage(r *http.Request) Page {
	q := r.URL.Query()
	p, _ := strconv.Atoi(q.Get("page"))
	ps, _ := strconv.Atoi(q.Get("page_size"))
	if p < 1 {
		p = 1
	}
	if ps <= 0 {
		ps = DefaultPageSize
	}
	if ps > MaxPageSize {
		ps = MaxPageSize
	}
	return Page{Page: p, PageSize: ps}
}

// Offset 返回偏移量。
func (p Page) Offset() int { return (p.Page - 1) * p.PageSize }

// Limit 返回每页条数。
func (p Page) Limit() int { return p.PageSize }

// Slice 对内存切片分页。
func Slice[T any](items []T, p Page) []T {
	off := p.Offset()
	if off >= len(items) {
		return []T{}
	}
	end := off + p.PageSize
	if end > len(items) {
		end = len(items)
	}
	return items[off:end]
}

// QueryBool 解析布尔型 query 参数（1/true/yes/on）。
func QueryBool(r *http.Request, name string) bool {
	switch strings.ToLower(r.URL.Query().Get(name)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

type ctxKey int

const clientIPKey ctxKey = 1

// TrustedProxies 解析可信代理列表（CIDR 或单个 IP）。
func TrustedProxies(list []string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p)
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return out
}

// ClientIPMiddleware 计算真实客户端 IP 并存入 context：仅当直连地址属于可信代理时才采信 X-Forwarded-For / X-Real-IP。
func ClientIPMiddleware(trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := remoteIP(r.RemoteAddr)
			if isTrusted(ip, trusted) {
				if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
					parts := strings.Split(xff, ",")
					// 从右往左找第一个非可信代理地址
					for i := len(parts) - 1; i >= 0; i-- {
						a, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
						if err != nil {
							break
						}
						ip = a.String()
						if !isTrusted(ip, trusted) {
							break
						}
					}
				} else if xr := r.Header.Get("X-Real-IP"); xr != "" {
					if a, err := netip.ParseAddr(strings.TrimSpace(xr)); err == nil {
						ip = a.String()
					}
				}
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIPKey, ip)))
		})
	}
}

// ClientIP 返回请求的客户端 IP（经 ClientIPMiddleware 处理后为真实 IP）。
func ClientIP(r *http.Request) string {
	if v, ok := r.Context().Value(clientIPKey).(string); ok && v != "" {
		return v
	}
	return remoteIP(r.RemoteAddr)
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func isTrusted(ip string, trusted []netip.Prefix) bool {
	if len(trusted) == 0 {
		return false
	}
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ContentDisposition 生成兼容中文文件名的 Content-Disposition 头（RFC 6266 / 5987）。
func ContentDisposition(kind, filename string) string {
	ascii := make([]rune, 0, len(filename))
	for _, c := range filename {
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			ascii = append(ascii, '_')
		} else {
			ascii = append(ascii, c)
		}
	}
	return kind + `; filename="` + string(ascii) + `"; filename*=UTF-8''` + pathEscape(filename)
}

func pathEscape(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}
