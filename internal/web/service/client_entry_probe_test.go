package service

import (
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	probeEmail    = "setter@test"
	probeSettings = `{"clients":[` +
		`{"email":"setter@test","id":"ce8d33df-3a64-4f10-8f9b-91c3a8e0c222","enable":true,"limitIp":1,"subId":"sub-setter","note":"keep"},` +
		`{"email":"other@test","id":"ce8d33df-3a64-4f10-8f9b-91c3a8e0c333","enable":true,"limitIp":7,"subId":"sub-other"}` +
		`],"decryption":"none"}`
)

func setupProbeDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("client_entry_probe")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
}

func probeInbound(t *testing.T, port int) *model.Inbound {
	t.Helper()
	inbound := mkInbound(t, port, model.VLESS, probeSettings)
	clients, err := (&InboundService{}).GetClients(inbound)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, clients); err != nil {
		t.Fatal(err)
	}
	return inbound
}

// countInboundRowReads counts the reads that load an inbound's whole row, client
// array included.
func countInboundRowReads(t *testing.T) *atomic.Int32 {
	t.Helper()
	reads := new(atomic.Int32)
	err := database.GetDB().Callback().Query().After("gorm:query").Register("test:inbound_row_reads", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && strings.HasPrefix(tx.Statement.SQL.String(), "SELECT *") {
			reads.Add(1)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return reads
}

func storedLimitIPs(t *testing.T, inboundID int) map[string]int {
	t.Helper()
	inbound, err := (&InboundService{}).GetInbound(inboundID)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := (&InboundService{}).GetClients(inbound)
	if err != nil {
		t.Fatal(err)
	}
	limits := make(map[string]int, len(clients))
	for _, client := range clients {
		limits[client.Email] = client.LimitIP
	}
	if !strings.Contains(inbound.Settings, `"note":"keep"`) && !strings.Contains(inbound.Settings, `"note": "keep"`) {
		t.Fatalf("inbound %d lost a field the panel does not model: %s", inboundID, inbound.Settings)
	}
	return limits
}

// A by-email setter patches one client per inbound. Loading each inbound's whole
// row to prepare the patch and again to apply it doubles the panel's largest read.
func TestFieldSetterByEmailReadsEachInboundRowOnce(t *testing.T) {
	setupProbeDB(t)
	first, second := probeInbound(t, 52401), probeInbound(t, 52402)
	reads := countInboundRowReads(t)

	if _, err := (&ClientService{}).ResetClientIpLimitByEmail(&InboundService{}, probeEmail, 3); err != nil {
		t.Fatalf("ResetClientIpLimitByEmail: %v", err)
	}

	if got := reads.Load(); got != 2 {
		t.Fatalf("whole-row inbound reads = %d, want one per inbound", got)
	}
	for _, inbound := range []*model.Inbound{first, second} {
		if got := storedLimitIPs(t, inbound.Id); got[probeEmail] != 3 || got["other@test"] != 7 {
			t.Fatalf("inbound %d limits = %v, want %s at 3 and the other client untouched", inbound.Id, got, probeEmail)
		}
	}
}

// Settings the database cannot parse must stop the whole setter before it writes
// anything, as they did when every inbound was decoded up front.
func TestFieldSetterByEmailStopsOnUnreadableSettings(t *testing.T) {
	setupProbeDB(t)
	healthy, broken := probeInbound(t, 52411), probeInbound(t, 52412)
	if err := database.GetDB().Exec("UPDATE inbounds SET settings = ? WHERE id = ?",
		`{"clients":[{"email":"setter@test"`, broken.Id).Error; err != nil {
		t.Fatal(err)
	}

	_, err := (&ClientService{}).ResetClientIpLimitByEmail(&InboundService{}, probeEmail, 3)
	if err == nil || err.Error() != "unexpected end of JSON input" {
		t.Fatalf("setter error = %v, want the settings decode error", err)
	}
	if got := storedLimitIPs(t, healthy.Id); got[probeEmail] != 1 {
		t.Fatalf("healthy inbound limit = %d, want it left at 1", got[probeEmail])
	}
}

// Two entries under one email are patched together, so a broken second one still
// stops the setter; taking only the first would quietly stop checking it.
func TestFieldSetterByEmailStillChecksEveryEntryOfAnEmail(t *testing.T) {
	setupProbeDB(t)
	inbound := probeInbound(t, 52431)
	duplicated := `{"clients":[` +
		`{"email":"setter@test","id":"ce8d33df-3a64-4f10-8f9b-91c3a8e0c222","enable":true,"limitIp":1,"subId":"sub-setter","note":"keep"},` +
		`{"email":"setter@test","id":"ce8d33df-3a64-4f10-8f9b-91c3a8e0c444","enable":true,"resetWeekday":9}` +
		`],"decryption":"none"}`
	if err := database.GetDB().Exec("UPDATE inbounds SET settings = ? WHERE id = ?", duplicated, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}

	_, err := (&ClientService{}).ResetClientIpLimitByEmail(&InboundService{}, probeEmail, 3)
	if want := "client resetWeekday must be between 0 and 7, got: 9"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("setter error = %v, want %q from the second entry", err, want)
	}
	stored, err := (&InboundService{}).GetInbound(inbound.Id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Settings != duplicated {
		t.Fatalf("settings = %s, want them left as they were", stored.Settings)
	}
}

func storedClientsByEmail(t *testing.T, inboundID int) (map[string]model.Client, *model.Inbound) {
	t.Helper()
	inbound, err := (&InboundService{}).GetInbound(inboundID)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := (&InboundService{}).GetClients(inbound)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]model.Client, len(clients))
	for _, client := range clients {
		out[client.Email] = client
	}
	return out, inbound
}

