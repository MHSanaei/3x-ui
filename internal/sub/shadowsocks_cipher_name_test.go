package sub

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// One cipher name mihomo does not know makes it refuse the whole profile, and the core
// takes several such names, "chacha20-poly1305" of the panel's own list among them.
func TestShadowsocksCipherNamesClientsKnow(t *testing.T) {
	cases := map[string]string{
		"chacha20-poly1305":       "chacha20-ietf-poly1305",
		"chacha20-ietf-poly1305":  "chacha20-ietf-poly1305",
		"AEAD_CHACHA20_POLY1305":  "chacha20-ietf-poly1305",
		"xchacha20-poly1305":      "xchacha20-ietf-poly1305",
		"aead_aes_128_gcm":        "aes-128-gcm",
		"AES-256-GCM":             "aes-256-gcm",
		"2022-blake3-aes-256-gcm": "2022-blake3-aes-256-gcm",
	}
	for method, want := range cases {
		t.Run(method, func(t *testing.T) {
			settings := fmt.Sprintf(`{"method":%q,"password":"server"}`, method)
			proxies := clashInboundProxies(t, model.Shadowsocks, settings, `{"network":"tcp","security":"none"}`, nil)
			if len(proxies) != 1 || proxies[0]["cipher"] != want {
				t.Errorf("Clash proxies of the inbound = %v, want one with cipher %q", proxies, want)
			}

			pasted := "ss://" + base64.RawURLEncoding.EncodeToString([]byte(method+":pw")) + "@203.0.113.1:8388#ss"
			external := NewSubClashService(false, "", false, &SubService{}).clashProxyFromExternal(pasted, "ss")
			if external["cipher"] != want {
				t.Errorf("Clash proxy of the pasted link = %v, want cipher %q", external, want)
			}
		})
	}
}

func TestShadowsocksShareLinkNamesTheCipherClientsKnow(t *testing.T) {
	inbound := &model.Inbound{
		Listen: "203.0.113.1", Port: 8388, Protocol: model.Shadowsocks, Remark: "ss",
		Settings:       `{"method":"chacha20-poly1305","password":"server","clients":[{"password":"pw","email":"user"}]}`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	want := "ss://" + base64.RawURLEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:pw")) + "@203.0.113.1:8388?type=tcp#ss-user"
	if got := (&SubService{}).genShadowsocksLink(inbound, "user"); got != want {
		t.Fatalf("share link\n got: %q\nwant: %q", got, want)
	}
}
