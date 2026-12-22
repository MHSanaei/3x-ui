package xray

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

func servedHandler(tag string, port int, clients string) InboundConfig {
	return InboundConfig{
		Tag: tag, Port: port, Protocol: "vless", Listen: json_util.RawMessage(`"0.0.0.0"`),
		Settings: json_util.RawMessage(`{"clients":` + clients + `}`),
	}
}

// A removed handler must not hide behind a shared email that another handler
// still serves, while an equivalent handler under a new tag is a rename.
func TestDropsServedClientsScopesRemovedHandlers(t *testing.T) {
	const shared = `[{"email":"shared@example.test"}]`
	a := servedHandler("a", 1001, shared)
	b := servedHandler("b", 1002, shared)
	empty := servedHandler("empty", 1003, `[]`)
	old := &Config{InboundConfigs: []InboundConfig{a, b, empty}}
	for _, tc := range []struct {
		name string
		next []InboundConfig
		want bool
	}{
		{name: "unchanged handlers", next: []InboundConfig{a, b, empty}},
		{name: "removed shared handler", next: []InboundConfig{b, empty}, want: true},
		{name: "removed handler without clients", next: []InboundConfig{a, b}},
		{name: "equivalent rename", next: []InboundConfig{servedHandler("a-renamed", 1001, shared), b, empty}},
		{name: "membership moved off the handler", next: []InboundConfig{servedHandler("a", 1001, `[]`), b, empty}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DropsServedClients(old, &Config{InboundConfigs: tc.next}); got != tc.want {
				t.Fatalf("DropsServedClients = %t, want %t", got, tc.want)
			}
		})
	}
}

// TUIC ends its own clients' sessions, so losing one is no reason to restart the core.
func TestTuicRelayUsersAreNotClientsOfTheCore(t *testing.T) {
	relay := func(clients string) InboundConfig {
		return InboundConfig{
			Tag: "tuic", Port: 64001, Protocol: "trojan", Listen: json_util.RawMessage(`"127.0.0.1"`),
			TuicRelay: true, TuicInboundID: 1, Settings: json_util.RawMessage(`{"clients":` + clients + `}`),
		}
	}
	vless := servedHandler("a", 1001, `[{"email":"vless@example.test","id":"1"}]`)
	before := &Config{InboundConfigs: []InboundConfig{vless, relay(`[{"email":"tuic@example.test","password":"p"}]`)}}
	after := &Config{InboundConfigs: []InboundConfig{vless, relay(`[]`)}}
	if DropsServedClients(before, after) {
		t.Fatal("a removed TUIC client counts as a client the core must drop")
	}
	process := NewProcess(before)
	if process.HasServedInactiveEmail(nil, []string{"tuic@example.test"}) {
		t.Fatal("a depleted TUIC client asks for a core restart")
	}
	if !process.HasServedInactiveEmail(nil, []string{"vless@example.test"}) {
		t.Fatal("a depleted VLESS client no longer asks for a core restart")
	}
}
