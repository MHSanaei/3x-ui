package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// With both on, the core opens the port's UDP socket twice and the kernel splits the packets between
// them: half of the mKCP connections fail on Linux, all of them on macOS.
func TestShadowsocksCannotServeUDPTwiceOnOnePort(t *testing.T) {
	const (
		kcp     = `{"network":"kcp","security":"none","kcpSettings":{}}`
		refusal = "already uses the port for UDP"
	)
	inbound := func(network, stream string) *model.Inbound {
		return &model.Inbound{
			UserId: 1, Port: 46150, Protocol: model.Shadowsocks, StreamSettings: stream,
			Settings: `{"clients":[],"method":"aes-256-gcm","password":"p","network":"` + network + `"}`,
		}
	}
	for name, tc := range map[string]struct {
		network, stream string
		refused         bool
	}{
		"mKCP with both":       {"tcp,udp", kcp, true},
		"mKCP with TCP":        {"tcp", kcp, false},
		"mKCP with UDP":        {"udp", kcp, false},
		"WebSocket with both":  {"tcp,udp", `{"network":"ws","security":"none","wsSettings":{}}`, false},
		"no transport, no tls": {"tcp,udp", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			_, _, err := (&InboundService{}).AddInbound(inbound(tc.network, tc.stream))
			if refused := err != nil && strings.Contains(err.Error(), refusal); refused != tc.refused || (err != nil && !refused) {
				t.Fatalf("got error %v, want refused=%v", err, tc.refused)
			}
		})
	}

	// XHTTP over HTTP/3 needs a certificate to be added, so its verdict is read directly.
	h3 := `{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3"]},"xhttpSettings":{}}`
	if err := validateSingleUDPListener(inbound("tcp,udp", h3), nil); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("XHTTP over HTTP/3 with both: got %v", err)
	}

	t.Run("a stored one", func(t *testing.T) {
		setupConflictDB(t)
		s := &InboundService{}
		row, _, err := s.AddInbound(inbound("tcp", kcp))
		if err != nil {
			t.Fatal(err)
		}
		both := inbound("tcp,udp", kcp).Settings
		edit := *row
		edit.Settings = both
		if _, _, err := s.UpdateInbound(&edit); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("an edit that turns UDP on: got %v", err)
		}
		if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", row.Id).Update("settings", both).Error; err != nil {
			t.Fatal(err)
		}
		edit.Remark = "renamed"
		if _, _, err := s.UpdateInbound(&edit); err != nil {
			t.Fatalf("a row an older version stored has to stay editable: %v", err)
		}
	})

	// An older master has no such check, and a push the node refuses holds back every later one.
	t.Run("from the master", func(t *testing.T) {
		setupConflictDB(t)
		node := &InboundService{FromNodeSync: true}
		if _, _, err := node.AddInbound(inbound("tcp,udp", kcp)); err != nil {
			t.Fatal(err)
		}
		other := inbound("tcp,udp", "")
		other.Port = 46151
		row, _, err := node.AddInbound(other)
		if err != nil {
			t.Fatal(err)
		}
		edit := *row
		edit.StreamSettings = kcp
		if _, _, err := node.UpdateInbound(&edit); err != nil {
			t.Fatalf("an inbound the master moved to mKCP: %v", err)
		}
	})
}
