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

// hysteriaTestInbound also returns the certificate hash its clients have to pin. Loading it
// once stops the core's reload goroutine, which races the handshake under -race.
func hysteriaTestInbound(t *testing.T) (*model.Inbound, string) {
	t.Helper()
	certificate, key := writeTestCertificate(t)
	raw, err := os.ReadFile(certificate)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	pin := sha256.Sum256(block.Bytes)
	return &model.Inbound{
		Tag: "hysteria-live", Listen: "127.0.0.1", Port: testport.UDP(t), Protocol: model.Hysteria, Enable: true,
		StreamSettings: `{"network":"hysteria","security":"tls","hysteriaSettings":{"version":2},"tlsSettings":{"certificates":[{"certificateFile":` +
			strconv.Quote(certificate) + `,"keyFile":` + strconv.Quote(key) + `,"oneTimeLoading":true}]}}`,
	}, hex.EncodeToString(pin[:])
}

func hysteriaTestSettings(t *testing.T, clients ...map[string]any) string {
	t.Helper()
	return string(mustJSON(t, map[string]any{"version": 2, "clients": clients}))
}

// openHysteriaSession logs in through a client core of its own and returns one stream of it.
func openHysteriaSession(t *testing.T, ib *model.Inbound, pin, auth string) net.Conn {
	t.Helper()
	_, target, _ := net.SplitHostPort(startTuicRouteMarker(t, "ready"))
	port := freeLoopbackPort(t)
	client := isolationConfig(t, xray.InboundConfig{
		Tag: "stream", Protocol: "tunnel", Listen: mustJSON(t, "127.0.0.1"), Port: port,
		Settings: []byte(`{"rewriteAddress":"127.0.0.1","rewritePort":` + target + `}`),
	})
	client.OutboundConfigs = fmt.Appendf(nil, `[{"tag":"server","protocol":"hysteria","settings":{"version":2,"address":"127.0.0.1","port":%d},
		"streamSettings":{"network":"hysteria","security":"tls","hysteriaSettings":{"version":2,"auth":%q},
		"tlsSettings":{"serverName":"golden-fixture.test","pinnedPeerCertSha256":%q}}}]`, ib.Port, auth, pin)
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

// Sending the core a client it already serves left an added client's session running after
// the client was removed (#7923), and cut the session of an edited one.
func TestHotApplyLeavesAServedHysteriaClientAlone(t *testing.T) {
	seed := map[string]any{"email": "seed@test", "auth": "seed-auth"}
	wanted := map[string]any{"email": "client@test", "auth": "client-auth"}
	for _, tc := range []struct {
		name     string
		launched []map[string]any
	}{
		{"added at runtime", []map[string]any{seed}},
		{"edited at runtime", []map[string]any{seed, {"email": "client@test", "auth": "previous-auth"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ib, pin := hysteriaTestInbound(t)
			ib.Settings = hysteriaTestSettings(t, tc.launched...)
			base := isolationConfig(t)
			_, process, local := localRuntimeOnCore(t, withInbound(base, ib))
			if err := local.RemoveUser(t.Context(), ib, "client@test"); err != nil {
				t.Fatal(err)
			}
			if err := local.AddUser(t.Context(), ib, wanted); err != nil {
				t.Fatal(err)
			}
			session := openHysteriaSession(t, ib, pin, "client-auth")
			if err := exchangeOverSession(session); err != nil {
				t.Fatalf("log in: %v", err)
			}

			ib.Settings = hysteriaTestSettings(t, seed, wanted)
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

// Skipping any other client would leave it without its new auth or level.
func TestServedHysteriaUsersHoldTheWantedAuthAlone(t *testing.T) {
	ib, _ := hysteriaTestInbound(t)
	ib.Settings = hysteriaTestSettings(
		t,
		map[string]any{"email": "same@test", "auth": "same-auth"},
		map[string]any{"email": "changed@test", "auth": "changed-old"},
		map[string]any{"email": "both@test", "auth": "both-old"},
		map[string]any{"email": "level@test", "auth": "level-auth", "level": 1},
		map[string]any{"email": "leveled@test", "auth": "leveled-auth", "level": 1},
	)
	api := startIsolationCore(t, withInbound(isolationConfig(t), ib))
	if err := api.AddUser("hysteria", ib.Tag, map[string]any{"email": "both@test", "auth": "both-new"}); err != nil {
		t.Fatal(err)
	}
	wants := func(tag, email, auth string) xray.UserOp {
		return xray.UserOp{Tag: tag, Protocol: "hysteria", Email: email, User: map[string]any{"email": email, "auth": auth}}
	}
	leveled := wants(ib.Tag, "leveled@test", "leveled-auth")
	leveled.User["level"] = json.Number("1")
	got := servedHysteriaUsers(api, []xray.UserOp{
		wants(ib.Tag, "same@test", "same-auth"),
		wants(ib.Tag, "changed@test", "changed-new"),
		wants(ib.Tag, "both@test", "both-new"),
		wants(ib.Tag, "absent@test", "absent-auth"),
		wants("unlisted-inbound", "same@test", "same-auth"),
		wants(ib.Tag, "level@test", "level-auth"),
		leveled,
	})
	if want := map[taggedEmail]bool{{ib.Tag, "same@test"}: true, {ib.Tag, "leveled@test"}: true}; !maps.Equal(got, want) {
		t.Fatalf("served = %v, want %v", got, want)
	}
}
