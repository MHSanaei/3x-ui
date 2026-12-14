package xray

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

const (
	kernelWireGuard    = `{"protocol":"wireguard","tag":"wg","settings":{"secretKey":"k","address":["10.0.0.2/32"],"peers":[{"publicKey":"p","endpoint":"203.0.113.1:51820"}]}}`
	userspaceWireGuard = `{"protocol":"wireguard","tag":"wg","settings":{"secretKey":"k","address":["10.0.0.2/32"],"peers":[{"publicKey":"p","endpoint":"203.0.113.1:51820"}],"noKernelTun":true}}`
)

func outboundConfig(outbounds string) *Config {
	cfg := makeHotConfig()
	cfg.OutboundConfigs = json_util.RawMessage(outbounds)
	return cfg
}

func TestKernelWireGuardOutboundClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{"omitted", kernelWireGuard, true},
		{"bool true", userspaceWireGuard, false},
		{"string true", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":"true"}}`, true},
		{"case alias true", `{"protocol":"wireguard","settings":{"NoKernelTun":true}}`, false},
		{"last alias false", `{"protocol":"wireguard","settings":{"noKernelTun":true,"NoKernelTun":false}}`, true},
		{"null after true", `{"protocol":"wireguard","settings":{"noKernelTun":true,"NoKernelTun":null}}`, false},
		{"invalid settings array", `{"protocol":"wireguard","settings":[]}`, true},
		{"null settings", `{"protocol":"wireguard","settings":null}`, true},
		{"bool false", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":false}}`, true},
		{"string false", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":"false"}}`, true},
		{"number", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":1}}`, true},
		{"null", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":null}}`, true},
		{"object", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":{}}}`, true},
		{"protocol case", `{"protocol":"WireGuard","tag":"wg"}`, true},
		{"other protocol", `{"protocol":"freedom","tag":"direct"}`, false},
		{"malformed", `not-json`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var outbound outboundJSON
			got := json.Unmarshal([]byte(tc.raw), &outbound) == nil && outbound.wireGuardMode().requiresCold()
			if got != tc.want {
				t.Fatalf("cold transition required = %t, want %t", got, tc.want)
			}
		})
	}
}

// A kernel WireGuard outbound may allocate or leak a device on a hot remove or
// add, so those transitions must take the cold path. Userspace stays eligible.
func TestComputeHotDiffRoutesKernelWireGuardThroughRestart(t *testing.T) {
	base := `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"}]`
	for _, tc := range []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{
			name: "add kernel wireguard",
			old:  base,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + kernelWireGuard + `]`,
		},
		{
			name: "add userspace wireguard",
			old:  base,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + userspaceWireGuard + `]`,
			want: true,
		},
		{
			name: "reject quoted bool on the hot path",
			old:  base,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":"true"}}]`,
		},
		{
			name: "reordered case aliases switch the effective mode",
			old:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"wireguard","tag":"wg","settings":{"NoKernelTun":false,"noKernelTun":true}}]`,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":true,"NoKernelTun":false}}]`,
		},
		{
			name: "remove kernel wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + kernelWireGuard + `]`,
			new:  base,
		},
		{
			name: "remove userspace wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + userspaceWireGuard + `]`,
			new:  base,
			want: true,
		},
		{
			name: "replace kernel wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},` + kernelWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"wireguard","tag":"wg","settings":{"secretKey":"k2","address":["10.0.0.3/32"],"peers":[{"publicKey":"p","endpoint":"203.0.113.2:51820"}]}}]`,
		},
		{
			name: "replace userspace wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},` + userspaceWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"wireguard","tag":"wg","settings":{"secretKey":"k2","noKernelTun":true}}]`,
			want: true,
		},
		{
			name: "userspace to kernel mode transition",
			old:  `[{"protocol":"freedom","tag":"direct"},` + userspaceWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},` + kernelWireGuard + `]`,
		},
		{
			name: "kernel to userspace mode transition",
			old:  `[{"protocol":"freedom","tag":"direct"},` + kernelWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},` + userspaceWireGuard + `]`,
		},
		{
			name: "rename kernel wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},` + kernelWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"wireguard","tag":"wg2","settings":{"secretKey":"k","peers":[{"publicKey":"p","endpoint":"203.0.113.1:51820"}]}}]`,
		},
		{
			name: "unchanged kernel wireguard with another change",
			old:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + kernelWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked","settings":{"response":{"type":"http"}}},` + kernelWireGuard + `]`,
			want: true,
		},
		{
			name: "add a non-wireguard outbound beside an unchanged kernel wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + kernelWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},{"protocol":"freedom","tag":"direct2"},` + kernelWireGuard + `]`,
			want: true,
		},
		{
			name: "reorder beside an unchanged kernel wireguard",
			old:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},` + kernelWireGuard + `]`,
			new:  `[{"protocol":"freedom","tag":"direct"},` + kernelWireGuard + `,{"protocol":"blackhole","tag":"blocked"}]`,
			want: true,
		},
		{
			name: "reformat kernel wireguard only",
			old:  `[{"protocol":"freedom","tag":"direct"},` + kernelWireGuard + `]`,
			new:  "[{\"protocol\":\"freedom\",\"tag\":\"direct\"},\n  {\"tag\":\"wg\",\"protocol\":\"wireguard\",\"settings\":{\"peers\":[{\"endpoint\":\"203.0.113.1:51820\",\"publicKey\":\"p\"}],\"address\":[\"10.0.0.2/32\"],\"secretKey\":\"k\"}}]",
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := ComputeHotDiff(outboundConfig(tc.old), outboundConfig(tc.new))
			if ok != tc.want {
				t.Fatalf("hot-applicable = %t, want %t", ok, tc.want)
			}
		})
	}
}

func TestWireGuardPreflightDoesNotRepairMalformedSettings(t *testing.T) {
	raw := json_util.RawMessage(`[{"protocol":"wireguard","tag":"invalid","settings":{"noKernelTun":"true"}},
		{"protocol":"wireguard","tag":"alias","Settings":{"noKernelTun":true,"nokerneltun":false,"mtu":1420}}]`)
	rewritten, tags := ForceUserspaceWireGuardTun(raw)
	if len(tags) != 1 || tags[0] != "alias" {
		t.Fatalf("converted tags = %v, want only alias", tags)
	}
	var outbounds []outboundJSON
	if err := json.Unmarshal(rewritten, &outbounds); err != nil {
		t.Fatal(err)
	}
	if outbounds[0].wireGuardMode() != wireGuardInvalid || outbounds[1].wireGuardMode() != wireGuardUserspace {
		t.Fatal("conversion must preserve invalid settings and force the valid kernel handler to userspace")
	}
}
