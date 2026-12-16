package vfs

import (
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"filebrowser/internal/core/errs"
)

// MaxNameLen 单个文件名最大字节数。
const MaxNameLen = 255

// MaxPathLen 虚拟路径最大字节数。
const MaxPathLen = 4096

// CleanPath 清洗虚拟路径：统一为 "/" 开头、无多余分隔符；拒绝 NUL / 控制字符 / ".." 段 / 过长路径。
func CleanPath(p string) (string, error) {
	if len(p) > MaxPathLen {
		return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "路径过长")
	}
	if !utf8.ValidString(p) {
		return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "路径不是合法的 UTF-8")
	}
	for _, r := range p {
		if r == 0 || (r < 0x20) || r == 0x7f {
			return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "路径包含非法字符")
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "路径不能包含 ..")
		}
		if len(seg) > MaxNameLen {
			return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "文件名过长")
		}
	}
	return path.Clean("/" + p), nil
}

// Join 拼接虚拟路径并清洗（elem 中的 ".." 会导致错误）。
func Join(base string, elem ...string) (string, error) {
	return CleanPath(path.Join(append([]string{"/", base}, elem...)...))
}

// ValidateName 基础文件名校验：非空、不是 . / ..、不含 "/"、NUL、控制字符，长度不超过 255 字节。
func ValidateName(name string) error {
	if name == "" || name == "." || name == ".." {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidName, "文件名无效")
	}
	if len(name) > MaxNameLen {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidName, "文件名过长（最多 255 字节）")
	}
	if !utf8.ValidString(name) {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidName, "文件名不是合法的 UTF-8")
	}
	for _, r := range name {
		if r == '/' || r == 0 || r < 0x20 || r == 0x7f {
			return errs.New(http.StatusBadRequest, errs.CodeInvalidName, "文件名包含非法字符")
		}
	}
	return nil
}

var strictNameRe = regexp.MustCompile(`^[\p{Han}A-Za-z0-9._\-]+$`)

// ValidateStrictName 严格命名规则（新建文件/文件夹、重命名）：仅汉字、字母、数字、"."、"_"、"-"，且不以 "-" 或 "." 开头。
func ValidateStrictName(name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidName, "名称不能以 - 或 . 开头")
	}
	if !strictNameRe.MatchString(name) {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidName, "名称只能包含汉字、字母、数字、.、_、-")
	}
	return nil
}

// cleanBackendPath 把后端路径规范化为相对形式（"." 表示根），拒绝越出根的路径。
func cleanBackendPath(name string) (string, error) {
	if strings.ContainsRune(name, '\\') {
		return "", errs.New(http.StatusForbidden, errs.CodePathEscape, "后端路径不能包含反斜杠")
	}
	name = strings.TrimLeft(name, "/")
	if name == "" {
		return ".", nil
	}
	c := path.Clean(name)
	if c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "/") {
		return "", errs.New(http.StatusForbidden, errs.CodePathEscape, "路径越出存储根目录")
	}
	return c, nil
}

// joinBackend 拼接后端路径（root 为挂载基础路径，rel 为已清洗的相对路径）。
func joinBackend(root, rel string) string {
	j := path.Join(root, rel)
	j = strings.TrimLeft(j, "/")
	if j == "" {
		return "."
	}
	return j
}

// ExpandTemplate 展开挂载路径模板中的 {username} {uid} {gid} {group} 占位符，并保证结果安全。
func ExpandTemplate(tpl string, p *Principal, group string, gid int) (string, error) {
	vals := map[string]string{"{group}": group, "{gid}": strconv.Itoa(gid)}
	if p != nil {
		vals["{username}"] = p.Username
		vals["{uid}"] = strconv.Itoa(p.UID)
	}
	out := tpl
	for k, v := range vals {
		if strings.Contains(out, k) {
			if v == "" || v == "." || v == ".." || strings.ContainsAny(v, "/\\\x00") {
				return "", errs.New(http.StatusBadRequest, errs.CodeInvalidPath, "路径模板占位符 %s 的值不安全", k)
			}
			out = strings.ReplaceAll(out, k, v)
		}
	}
	c, err := cleanBackendPath(out)
	if err != nil {
		return "", err
	}
	return c, nil
}

// IsPathUnder 判断虚拟路径 p 是否等于 base 或位于其下。
func IsPathUnder(p, base string) bool {
	if base == "/" {
		return true
	}
	return p == base || strings.HasPrefix(p, base+"/")
}
