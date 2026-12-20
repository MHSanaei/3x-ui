package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The #7343 split-tunnel list: many prefixes, IPv4 and IPv6, comma separated.
const splitTunnelAllowedIPs = "0.0.0.0/5, 8.0.0.0/7, 11.0.0.0/8, 172.0.0.0/12, 192.169.0.0/16, ::/0"

const wgClientAllowedIPsSecret = "QGVlb2dXc1ZTWGw0ZXBzZndsWmtMaUM5MUlNYjBHWFdYbz0="

func wireguardSettingsWithClientAllowedIPs(value string) string {
	return `{"clients":[],"secretKey":"` + wgClientAllowedIPsSecret + `","clientAllowedIPs":` + strconv.Quote(value) + `}`
}

func amneziaWGSettingsWithClientAllowedIPs(t *testing.T, tag, value string) string {
	t.Helper()
	return strings.Replace(awgRelayWindowSettings(t, tag), `"subnetCidr":24`,
		`"subnetCidr":24,"clientAllowedIPs":`+strconv.Quote(value), 1)
}

// A bad entry reaches every downloaded .conf and QR, where wg-quick refuses the
// whole file, so the save must fail instead (#7343, #7072).
func TestAddInboundValidatesClientAllowedIPs(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantErr string
	}{
		{"hostname", "10.0.0.0/8, vpn.example.com", `clientAllowedIPs: invalid entry "vpn.example.com"`},
		{"empty entry", "10.0.0.0/8,,::/0", `clientAllowedIPs: invalid entry ""`},
		{"scoped IPv6 wg-quick cannot parse", "10.0.0.0/8, fe80::1%eth0", `clientAllowedIPs: invalid entry "fe80::1%eth0"`},
		{"line break re-opens [Interface]", "0.0.0.0/0\nPostUp = touch /tmp/pwned", "control characters are not allowed"},
		{"trailing line break", "0.0.0.0/0\n", "control characters are not allowed"},
	}
	for _, protocol := range []model.Protocol{model.WireGuard, model.AmneziaWG} {
		for i, tc := range cases {
			t.Run(string(protocol)+"/"+tc.name, func(t *testing.T) {
				setupConflictDB(t)
				tag := "cai-" + string(protocol) + strconv.Itoa(i)
				settings := wireguardSettingsWithClientAllowedIPs(tc.value)
				if protocol == model.AmneziaWG {
					settings = amneziaWGSettingsWithClientAllowedIPs(t, tag, tc.value)
				}
				_, _, err := (&InboundService{}).AddInbound(&model.Inbound{
					UserId: 1, Tag: tag, Enable: true, Listen: "0.0.0.0", Port: 51820,
					Protocol: protocol, Settings: settings,
				})
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("AddInbound error = %v, want one containing %q", err, tc.wantErr)
				}
			})
		}
	}
}

// AmneziaWG re-marshals its settings through amneziawg.ServerSettings on save,
// which silently drops any key the struct does not declare.
func TestAmneziaWGClientAllowedIPsSurvivesSave(t *testing.T) {
	setupConflictDB(t)
	created, _, err := (&InboundService{}).AddInbound(&model.Inbound{
		UserId: 1, Tag: "awg-split", Enable: true, Listen: "0.0.0.0", Port: 51821,
		Protocol: model.AmneziaWG, Settings: amneziaWGSettingsWithClientAllowedIPs(t, "awg-split", splitTunnelAllowedIPs),
	})
	if err != nil {
		t.Fatalf("AddInbound: %v", err)
	}
	var stored struct {
		Server struct {
			ClientAllowedIPs string `json:"clientAllowedIPs"`
		} `json:"server"`
	}
	if err := json.Unmarshal([]byte(created.Settings), &stored); err != nil {
		t.Fatalf("stored settings: %v", err)
	}
	if stored.Server.ClientAllowedIPs != splitTunnelAllowedIPs {
		t.Fatalf("stored clientAllowedIPs = %q, want %q", stored.Server.ClientAllowedIPs, splitTunnelAllowedIPs)
	}
}

// The clients page renders WireGuard .conf files from InboundOption alone.
func TestGetInboundOptionsCarriesWireguardClientAllowedIPs(t *testing.T) {
	setupConflictDB(t)
	created, _, err := (&InboundService{}).AddInbound(&model.Inbound{
		UserId: 1, Tag: "wg-split", Enable: true, Listen: "0.0.0.0", Port: 51822,
		Protocol: model.WireGuard, Settings: wireguardSettingsWithClientAllowedIPs(splitTunnelAllowedIPs),
	})
	if err != nil {
		t.Fatalf("AddInbound: %v", err)
	}
	options, err := (&InboundService{}).GetInboundOptions(1)
	if err != nil {
		t.Fatalf("GetInboundOptions: %v", err)
	}
	for _, o := range options {
		if o.Id == created.Id {
			if o.WgClientAllowedIPs != splitTunnelAllowedIPs {
				t.Fatalf("WgClientAllowedIPs = %q, want %q", o.WgClientAllowedIPs, splitTunnelAllowedIPs)
			}
			return
		}
	}
	t.Fatalf("inbound %d missing from options", created.Id)
}
