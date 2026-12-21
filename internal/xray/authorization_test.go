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
			if got, _ := NewProcess(old).AuthorizationLoss(&Config{InboundConfigs: tc.next}, false); got != tc.want {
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
			if got, _ := NewProcess(old).AuthorizationLoss(next, false); got != tc.want {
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
	process := NewProcess(old)
	process.SetConfig(old)
	process.ConfirmUserRemoval("vless", "a@x")()
	if lost, _ := process.AuthorizationLoss(next, false); lost {
		t.Fatal("a confirmed removal still counted as an unconfirmed loss")
	}
	if lost, _ := NewProcess(old).AuthorizationLoss(next, false); !lost {
		t.Fatal("an unconfirmed rotation was not reported")
	}
}

func TestAuthorizationInventoryRetainsAPICredentialsAcrossSnapshotChanges(t *testing.T) {
	const first = "11111111-1111-4111-8111-111111111111"
	const next = "22222222-2222-4222-8222-222222222222"
	prior := &Config{InboundConfigs: []InboundConfig{
		authHandler("vless", "vless", `{"clients":[{"email":"a@x","id":"`+first+`"}]}`),
	}}
	process := NewProcess(prior)
	process.ConfirmUserRemoval("vless", "a@x")()
	process.RecordServedUser("vless", "vless", map[string]any{"email": "a@x", "id": next})
	// A hot routing edit can advance the snapshot without touching this user.
	updated := *prior
	updated.RouterConfig = []byte(`{"rules":[]}`)
	process.SetConfig(&updated)
	if lost, outside := process.AuthorizationLoss(&updated, true); !lost || !outside {
		t.Fatal("a dynamic credential absent from an unchanged snapshot must require reconciliation")
	}
	process.ConfirmUserRemoval("vless", "a@x")()
	if lost, _ := process.AuthorizationLoss(&updated, true); lost {
		t.Fatal("a confirmed removal must clear dynamic authorization")
	}
}

func TestAuthorizationInventoryDoesNotTrustAnOverlappingRemoval(t *testing.T) {
	const email = "a@x"
	for _, proto := range []string{"vless", "wireguard"} {
		t.Run(proto, func(t *testing.T) {
			user := map[string]any{"email": email, "id": "11111111-1111-4111-8111-111111111111", "publicKey": "peer1"}
			process := NewProcess(&Config{})
			process.RecordServedUser("tag", proto, user)
			confirm := process.ConfirmUserRemoval("tag", email)
			if proto == "wireguard" {
				confirm = process.ConfirmPeerRemoval("tag", "peer1")
			}
			process.RecordServedUser("tag", proto, user)
			confirm()
			if lost, _ := process.AuthorizationLoss(&Config{}, true); !lost {
				t.Fatal("the removal reply discarded newer possible authorization")
			}
		})
	}
}

func TestAuthorizationInventoryOverflowRequiresReconciliation(t *testing.T) {
	process := NewProcess(&Config{})
	user := map[string]any{"email": "a@x", "id": "11111111-1111-4111-8111-111111111111"}
	process.RecordServedUser("tag", "vless", user)
	process.authorizationLimit = 1
	process.RecordServedUser("tag", "vless", user)
	if process.authorizationUnknown {
		t.Fatal("repeating a grant must not consume the budget")
	}
	process.ConfirmUserRemoval("tag", "a@x")()
	process.RecordServedUser("tag", "vless", user)
	if process.authorizationUnknown {
		t.Fatal("a confirmed removal must release a grant slot")
	}
	user["id"] = "22222222-2222-4222-8222-222222222222"
	process.RecordServedUser("tag", "vless", user)
	process.ConfirmUserRemoval("tag", "a@x")()
	if lost, outside := process.AuthorizationLoss(&Config{}, true); !lost || !outside || process.liveAuthorization != nil {
		t.Fatal("overflow must release the inventory and require a confirmed reconciliation")
	}
}

func TestProcessLiveInboundMatchesCanonicalVLESS(t *testing.T) {
	// Config generated by GetXrayConfig strips panel-only metadata, externalProxy, and non-TLS flow.
	applied := InboundConfig{
		Tag:            "vless-live",
		Port:           443,
		Protocol:       "vless",
		Listen:         []byte(`"127.0.0.1"`),
		StreamSettings: []byte(`{"network":"tcp","security":"none"}`),
		Sniffing:       []byte(`{"enabled":true}`),
		Settings:       []byte(`{"decryption":"none","clients":[{"email":"b@test","id":"22222222-2222-4222-8222-222222222222"},{"email":"a@test","id":"11111111-1111-4111-8111-111111111111"}]}`),
	}
	process := NewProcess(&Config{InboundConfigs: []InboundConfig{applied}})

	// Incoming runtime inbound carries panel metadata, externalProxy, non-TLS flow, and reversed slice order.
	expected := &InboundConfig{
		Tag:            "vless-live",
		Port:           443,
		Protocol:       "vless",
		Listen:         []byte(`"127.0.0.1"`),
		StreamSettings: []byte(`{"network":"tcp","security":"none","externalProxy":[]}`),
		Sniffing:       []byte(`{"enabled":true}`),
		Settings:       []byte(`{"decryption":"none","encryption":"none","clients":[{"email":"a@test","id":"11111111-1111-4111-8111-111111111111","flow":"xtls-rprx-vision","comment":"panel-meta","enable":true,"totalGB":100},{"email":"b@test","id":"22222222-2222-4222-8222-222222222222","subId":"sub-b","limitIp":3}]}`),
	}
	if !process.LiveInboundMatches(expected) {
		t.Fatal("canonical VLESS config with panel metadata and reordered clients did not match")
	}

	// Any Xray-relevant credential change must reject the match.
	wrongUUID := *expected
	wrongUUID.Settings = []byte(`{"decryption":"none","clients":[{"email":"a@test","id":"99999999-9999-4999-8999-999999999999"},{"email":"b@test","id":"22222222-2222-4222-8222-222222222222"}]}`)
	if process.LiveInboundMatches(&wrongUUID) {
		t.Fatal("mismatched client UUID falsely matched")
	}

	// On TLS/REALITY, active flow changes are Xray-relevant and must not match.
	tlsApplied := applied
	tlsApplied.StreamSettings = []byte(`{"network":"tcp","security":"tls"}`)
	tlsApplied.Settings = []byte(`{"decryption":"none","clients":[{"email":"a@test","id":"11111111-1111-4111-8111-111111111111","flow":"xtls-rprx-vision"}]}`)
	tlsProc := NewProcess(&Config{InboundConfigs: []InboundConfig{tlsApplied}})
	tlsDifferentFlow := tlsApplied
	tlsDifferentFlow.Settings = []byte(`{"decryption":"none","clients":[{"email":"a@test","id":"11111111-1111-4111-8111-111111111111"}]}`)
	if tlsProc.LiveInboundMatches(&tlsDifferentFlow) {
		t.Fatal("mismatched TLS VLESS flow falsely matched")
	}
}
