package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testport"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// servedProtocol is an inbound of one protocol and the field its clients log in with.
type servedProtocol struct {
	protocol   model.Protocol
	stream     string
	settings   map[string]any
	port       int
	credential string
	old, fresh string
}

func (p servedProtocol) user(email, credential string) map[string]any {
	user := map[string]any{"email": email, p.credential: credential}
	if method, _ := p.settings["method"].(string); method == "aes-256-gcm" {
		user["method"] = method // a legacy cipher is the client's own
	}
	return user
}

func (p servedProtocol) with(t *testing.T, clients ...map[string]any) *model.Inbound {
	t.Helper()
	settings := map[string]any{"clients": clients}
	maps.Copy(settings, p.settings)
	return &model.Inbound{
		Tag: string(p.protocol) + "-live", Listen: "127.0.0.1", Port: p.port, Protocol: p.protocol, Enable: true,
		StreamSettings: p.stream, Settings: string(mustJSON(t, settings)),
	}
}

// servedProtocols also returns the certificate hash the clients have to pin. Loading it once
// stops the core's reload goroutine, which races the handshake under -race.
func servedProtocols(t *testing.T) (map[string]servedProtocol, string) {
	t.Helper()
	certificate, key := writeTestCertificate(t)
	raw, err := os.ReadFile(certificate)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	pin := sha256.Sum256(block.Bytes)
	tls := `"security":"tls","tlsSettings":{"certificates":[{"certificateFile":` + strconv.Quote(certificate) +
		`,"keyFile":` + strconv.Quote(key) + `,"oneTimeLoading":true}]}`
	const plain = `{"network":"tcp","security":"none"}`
	const oldID, freshID = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	const oldKey, freshKey = "AAECAwQFBgcICQoLDA0ODw==", "Dw4NDAsKCQgHBgUEAwIBAA=="
	stream := func(network, extra string) string {
		return `{"network":"` + network + `",` + extra + tls + `}`
	}
	protocols := map[string]servedProtocol{
		"vless":    {protocol: model.VLESS, stream: plain, settings: map[string]any{"decryption": "none"}, credential: "id", old: oldID, fresh: freshID},
		"vmess":    {protocol: model.VMESS, stream: plain, credential: "id", old: oldID, fresh: freshID},
		"trojan":   {protocol: model.Trojan, stream: plain, credential: "password", old: "old-pw", fresh: "fresh-pw"},
		"masque":   {protocol: model.MASQUE, stream: stream("masque", `"masqueSettings":{},`), settings: map[string]any{"address": []string{"10.20.0.1/24"}}, credential: "password", old: "old-pw", fresh: "fresh-pw"},
		"hysteria": {protocol: model.Hysteria, stream: stream("hysteria", `"hysteriaSettings":{"version":2},`), settings: map[string]any{"version": 2}, credential: "auth", old: "old-pw", fresh: "fresh-pw"},
		"shadowsocks": {
			protocol: model.Shadowsocks, stream: plain, settings: map[string]any{"method": "aes-256-gcm", "password": "server-pw", "network": "tcp"},
			credential: "password", old: "old-pw", fresh: "fresh-pw",
		},
		"shadowsocks 2022": {
			protocol: model.Shadowsocks, stream: plain, settings: map[string]any{"method": "2022-blake3-aes-128-gcm", "password": oldKey, "network": "tcp"},
			credential: "password", old: oldKey, fresh: freshKey,
		},
	}
	for name, p := range protocols {
		p.port = testport.UDP(t)
		if p.stream == plain {
			p.port = freeLoopbackPort(t)
		}
		protocols[name] = p
	}
	return protocols, hex.EncodeToString(pin[:])
}

