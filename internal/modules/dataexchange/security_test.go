package dataexchange

import (
	"net"
	"testing"
)

func TestPrivateAndLoopbackTargetsRequireExplicitAllowlist(t *testing.T) {
	networks := parseCIDRs(t, "172.20.0.0/16")
	hosts := []string{"127.0.0.1"}
	if err := validateIP(net.ParseIP("172.21.1.1"), false, networks, false); err == nil {
		t.Fatal("未授权私网地址不应放行")
	}
	if err := validateIP(net.ParseIP("172.20.1.1"), false, networks, false); err != nil {
		t.Fatalf("白名单私网地址应放行: %v", err)
	}
	if err := validateIP(net.ParseIP("127.0.0.1"), false, networks, false); err == nil {
		t.Fatal("回环地址不应仅因 CIDR 放行")
	}
	if !hostAllowed("127.0.0.1", hosts) {
		t.Fatal("显式主机白名单应放行回环测试地址")
	}
	if hostAllowed("localhost", hosts) {
		t.Fatal("localhost 不应因回环白名单被泛化放行")
	}
}

func TestCloudMetadataIPsAreAlwaysRejected(t *testing.T) {
	networks := parseCIDRs(t, "0.0.0.0/0")
	hosts := []string{"100.100.100.200", "169.254.169.254"}
	for _, value := range hosts {
		if err := validateIP(net.ParseIP(value), true, networks, true); err == nil {
			t.Fatalf("云元数据地址 %s 不应被白名单放行", value)
		}
	}
}

func parseCIDRs(t *testing.T, values ...string) []*net.IPNet {
	t.Helper()
	out := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, network)
	}
	return out
}
