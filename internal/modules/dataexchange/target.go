package dataexchange

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"filebrowser/internal/core/errs"
)

type safeTransport struct {
	module    *Module
	mu        sync.Mutex
	policy    string
	transport *http.Transport
}

func (t *safeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	m := t.module
	if m == nil {
		return nil, errs.Forbidden("归集目标策略不可用")
	}
	networks, hosts, allowHTTP := m.allowCIDRs(), m.allowedHosts(), m.allowHTTP()
	if err := validateURLShape(request.URL, allowHTTP, true, hosts); err != nil {
		return nil, err
	}
	parts := []string{fmt.Sprint(allowHTTP)}
	for _, n := range networks {
		parts = append(parts, n.String())
	}
	parts = append(parts, hosts...)
	key := strings.Join(parts, "|")
	t.mu.Lock()
	if t.transport == nil || t.policy != key {
		if t.transport != nil {
			t.transport.CloseIdleConnections()
		}
		next := http.DefaultTransport.(*http.Transport).Clone()
		next.Proxy = nil
		next.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			// 只对同一次解析中已校验的 IP 拨号，避免校验后由 Transport 再次解析。
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errs.Forbidden("目标没有可用地址")
			}
			for _, ip := range ips {
				if err := validateIP(ip.IP, allowHTTP, networks, false); err != nil {
					return nil, err
				}
			}
			var last error
			for _, ip := range ips {
				conn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				last = err
			}
			return nil, last
		}
		t.transport, t.policy = next, key
	}
	transport := t.transport
	t.mu.Unlock()
	return transport.RoundTrip(request)
}

func (t *safeTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.transport != nil {
		t.transport.CloseIdleConnections()
	}
}

func validateTargetURLCurrent(raw string, m *Module) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errs.BadRequest("目标 URL 无效")
	}
	return u, validateTarget(u, m.allowHTTP(), m.allowCIDRs(), false, m.allowedHosts())
}

func validateTargetURL(raw string, allowHTTP bool, policy ...[]*net.IPNet) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errs.BadRequest("目标 URL 无效")
	}
	var networks []*net.IPNet
	if len(policy) > 0 {
		networks = policy[0]
	}
	return u, validateTarget(u, allowHTTP, networks, false)
}

func validateURLShape(u *url.URL, allowHTTP, allowQuery bool, hosts []string) error {
	if u == nil || u.Hostname() == "" || u.Opaque != "" {
		return errs.BadRequest("目标 URL 缺少有效主机")
	}
	if u.User != nil || u.Fragment != "" || (!allowQuery && u.RawQuery != "") {
		return errs.Forbidden("目标 URL 不能包含 userinfo、fragment 或额外 query")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return errs.Forbidden("只允许 HTTPS 目标；HTTP 需管理员显式启用")
	}
	if isBlockedHost(u.Hostname(), hosts) {
		return errs.Forbidden("目标主机属于禁止访问的本地服务")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && forbiddenMetadata(ip) {
		return errs.Forbidden("禁止访问云元数据服务")
	}
	return nil
}

func validateTarget(u *url.URL, allowHTTP bool, networks []*net.IPNet, allowQuery bool, hostLists ...[]string) error {
	var hosts []string
	if len(hostLists) > 0 {
		hosts = hostLists[0]
	}
	if err := validateURLShape(u, allowHTTP, allowQuery, hosts); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
	if err != nil || len(ips) == 0 {
		return errs.BadRequest("目标主机无法解析")
	}
	for _, ip := range ips {
		if err := validateIP(ip.IP, allowHTTP, networks, allowQuery); err != nil {
			return err
		}
	}
	return nil
}

func forbiddenMetadata(ip net.IP) bool {
	return ip.Equal(net.IPv4(100, 100, 100, 200)) || ip.Equal(net.IPv4(169, 254, 169, 254)) ||
		ip.Equal(net.ParseIP("fd00:ec2::254"))
}

func validateIP(ip net.IP, _ bool, networks []*net.IPNet, _ bool) error {
	if ip == nil || forbiddenMetadata(ip) || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.Equal(net.IPv4bcast) {
		return errs.Forbidden("目标地址属于禁止访问的本地或元数据服务")
	}
	v4 := ip.To4()
	if v4 != nil && v4[0] == 0 {
		return errs.Forbidden("目标地址无效")
	}
	shared := v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
	if (ip.IsPrivate() || ip.IsLoopback() || isUniqueLocal(ip) || shared) && !networkAllowed(ip, networks) {
		return errs.Forbidden("私网目标地址未在允许列表中")
	}
	return nil
}

func ipAllowed(ip net.IP, networks []*net.IPNet, _ []string) bool {
	return validateIP(ip, false, networks, false) == nil
}
func networkAllowed(ip net.IP, networks []*net.IPNet) bool {
	for _, n := range networks {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
func hostAllowed(host string, hosts []string) bool {
	for _, allowed := range hosts {
		if strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(strings.TrimSpace(allowed), ".")) {
			return true
		}
	}
	return false
}
func isBlockedHost(host string, hosts []string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "metadata.google.internal" || h == "metadata.azure.internal" || h == "metadata.tencentyun.com" ||
		h == "instance-data.ec2.internal" || h == "metadata" {
		return true
	}
	if hostAllowed(h, hosts) {
		return false
	}
	return h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "localhost.localdomain" ||
		strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".svc") || strings.HasSuffix(h, ".cluster.local")
}
func isUniqueLocal(ip net.IP) bool {
	return ip.To4() == nil && len(ip) == net.IPv6len && ip[0]&0xfe == 0xfc
}
func baseAllowed(u *url.URL, allow bool, networks []*net.IPNet) bool {
	return validateTarget(u, allow, networks, false) == nil
}
func originEqual(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func sameOriginURL(base, location string) (*url.URL, error) { return targetURL(base, location, false) }
func targetURL(base, location string, allowHTTP bool) (*url.URL, error) {
	b, err := url.Parse(base)
	if err != nil {
		return nil, errs.BadRequest("目标服务地址无效")
	}
	ref, err := url.Parse(location)
	if err != nil {
		return nil, errs.BadRequest("远端返回位置无效")
	}
	u := b.ResolveReference(ref)
	if !originEqual(u, b) || u.User != nil || u.Fragment != "" {
		return nil, errs.Forbidden("远端位置 origin 不一致或含危险组件")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return nil, errs.Forbidden("目标协议不允许")
	}
	return u, nil
}
func internalURL(base, location string, allow bool) (*url.URL, error) {
	return targetURL(base, location, allow)
}

func checkHTTPError(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	// 不把可能反射 Authorization/API Key 的远端正文保存到日志或管理页面。
	switch resp.StatusCode {
	case http.StatusNotFound:
		return errs.NotFound("远端文件或上传记录不存在")
	case http.StatusConflict:
		return errs.AlreadyExists("远端目标已存在或发生冲突")
	case http.StatusUnauthorized, http.StatusForbidden:
		return errs.Forbidden("远端拒绝访问，请检查凭据与权限")
	default:
		return errs.New(http.StatusBadGateway, "remote_error", "远端请求失败（HTTP %d）", resp.StatusCode)
	}
}
