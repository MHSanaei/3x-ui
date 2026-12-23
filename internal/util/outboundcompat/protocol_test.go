package outboundcompat_test

import (
	"encoding/json"
	"testing"

	"github.com/xtls/xray-core/infra/conf"

	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
)

// builtProxy is what the core would run for raw, so an alias and its long name can be compared.
func builtProxy(t *testing.T, raw string) string {
	t.Helper()
	detour := new(conf.OutboundDetourConfig)
	if err := json.Unmarshal([]byte(raw), detour); err != nil {
		t.Fatal(err)
	}
	built, err := detour.Build()
	if err != nil {
		t.Fatalf("the core refuses %s: %v", raw, err)
	}
	return built.ProxySettings.String()
}

// Everything in the panel that looks for a direct or blocking outbound knows only the long names.
func TestUpgradeSpellsOutProtocolAliases(t *testing.T) {
	tests := []struct {
		raw, want string
		changed   bool
	}{
		{
			`{"protocol":"direct","settings":{"redirect":"127.0.0.1:80"},"tag":"out"}`,
			`{"protocol":"freedom","settings":{"redirect":"127.0.0.1:80"},"tag":"out"}`, true,
		},
		{
			`{"protocol":"Block","settings":{"response":{"type":"http"}}}`,
			`{"protocol":"blackhole","settings":{"response":{"type":"http"}}}`, true,
		},
		{`{"protocol":"Freedom","tag":"block"}`, `{"protocol":"Freedom","tag":"block"}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			got, changed := upgradeOne(t, tc.raw, outboundcompat.Upgrade)
			if changed != tc.changed || got != tc.want {
				t.Fatalf("Upgrade = (%s, %v), want (%s, %v)", got, changed, tc.want, tc.changed)
			}
			if before, after := builtProxy(t, tc.raw), builtProxy(t, got); before != after {
				t.Fatalf("the core runs %s for the alias but %s for the long name", before, after)
			}
		})
	}
}
