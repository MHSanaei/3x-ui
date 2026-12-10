package xray

import (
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
		{"string true", `{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":"true"}}`, false},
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
			if got := KernelCapableWireGuardOutbound([]byte(tc.raw)); got != tc.want {
				t.Fatalf("KernelCapableWireGuardOutbound = %t, want %t", got, tc.want)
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
			name: "add userspace wireguard string",
			old:  base,
			new:  `[{"protocol":"freedom","tag":"direct"},{"protocol":"blackhole","tag":"blocked"},{"protocol":"wireguard","tag":"wg","settings":{"noKernelTun":"true"}}]`,
			want: true,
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
