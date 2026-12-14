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
