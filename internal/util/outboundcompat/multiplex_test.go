package outboundcompat_test

import (
	"encoding/json"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/vless/outbound"

	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
)

func TestLiftMux(t *testing.T) {
	const server = `"address":"10.0.0.1","encryption":"none","id":"` + compatUUID + `"`
	vless := func(mux string) string {
		return `{"mux":` + mux + `,"protocol":"vless","settings":{` + server + `,"port":443}}`
	}
	lifted := func(multiplex string) string {
		return `{"protocol":"vless","settings":{` + server + multiplex + `,"port":443}}`
	}
	tests := []struct{ name, raw, want string }{
		{
			"both pools", vless(`{"enabled":true,"concurrency":32,"xudpConcurrency":16,"xudpProxyUDP443":"allow"}`),
			lifted(`,"multiplex":{"maxInnerConns":32,"xudpMaxInnerConns":16,"xudpProxyUDP443":"allow"}`),
		},
		{"zero concurrency was 8", vless(`{"enabled":true}`), lifted(`,"multiplex":{"maxInnerConns":8}`)},
		{
			"negative concurrency was off for tcp", vless(`{"enabled":true,"concurrency":-1,"xudpConcurrency":16}`),
			lifted(`,"multiplex":{"xudpMaxInnerConns":16}`),
		},
		{"nothing left on", vless(`{"enabled":true,"concurrency":-1,"xudpConcurrency":-1,"xudpProxyUDP443":"skip"}`), lifted(``)},
		{"disabled", vless(`{"enabled":false,"concurrency":8}`), lifted(``)},
		{"null", vless(`null`), lifted(``)},
		{
			"an existing multiplex wins",
			`{"Mux":{"enabled":true},"protocol":"VMess","settings":{"multiplex":{"maxInnerConns":4}}}`,
			`{"protocol":"VMess","settings":{"multiplex":{"maxInnerConns":4}}}`,
		},
		{
			"a protocol the core no longer multiplexes",
			`{"mux":{"enabled":true},"protocol":"trojan","settings":{"address":"10.0.0.1"}}`,
			`{"protocol":"trojan","settings":{"address":"10.0.0.1"}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := upgradeOne(t, tc.raw, outboundcompat.LiftMux)
			if !changed || got != tc.want {
				t.Fatalf("LiftMux = (%s, %v), want (%s, true)", got, changed, tc.want)
			}
			if again, changed := upgradeOne(t, got, outboundcompat.LiftMux); changed {
				t.Fatalf("a second pass rewrote it again: %s", again)
			}
		})
	}
}

// The lifted keys have to be the ones the core decodes, or mux is silently off again.
func TestLiftMuxIsReadByTheCore(t *testing.T) {
	raw, _ := upgradeOne(t, `{"protocol":"vless","mux":{"enabled":true,"concurrency":32,"xudpConcurrency":16,"xudpProxyUDP443":"allow"},
		"settings":{"address":"10.0.0.1","port":443,"id":"`+compatUUID+`","encryption":"none"}}`, outboundcompat.Upgrade)
	detour := new(conf.OutboundDetourConfig)
	if err := json.Unmarshal([]byte(raw), detour); err != nil {
		t.Fatal(err)
	}
	built, err := detour.Build()
	if err != nil {
		t.Fatalf("the core refuses %s: %v", raw, err)
	}
	instance, err := built.ProxySettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	multiplex := instance.(*outbound.Config).Multiplex
	if multiplex.GetMaxInnerConns() != 32 || multiplex.GetXudpMaxInnerConns() != 16 || multiplex.GetXudpProxyUDP443() != "allow" {
		t.Fatalf("multiplex = %v, want 32 inner connections, 16 for XUDP and UDP/443 allowed", multiplex)
	}
}
