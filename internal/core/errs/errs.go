// Package errs 定义全项目统一的错误类型。
//
// 所有面向用户的错误都应是 *errs.Error（或包裹它），HTTP 层据此输出契约第 6 节格式：
//
//	{"error": {"code": "snake_case", "message": "中文可读信息"}}
//
// 本包不依赖任何内部包，可被 store/vfs/auth 等底层包安全导入。
package errs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
)

// Error 是带 HTTP 状态码与机器可读 code 的错误。
type Error struct {
	Status  int    // HTTP 状态码
	Code    string // snake_case 错误码
	Message string // 中文可读信息
	Err     error  // 底层原因（不对外暴露）
	Details any    // 可选附加信息（会输出到 error.details）
}

// Error 返回错误元信息，供日志和错误输出使用。
func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return e.Code + ": " + e.Message
}

// Unwrap 返回被包裹的底层错误。
func (e *Error) Unwrap() error { return e.Err }

// Is 让 errors.Is 按 Code 比较两个 *Error。
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code && t.Err == nil && t.Message == ""
}

// Wrap 返回附带底层原因的副本。
func (e *Error) Wrap(err error) *Error {
	c := *e
	c.Err = err
	return &c
}

// WithMessage 返回替换了提示信息的副本。
func (e *Error) WithMessage(format string, args ...any) *Error {
	c := *e
	c.Message = fmt.Sprintf(format, args...)
	return &c
}

// WithDetails 返回附带详情的副本。
func (e *Error) WithDetails(d any) *Error {
	c := *e
	c.Details = d
	return &c
}

// New 创建错误。
func New(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// 常用错误码。
const (
	CodeBadRequest         = "bad_request"
	CodeInvalidPath        = "invalid_path"
	CodeInvalidName        = "invalid_name"
	CodeUnauthorized       = "unauthorized"
	CodeInvalidCredentials = "invalid_credentials"
	CodeMFARequired        = "mfa_required"
	CodeForbidden          = "forbidden"
	CodePermissionDenied   = "permission_denied"
	CodeReadOnly           = "read_only"
	CodePathEscape         = "path_escape"
	CodeCSRF               = "csrf_check_failed"
	CodeNotFound           = "not_found"
	CodeConflict           = "conflict"
	CodeAlreadyExists      = "already_exists"
	CodePreconditionFailed = "precondition_failed"
	CodeTooLarge           = "too_large"
	CodeQuotaExceeded      = "quota_exceeded"
	CodeRateLimited        = "rate_limited"
	CodeRejected           = "rejected"
	CodeNotSupported       = "not_supported"
	CodeInternal           = "internal_error"
	CodeUnavailable        = "unavailable"
)

// 预定义哨兵错误（可用 errors.Is 比较 code）。
var (
	ErrNotFound      = &Error{Status: http.StatusNotFound, Code: CodeNotFound}
	ErrForbidden     = &Error{Status: http.StatusForbidden, Code: CodeForbidden}
	ErrUnauthorized  = &Error{Status: http.StatusUnauthorized, Code: CodeUnauthorized}
	ErrAlreadyExists = &Error{Status: http.StatusConflict, Code: CodeAlreadyExists}
	ErrQuota         = &Error{Status: http.StatusInsufficientStorage, Code: CodeQuotaExceeded}
)

// BadRequest 400。
func BadRequest(format string, args ...any) *Error {
	return New(http.StatusBadRequest, CodeBadRequest, format, args...)
}

// Unauthorized 401。
func Unauthorized(format string, args ...any) *Error {
	return New(http.StatusUnauthorized, CodeUnauthorized, format, args...)
}

// Forbidden 403。
func Forbidden(format string, args ...any) *Error {
	return New(http.StatusForbidden, CodeForbidden, format, args...)
}

// PermissionDenied 403，缺少某项权限位。
func PermissionDenied(format string, args ...any) *Error {
	return New(http.StatusForbidden, CodePermissionDenied, format, args...)
}

// NotFound 404。
func NotFound(format string, args ...any) *Error {
	return New(http.StatusNotFound, CodeNotFound, format, args...)
}

// Conflict 409。
func Conflict(format string, args ...any) *Error {
	return New(http.StatusConflict, CodeConflict, format, args...)
}

// AlreadyExists 409。
func AlreadyExists(format string, args ...any) *Error {
	return New(http.StatusConflict, CodeAlreadyExists, format, args...)
}

// PreconditionFailed 412。
func PreconditionFailed(format string, args ...any) *Error {
	return New(http.StatusPreconditionFailed, CodePreconditionFailed, format, args...)
}

// TooLarge 413。
func TooLarge(format string, args ...any) *Error {
	return New(http.StatusRequestEntityTooLarge, CodeTooLarge, format, args...)
}

// QuotaExceeded 507。
func QuotaExceeded(format string, args ...any) *Error {
	return New(http.StatusInsufficientStorage, CodeQuotaExceeded, format, args...)
}

// Rejected 403，被事件 pre-hook 拒绝。
func Rejected(format string, args ...any) *Error {
	return New(http.StatusForbidden, CodeRejected, format, args...)
}

// NotSupported 501。
func NotSupported(format string, args ...any) *Error {
	return New(http.StatusNotImplemented, CodeNotSupported, format, args...)
}

// Internal 500。
func Internal(err error) *Error {
	return &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "服务器内部错误", Err: err}
}

// As 把任意错误转换为 *Error：已是 *Error 时原样返回；常见的文件系统错误映射为对应状态码；其余视为 500。
func As(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		if e.Message == "" {
			c := *e
			c.Message = defaultMessage(e.Code)
			return &c
		}
		return e
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return NotFound("文件或目录不存在").Wrap(err)
	case errors.Is(err, fs.ErrExist):
		return AlreadyExists("文件或目录已存在").Wrap(err)
	case errors.Is(err, fs.ErrPermission):
		return Forbidden("没有访问权限").Wrap(err)
	case errors.Is(err, context.Canceled):
		return New(499, "canceled", "请求已取消").Wrap(err)
	case errors.Is(err, context.DeadlineExceeded):
		return New(http.StatusGatewayTimeout, "timeout", "操作超时").Wrap(err)
	}
	return Internal(err)
}

// StatusOf 返回错误对应的 HTTP 状态码。
func StatusOf(err error) int {
	if err == nil {
		return http.StatusOK
	}
	return As(err).Status
}

// CodeOf 返回错误码。
func CodeOf(err error) string {
	if err == nil {
		return ""
	}
	return As(err).Code
}

// IsCode 判断错误链中是否存在给定 code 的 *Error。
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

func defaultMessage(code string) string {
	switch code {
	case CodeNotFound:
		return "资源不存在"
	case CodeForbidden, CodePermissionDenied:
		return "没有访问权限"
	case CodeUnauthorized:
		return "未登录或登录已过期"
	case CodeAlreadyExists:
		return "资源已存在"
	case CodeQuotaExceeded:
		return "超出配额"
	}
	return "请求失败"
}
