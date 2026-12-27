//go:build linux

package virtualtunnel

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestVPNNATTransactionAllowsPoolToEgressAndMasksSource(t *testing.T) {
	got := vpnNATTransaction(35, "10.66.0.0/16", "nic0")
	for _, want := range []string{
		"add table ip xui_vpn35",
		"type filter hook forward priority -150;",
		"ip saddr 10.66.0.0/16 ip daddr 10.66.0.0/16 accept",
		"ip saddr 10.66.0.0/16 oifname \"nic0\" accept",
		"ip daddr 10.66.0.0/16 iifname \"nic0\" ct state established,related accept",
		"type nat hook postrouting priority 100;",
		"ip saddr 10.66.0.0/16 oifname \"nic0\" masquerade",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("NAT transaction missing %q:\n%s", want, got)
		}
	}
}

func TestVPNNATTransactionDropsPrivateRanges(t *testing.T) {
	got := vpnNATTransaction(35, "10.66.0.0/16", "nic0")
	poolAccept := "ip saddr 10.66.0.0/16 ip daddr 10.66.0.0/16 accept"
	dropRule := "ip saddr 10.66.0.0/16 ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 127.0.0.0/8, 169.254.0.0/16, 100.64.0.0/10, 224.0.0.0/4, 240.0.0.0/4 } drop"
	egressAccept := "ip saddr 10.66.0.0/16 oifname \"nic0\" accept"
	for _, want := range []string{poolAccept, dropRule, egressAccept} {
		if !strings.Contains(got, want) {
			t.Fatalf("NAT transaction missing %q:\n%s", want, got)
		}
	}
	if !(strings.Index(got, poolAccept) < strings.Index(got, dropRule) && strings.Index(got, dropRule) < strings.Index(got, egressAccept)) {
		t.Fatalf("pool accept must precede the private-range drop, which must precede egress accept:\n%s", got)
	}
}

func TestVirtualPoolCIDRUsesOpenVPNDefaultAndConfiguredPool(t *testing.T) {
	got, err := virtualPoolCIDR(&model.Inbound{Protocol: model.OpenVPN, Settings: `{}`})
	if err != nil || got != "10.66.0.0/16" {
		t.Fatalf("default pool = %q, %v; want 10.66.0.0/16", got, err)
	}
	got, err = virtualPoolCIDR(&model.Inbound{Protocol: model.OpenVPN, Settings: `{"ipv4PoolCidr":"10.99.1.7/24"}`})
	if err != nil || got != "10.99.1.0/24" {
		t.Fatalf("configured pool = %q, %v; want masked 10.99.1.0/24", got, err)
	}
	if _, err := virtualPoolCIDR(&model.Inbound{Protocol: model.VLESS, Settings: `{}`}); err == nil {
		t.Fatal("non-tunnel protocol accepted")
	}
}

func TestDefaultEgressInterfaceComesFromDefaultRoute(t *testing.T) {
	route := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\nnic0\t00000000\t01C5BDD5\t0003\t0\t0\t0\t00000000\n"
	got, err := defaultEgressInterfaceFromRoute(route)
	if err != nil || got != "nic0" {
		t.Fatalf("egress = %q, %v", got, err)
	}
	if _, err := defaultEgressInterfaceFromRoute("Iface\tDestination\tMask\nnic0\t0000A8C0\t00FFFFFF\n"); err == nil {
		t.Fatal("route table without a default route was accepted")
	}
}
