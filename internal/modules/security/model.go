package security

import (
	"errors"
	"net/netip"
	"strings"
	"time"
)

const (
	RuleAllow = "allow"
	RuleDeny  = "deny"

	BanIP      = "ip"
	BanUser    = "user"
	BanNetwork = "network"

	settingMaxLoginFailures  = "security.max_login_failures"
	settingFailureWindow     = "security.failure_window"
	settingBanDuration       = "security.ban_duration"
	settingRateLimitEnabled  = "security.rate_limit_enabled"
	settingRateLimitRequests = "security.rate_limit_requests"
	settingRateLimitWindow   = "security.rate_limit_window"
	settingLoginProtection   = "security.login_protection_enabled"
	defaultMaxLoginFailures  = 5
	defaultFailureWindow     = 5 * time.Minute
	defaultBanDuration       = 15 * time.Minute
	defaultRateLimitRequests = 120
	defaultRateLimitWindow   = time.Minute
	maxLoginFailureLimit     = 1000
	maxRateLimitRequests     = 100000
	maxFailureWindow         = 24 * time.Hour
	maxBanDuration           = 365 * 24 * time.Hour
	maxRateLimitWindow       = 24 * time.Hour
)

type securitySettings struct {
	MaxLoginFailures       int
	FailureWindow          time.Duration
	BanDuration            time.Duration
	RateLimitEnabled       bool
	RateLimitRequests      int
	RateLimitWindow        time.Duration
	LoginProtectionEnabled bool
}

type settingsResponse struct {
	MaxLoginFailures       int    `json:"max_login_failures"`
	FailureWindow          string `json:"failure_window"`
	BanDuration            string `json:"ban_duration"`
	RateLimitEnabled       bool   `json:"rate_limit_enabled"`
	RateLimitRequests      int    `json:"rate_limit_requests"`
	RateLimitWindow        string `json:"rate_limit_window"`
	LoginProtectionEnabled bool   `json:"login_protection_enabled"`
}

type settingsPatch struct {
	MaxLoginFailures       *int    `json:"max_login_failures"`
	MaxFailures            *int    `json:"max_failures"`
	FailureWindow          *string `json:"failure_window"`
	FailureWindowSeconds   *int    `json:"failure_window_seconds"`
	BanDuration            *string `json:"ban_duration"`
	BanDurationSeconds     *int    `json:"ban_duration_seconds"`
	RateLimitEnabled       *bool   `json:"rate_limit_enabled"`
	RateLimitRequests      *int    `json:"rate_limit_requests"`
	RateLimitWindow        *string `json:"rate_limit_window"`
	RateLimitWindowSeconds *int    `json:"rate_limit_window_seconds"`
	LoginProtectionEnabled *bool   `json:"login_protection_enabled"`
}

// IPRule 是允许或拒绝的 IP/CIDR 规则。
type IPRule struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Type      string    `gorm:"column:rule_type;size:8;not null;uniqueIndex:idx_security_ip_rule,priority:1" json:"type"`
	CIDR      string    `gorm:"column:cidr;size:64;not null;uniqueIndex:idx_security_ip_rule,priority:2" json:"cidr"`
	Enabled   bool      `gorm:"not null;default:true" json:"enabled"`
	Note      string    `gorm:"size:512" json:"note"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Ban 记录登录失败触发的临时封禁。
type Ban struct {
	ID              uint       `gorm:"primaryKey" json:"id"`
	Kind            string     `gorm:"size:16;not null;uniqueIndex:idx_security_ban_subject,priority:1" json:"kind"`
	Subject         string     `gorm:"size:255;not null;uniqueIndex:idx_security_ban_subject,priority:2" json:"subject"`
	CIDR            string     `gorm:"column:cidr;size:64;index" json:"cidr,omitempty"`
	Reason          string     `gorm:"size:512" json:"reason"`
	Failures        int        `gorm:"not null;default:0" json:"failures"`
	WindowStartedAt *time.Time `json:"window_started_at,omitempty"`
	LastFailureAt   *time.Time `json:"last_failure_at,omitempty"`
	BannedUntil     *time.Time `gorm:"index" json:"banned_until,omitempty"`
	Permanent       bool       `gorm:"not null;default:false;index" json:"permanent"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func (b *Ban) active(now time.Time) bool {
	return b != nil && (b.Permanent || (b.BannedUntil != nil && now.Before(*b.BannedUntil)))
}

type banView struct {
	Ban
	Active bool `json:"active"`
}

type failureState struct {
	Kind            string
	Subject         string
	CIDR            string
	Reason          string
	Failures        int
	WindowStartedAt *time.Time
	LastFailureAt   *time.Time
	BannedUntil     *time.Time
	Permanent       bool
}

func (s *failureState) active(now time.Time) bool {
	return s != nil && (s.Permanent || (s.BannedUntil != nil && now.Before(*s.BannedUntil)))
}

func (s *failureState) clone() failureState {
	if s == nil {
		return failureState{}
	}
	output := *s
	if s.WindowStartedAt != nil {
		value := *s.WindowStartedAt
		output.WindowStartedAt = &value
	}
	if s.LastFailureAt != nil {
		value := *s.LastFailureAt
		output.LastFailureAt = &value
	}
	if s.BannedUntil != nil {
		value := *s.BannedUntil
		output.BannedUntil = &value
	}
	return output
}

type ipMatcher struct {
	Type   string
	Prefix netip.Prefix
}

type rateWindow struct {
	StartedAt time.Time
	Count     int
}

func normalizeAddress(value string) (netip.Addr, string, error) {
	value = strings.TrimSpace(value)
	address, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Addr{}, "", err
	}
	address = address.Unmap()
	return address, address.String(), nil
}

func normalizeCIDR(value string) (netip.Prefix, string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return netip.Prefix{}, "", errors.New("CIDR 不能为空")
	}
	if strings.Contains(value, "/") {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return netip.Prefix{}, "", err
		}
		address := prefix.Addr()
		bits := prefix.Bits()
		if address.Is4In6() && bits >= 96 {
			address = address.Unmap()
			bits -= 96
		}
		prefix = netip.PrefixFrom(address, bits).Masked()
		return prefix, prefix.String(), nil
	}
	address, canonical, err := normalizeAddress(value)
	if err != nil {
		return netip.Prefix{}, "", err
	}
	prefix := netip.PrefixFrom(address, address.BitLen()).Masked()
	return prefix, canonical, nil
}

func addressInPrefix(address netip.Addr, prefix netip.Prefix) bool {
	return prefix.Contains(address.Unmap())
}

func stateKey(kind, subject string) string {
	return strings.ToLower(strings.TrimSpace(kind)) + "\x00" + strings.ToLower(strings.TrimSpace(subject))
}

func validRuleType(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value == RuleAllow || value == RuleDeny
}

func validBanKind(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value == BanIP || value == BanUser || value == BanNetwork
}