func assertProbeSiblingsKept(t *testing.T, inbound *model.Inbound, clients map[string]model.Client) {
	t.Helper()
	if other := clients["other@test"]; other.LimitIP != 7 || other.Email != "other@test" {
		t.Fatalf("inbound %d sibling = %+v, want other@test untouched", inbound.Id, other)
	}
	if !strings.Contains(inbound.Settings, `"note":"keep"`) && !strings.Contains(inbound.Settings, `"note": "keep"`) {
		t.Fatalf("inbound %d lost a field the panel does not model: %s", inbound.Id, inbound.Settings)
	}
}

// Every single-field by-email setter prepares its patch from the client entry
// alone; only the authoritative update under the lock loads each inbound row.
func TestByEmailSettersReadEachInboundRowOnce(t *testing.T) {
	const expiry = int64(1800000000123)
	const totalGB = 2
	cases := []struct {
		name  string
		port  int
		apply func(*ClientService, *InboundService) error
		check func(*testing.T, model.Client)
	}{
		{
			name: "expiry",
			port: 52441,
			apply: func(s *ClientService, is *InboundService) error {
				_, err := s.ResetClientExpiryTimeByEmail(is, probeEmail, expiry)
				return err
			},
			check: func(t *testing.T, c model.Client) {
				if c.ExpiryTime != expiry {
					t.Fatalf("expiryTime = %d, want %d", c.ExpiryTime, expiry)
				}
			},
		},
		{
			name: "traffic limit",
			port: 52443,
			apply: func(s *ClientService, is *InboundService) error {
				_, err := s.ResetClientTrafficLimitByEmail(is, probeEmail, totalGB)
				return err
			},
			check: func(t *testing.T, c model.Client) {
				if want := int64(totalGB) * 1024 * 1024 * 1024; c.TotalGB != want {
					t.Fatalf("totalGB = %d, want %d", c.TotalGB, want)
				}
			},
		},
		{
			name: "enable",
			port: 52445,
			apply: func(s *ClientService, is *InboundService) error {
				_, _, err := s.SetClientEnableByEmail(is, probeEmail, false)
				return err
			},
			check: func(t *testing.T, c model.Client) {
				if c.Enable {
					t.Fatal("enable = true, want false")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupProbeDB(t)
			first, second := probeInbound(t, tc.port), probeInbound(t, tc.port+1)
			reads := countInboundRowReads(t)

			if err := tc.apply(&ClientService{}, &InboundService{}); err != nil {
				t.Fatalf("%s setter: %v", tc.name, err)
			}
			if got := reads.Load(); got != 2 {
				t.Fatalf("whole-row inbound reads = %d, want one authoritative read per inbound", got)
			}
			for _, inbound := range []*model.Inbound{first, second} {
				clients, stored := storedClientsByEmail(t, inbound.Id)
				tc.check(t, clients[probeEmail])
				assertProbeSiblingsKept(t, stored, clients)
			}
		})
	}
}

// The Telegram setter's traffic-id lookup needs only the inbound identity, not
// its settings; loading the full row there would add one read per call.
func TestSetTelegramUserIDReadsEachInboundRowOnce(t *testing.T) {
	setupProbeDB(t)
	first, second := probeInbound(t, 52451), probeInbound(t, 52452)
	traffic := &xray.ClientTraffic{InboundId: first.Id, Email: probeEmail, Enable: true}
	if err := database.GetDB().Create(traffic).Error; err != nil {
		t.Fatal(err)
	}
	reads := countInboundRowReads(t)

	if _, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 4242); err != nil {
		t.Fatalf("SetClientTelegramUserID: %v", err)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("whole-row inbound reads = %d, want one authoritative read per inbound", got)
	}
	for _, inbound := range []*model.Inbound{first, second} {
		clients, stored := storedClientsByEmail(t, inbound.Id)
		if clients[probeEmail].TgID != 4242 {
			t.Fatalf("inbound %d tgId = %d, want 4242", inbound.Id, clients[probeEmail].TgID)
		}
		assertProbeSiblingsKept(t, stored, clients)
	}
}

func TestFieldSetterByEmailMissingClientLeavesInboundsUntouched(t *testing.T) {
	setupProbeDB(t)
	inbound := probeInbound(t, 52461)
	reads := countInboundRowReads(t)

	_, err := (&ClientService{}).ResetClientIpLimitByEmail(&InboundService{}, "missing@test", 3)
	if want := "Inbound Not Found For Email: missing@test"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("setter error = %v, want %q", err, want)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("whole-row inbound reads = %d, want none when the email is unknown", got)
	}
	clients, _ := storedClientsByEmail(t, inbound.Id)
	if clients[probeEmail].LimitIP != 1 {
		t.Fatalf("limitIp = %d, want it left at 1", clients[probeEmail].LimitIP)
	}
}
