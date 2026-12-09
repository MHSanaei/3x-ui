package xray

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

func authHandler(tag, protocol, settings string) InboundConfig {
	return InboundConfig{
		Tag: tag, Port: 1000, Protocol: protocol, Listen: json_util.RawMessage(`"0.0.0.0"`),
		Settings: json_util.RawMessage(settings),
	}
}

// A rotation is not an email drop: the same label keeps a different credential.
func TestAuthorizationLostTracksCredentialsNotEmails(t *testing.T) {
	old := &Config{InboundConfigs: []InboundConfig{
		authHandler("vless", "vless", `{"clients":[{"email":"a@x","id":"11111111-1111-4111-8111-111111111111"}]}`),
		authHandler("trojan", "trojan", `{"clients":[{"email":"b@x","password":"old"}]}`),
		authHandler("hy", "hysteria", `{"clients":[{"email":"c@x","auth":"old"}]}`),
	}}
	for _, tc := range []struct {
		name string
		next []InboundConfig
		want bool
	}{
		{name: "unchanged", next: old.InboundConfigs},
		{name: "vless uuid rotation", want: true, next: []InboundConfig{
			authHandler("vless", "vless", `{"clients":[{"email":"a@x","id":"22222222-2222-4222-8222-222222222222"}]}`),
			old.InboundConfigs[1], old.InboundConfigs[2],
		}},
		{name: "vless email rename keeps the credential", next: []InboundConfig{
			authHandler("vless", "vless", `{"clients":[{"email":"renamed@x","id":"11111111-1111-4111-8111-111111111111"}]}`),
			old.InboundConfigs[1], old.InboundConfigs[2],
		}},
		{name: "vless non-credential edit", next: []InboundConfig{
			authHandler("vless", "vless", `{"clients":[{"email":"a@x","id":"11111111-1111-4111-8111-111111111111","flow":"xtls-rprx-vision"}]}`),
			old.InboundConfigs[1], old.InboundConfigs[2],
		}},
		{name: "trojan password rotation", want: true, next: []InboundConfig{
			old.InboundConfigs[0],
			authHandler("trojan", "trojan", `{"clients":[{"email":"b@x","password":"new"}]}`),
			old.InboundConfigs[2],
		}},
		{name: "hysteria auth rotation", want: true, next: []InboundConfig{
			old.InboundConfigs[0], old.InboundConfigs[1],
			authHandler("hy", "hysteria", `{"clients":[{"email":"c@x","auth":"new"}]}`),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AuthorizationLost(old, &Config{InboundConfigs: tc.next}, nil); got != tc.want {
				t.Fatalf("AuthorizationLost = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestAuthorizationLostCoversWireGuardPeers(t *testing.T) {
	const peer = `{"peers":[{"email":"wg@x","publicKey":"pub1","preSharedKey":"psk1"}]}`
	old := &Config{InboundConfigs: []InboundConfig{authHandler("wg", "wireguard", peer)}}
	for _, tc := range []struct {
		name     string
		settings string
		want     bool
	}{
		{name: "unchanged", settings: peer},
		{name: "peer rekey", settings: `{"peers":[{"email":"wg@x","publicKey":"pub2","preSharedKey":"psk1"}]}`, want: true},
		{name: "pre-shared key rotation", settings: `{"peers":[{"email":"wg@x","publicKey":"pub1","preSharedKey":"psk2"}]}`, want: true},
		{name: "peer removed", settings: `{"peers":[]}`, want: true},
		{name: "email rename keeps the key", settings: `{"peers":[{"email":"renamed@x","publicKey":"pub1","preSharedKey":"psk1"}]}`},
		{name: "formatting only", settings: "{\n  \"peers\": [ {\"email\":\"wg@x\",\"publicKey\":\"pub1\",\"preSharedKey\":\"psk1\"} ]\n}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &Config{InboundConfigs: []InboundConfig{authHandler("wg", "wireguard", tc.settings)}}
			if got := AuthorizationLost(old, next, nil); got != tc.want {
				t.Fatalf("AuthorizationLost = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestAuthorizationLostAcceptsConfirmedRevocations(t *testing.T) {
	old := &Config{InboundConfigs: []InboundConfig{
		authHandler("vless", "vless", `{"clients":[{"email":"a@x","id":"11111111-1111-4111-8111-111111111111"}]}`),
	}}
	next := &Config{InboundConfigs: []InboundConfig{
		authHandler("vless", "vless", `{"clients":[{"email":"a@x","id":"22222222-2222-4222-8222-222222222222"}]}`),
	}}
	revoked := map[string]struct{}{}
	process := NewProcess(old)
	process.SetConfig(old)
	process.MarkInboundAuthorizationRevoked("vless", "a@x")
	if !process.AuthorizationRevoked(accessKey(&old.InboundConfigs[0], "id", "11111111-1111-4111-8111-111111111111")) {
		t.Fatal("a confirmed removal was not recorded")
	}
	if AuthorizationLost(old, next, process.AuthorizationRevoked) {
		t.Fatal("a confirmed removal still counted as an unconfirmed loss")
	}
	if !AuthorizationLost(old, next, func(string) bool { return false }) {
		t.Fatal("an unconfirmed rotation was not reported")
	}
	_ = revoked
}
