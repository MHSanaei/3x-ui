package model

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestRuntimeInboundTrafficIdentitiesStayOutOfPublicConfig(t *testing.T) {
	for _, protocol := range []Protocol{VLESS, VMESS, Trojan, Shadowsocks, Hysteria, WireGuard, MASQUE, HTTP, Mixed} {
		t.Run(string(protocol), func(t *testing.T) {
			const settings = `{"clients":[{"id":"unchanged","email":"shared","password":"same","auth":"same","enable":true,"publicKey":"key","allowedIPs":["10.0.0.2/32"]}]}`
			inbound := &Inbound{Id: 7, Protocol: protocol, Settings: settings}
			public := inbound.GenXrayInboundConfig()
			runtime := inbound.GenXrayRuntimeInboundConfig()
			var users struct {
				Clients []struct{ Email string } `json:"clients"`
				Peers   []struct{ Email string } `json:"peers"`
			}
			if err := json.Unmarshal(runtime.Settings, &users); err != nil {
				t.Fatal(err)
			}
			if protocol == MASQUE || protocol == HTTP || protocol == Mixed {
				if !bytes.Equal(public.Settings, runtime.Settings) {
					t.Fatalf("unmanaged protocol login changed: %s", runtime.Settings)
				}
				if runtime.TrafficInboundID != 0 || inbound.ScopedTrafficEmail("shared") != "shared" {
					t.Fatal("an unscoped login was marked as a generated traffic identity")
				}
				return
			}
			peers := users.Clients
			if protocol == WireGuard {
				peers = users.Peers
			}
			if len(peers) != 1 {
				t.Fatalf("runtime config lacks client: %s", runtime.Settings)
			}
			if id, email := xray.SplitScopedClientEmail(peers[0].Email); id != 7 || email != "shared" {
				t.Fatalf("wrong runtime identity: %q", peers[0].Email)
			}
			if bytes.Contains(public.Settings, []byte(peers[0].Email)) || inbound.Settings != settings {
				t.Fatalf("runtime email leaked into the public settings")
			}
		})
	}
}