// openClientSession logs in through a client core of its own and returns one stream of it.
func openClientSession(t *testing.T, ib *model.Inbound, pin, credential string) net.Conn {
	t.Helper()
	_, target, _ := net.SplitHostPort(startTuicRouteMarker(t, "ready"))
	port := freeLoopbackPort(t)
	client := isolationConfig(t, xray.InboundConfig{
		Tag: "stream", Protocol: "tunnel", Listen: mustJSON(t, "127.0.0.1"), Port: port,
		Settings: []byte(`{"rewriteAddress":"127.0.0.1","rewritePort":` + target + `}`),
	})
	switch ib.Protocol {
	case model.Hysteria:
		client.OutboundConfigs = fmt.Appendf(nil, `[{"tag":"server","protocol":"hysteria","settings":{"version":2,"address":"127.0.0.1","port":%d},
			"streamSettings":{"network":"hysteria","security":"tls","hysteriaSettings":{"version":2,"auth":%q},
			"tlsSettings":{"serverName":"golden-fixture.test","pinnedPeerCertSha256":%q}}}]`, ib.Port, credential, pin)
	case model.VLESS:
		client.OutboundConfigs = fmt.Appendf(nil, `[{"tag":"server","protocol":"vless","settings":{"address":"127.0.0.1","port":%d,"id":%q,"encryption":"none"},
			"streamSettings":{"network":"tcp","security":"none"}}]`, ib.Port, credential)
	}
	startIsolationInstance(t, client)
	session, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func exchangeOverSession(session net.Conn) error {
	_ = session.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(session, tuicRoutingProbe); err != nil {
		return err
	}
	_, err := io.ReadFull(session, make([]byte, len("ready:"+tuicRoutingProbe)))
	return err
}

// Sending the core a client it already serves cut the client's sessions. Hysteria takes a second
// add without an error instead, and the first session outlived the client (#7923).
func TestHotApplyLeavesAServedClientAlone(t *testing.T) {
	for _, protocol := range []string{"hysteria", "vless"} {
		for _, edited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s edited=%t", protocol, edited), func(t *testing.T) {
				protocols, pin := servedProtocols(t)
				p := protocols[protocol]
				launched := []map[string]any{p.user("seed@test", "33333333-3333-4333-8333-333333333333")}
				if edited {
					launched = append(launched, p.user("client@test", p.old))
				}
				base := isolationConfig(t)
				ib := p.with(t, launched...)
				_, process, local := localRuntimeOnCore(t, withInbound(base, ib))
				if edited {
					if err := local.RemoveUser(t.Context(), ib, "client@test"); err != nil {
						t.Fatal(err)
					}
				}
				wanted := p.user("client@test", p.fresh)
				if err := local.AddUser(t.Context(), ib, wanted); err != nil {
					t.Fatal(err)
				}
				session := openClientSession(t, ib, pin, p.fresh)
				if err := exchangeOverSession(session); err != nil {
					t.Fatalf("log in: %v", err)
				}

				ib = p.with(t, launched[0], wanted)
				if applied, err := (&XrayService{}).tryHotApply(process, withInbound(base, ib)); err != nil || !applied {
					t.Fatalf("hot apply: applied=%t err=%v", applied, err)
				}
				if err := exchangeOverSession(session); err != nil {
					t.Fatalf("the hot apply cut the session of a client the core already served: %v", err)
				}

				if err := local.RemoveUser(t.Context(), ib, "client@test"); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(5 * time.Second); exchangeOverSession(session) == nil; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the session outlived its client")
					}
				}
			})
		}
	}
}

// Skipping any other client would leave it without what the edit gave it.
func TestServedUsersHoldExactlyTheWantedAccount(t *testing.T) {
	protocols, _ := servedProtocols(t)
	for name, p := range protocols {
		t.Run(name, func(t *testing.T) {
			ib := p.with(t, p.user("client@test", p.old))
			api := startIsolationCore(t, withInbound(isolationConfig(t), ib))
			op := func(tag, email, credential string, extra map[string]any) xray.UserOp {
				user := p.user(email, credential)
				if method, ok := p.settings["method"]; ok {
					user["cipher"] = method
				}
				maps.Copy(user, extra)
				return xray.UserOp{Tag: tag, Protocol: string(p.protocol), Email: email, User: user}
			}
			cases := map[string]xray.UserOp{
				"another credential": op(ib.Tag, "client@test", p.fresh, nil),
				"another level":      op(ib.Tag, "client@test", p.old, map[string]any{"level": json.Number("1")}),
				"another client":     op(ib.Tag, "absent@test", p.old, nil),
				"another inbound":    op("absent-inbound", "client@test", p.old, nil),
			}
			if p.protocol == model.VLESS {
				cases["another flow"] = op(ib.Tag, "client@test", p.old, map[string]any{"flow": "xtls-rprx-vision"})
			}
			for difference, wanted := range cases {
				if got := servedUsers(api, []xray.UserOp{wanted}); len(got) != 0 {
					t.Errorf("%s: served = %v, want none", difference, got)
				}
			}
			same, added := op(ib.Tag, "client@test", p.old, nil), op(ib.Tag, "added@test", p.fresh, nil)
			if err := api.AddUser(added.Protocol, added.Tag, added.User); err != nil {
				t.Fatal(err)
			}
			want := map[taggedEmail]bool{{ib.Tag, "client@test"}: true, {ib.Tag, "added@test"}: true}
			if got := servedUsers(api, []xray.UserOp{same, added}); !maps.Equal(got, want) {
				t.Errorf("served = %v, want the launched client and the added one", got)
			}
			if p.protocol == model.Hysteria {
				replacing := op(ib.Tag, "client@test", "third-pw", nil)
				if err := api.AddUser(replacing.Protocol, replacing.Tag, replacing.User); err != nil {
					t.Fatal(err)
				}
				if got := servedUsers(api, []xray.UserOp{replacing}); len(got) != 0 {
					t.Errorf("served = %v although the replaced auth still works", got)
				}
			}
		})
	}
}
