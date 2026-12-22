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

func TestVirtualPoolCIDRUsesProtocolDefaultsAndConfiguredPool(t *testing.T) {
	defaults := []struct {
		protocol model.Protocol
		want     string
	}{
		{model.OpenVPN, "10.66.0.0/16"}, {model.L2TP, "10.67.0.0/16"}, {model.PPTP, "10.68.0.0/24"},
		{model.IKEv2, "10.70.0.0/16"}, {model.AnyConnect, "10.71.0.0/16"},
	}
	for _, tc := range defaults {
		got, err := virtualPoolCIDR(&model.Inbound{Protocol: tc.protocol, Settings: `{}`})
		if err != nil || got != tc.want {
			t.Fatalf("%s pool = %q, %v; want %q", tc.protocol, got, err, tc.want)
		}
	}
	got, err := virtualPoolCIDR(&model.Inbound{Protocol: model.OpenVPN, Settings: `{"ipv4PoolCidr":"10.99.1.7/24"}`})
	if err != nil || got != "10.99.1.0/24" {
		t.Fatalf("configured pool = %q, %v; want masked 10.99.1.0/24", got, err)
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
