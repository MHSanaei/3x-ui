package xray

import (
	"testing"

	"github.com/xtls/xray-core/proxy/vless"
)

// The core lets a user on when the flow of the account equals the one of the request, which never carries
// the "-udp443" that a client config may.
func TestALiveAddedUserGetsTheFlowTheCoreCompares(t *testing.T) {
	for stored, want := range map[string]string{
		"xtls-rprx-vision-udp443": vless.XRV,
		"xtls-rprx-vision":        vless.XRV,
		"xtls-rprx-visoin":        "",
		"":                        "",
	} {
		typed, err := buildUserAccount("vless", map[string]any{"id": "11111111-1111-1111-1111-111111111111", "flow": stored})
		if err != nil {
			t.Fatal(err)
		}
		account, err := typed.GetInstance()
		if err != nil {
			t.Fatal(err)
		}
		if got := account.(*vless.Account).Flow; got != want {
			t.Errorf("flow %q reaches the core as %q, want %q", stored, got, want)
		}
	}
}
