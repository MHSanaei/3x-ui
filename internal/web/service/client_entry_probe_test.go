package service

import (
	"errors"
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

// inboundQuerySelectsSettings reports whether a SELECT on inbounds fetches the
// whole row or the settings column.
func inboundQuerySelectsSettings(sql string) bool {
	selectList, _, found := strings.Cut(strings.ToLower(sql), " from ")
	if !found || !strings.HasPrefix(selectList, "select ") {
		return false
	}
	cols := strings.TrimPrefix(strings.TrimPrefix(selectList, "select "), "distinct ")
	for col := range strings.SplitSeq(cols, ",") {
		col = strings.TrimSpace(col)
		col, _, _ = strings.Cut(col, " ")
		if idx := strings.LastIndexByte(col, '.'); idx >= 0 {
			col = col[idx+1:]
		}
		col = strings.Trim(col, `"`+"`")
		if col == "*" || col == "settings" {
			return true
		}
	}
	return false
}

// countInboundSettingsReads counts inbound reads that load either the whole row
// or the settings column.
func countInboundSettingsReads(t *testing.T) *atomic.Int32 {
	t.Helper()
	reads := new(atomic.Int32)
	err := database.GetDB().Callback().Query().After("gorm:query").Register("test:inbound_settings_reads", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && inboundQuerySelectsSettings(tx.Statement.SQL.String()) {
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

func probeClientsByEmail(t *testing.T, inboundID int) (map[string]model.Client, *model.Inbound) {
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

// requireProbeClients checks the target client is present with wantTgID and its
// sibling and unmodelled settings stayed untouched.
func requireProbeClients(t *testing.T, inboundID int, wantTgID int64) *model.Inbound {
	t.Helper()
	clients, inbound := probeClientsByEmail(t, inboundID)
	target, ok := clients[probeEmail]
	if !ok {
		t.Fatalf("inbound %d: target client %s missing", inboundID, probeEmail)
	}
	if target.TgID != wantTgID {
		t.Fatalf("inbound %d: tgId = %d, want %d", inboundID, target.TgID, wantTgID)
	}
	sibling, ok := clients["other@test"]
	if !ok {
		t.Fatalf("inbound %d: sibling client other@test missing", inboundID)
	}
	if sibling.LimitIP != 7 || sibling.TgID != 0 {
		t.Fatalf("inbound %d: sibling = %+v, want it untouched", inboundID, sibling)
	}
	if !strings.Contains(inbound.Settings, `"note":"keep"`) && !strings.Contains(inbound.Settings, `"note": "keep"`) {
		t.Fatalf("inbound %d lost a field the panel does not model: %s", inboundID, inbound.Settings)
	}
	return inbound
}

func createProbeTraffic(t *testing.T, inboundID int, email string) *xray.ClientTraffic {
	t.Helper()
	traffic := &xray.ClientTraffic{InboundId: inboundID, Email: email, Enable: true}
	if err := database.GetDB().Create(traffic).Error; err != nil {
		t.Fatal(err)
	}
	return traffic
}

// The Telegram setter's traffic-id lookup needs only the inbound identity, not
// its settings; loading the full row there would add one read per call.
func TestSetTelegramUserIDReadsEachInboundRowOnce(t *testing.T) {
	setupProbeDB(t)
	first, second := probeInbound(t, 52451), probeInbound(t, 52452)
	traffic := createProbeTraffic(t, first.Id, probeEmail)
	reads := countInboundRowReads(t)

	if _, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 4242); err != nil {
		t.Fatalf("SetClientTelegramUserID: %v", err)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("whole-row inbound reads = %d, want one per inbound", got)
	}
	requireProbeClients(t, first.Id, 4242)
	requireProbeClients(t, second.Id, 4242)
}

// A stale client_traffics.inbound_id still resolves through the authoritative
// client_inbounds link by email.
func TestSetTelegramUserIDStalePointerRecoversThroughLink(t *testing.T) {
	setupProbeDB(t)
	first, second := probeInbound(t, 52453), probeInbound(t, 52454)
	traffic := createProbeTraffic(t, 990001, probeEmail)
	reads := countInboundRowReads(t)

	if _, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 4242); err != nil {
		t.Fatalf("SetClientTelegramUserID: %v", err)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("whole-row inbound reads = %d, want one per inbound", got)
	}
	requireProbeClients(t, first.Id, 4242)
	requireProbeClients(t, second.Id, 4242)
}

// A missing traffic row is the caller's "Inbound Not Found For Traffic ID"
// error and leaves every inbound untouched.
func TestSetTelegramUserIDMissingTrafficRow(t *testing.T) {
	setupProbeDB(t)
	inbound := probeInbound(t, 52455)
	beforeInbound := requireProbeClients(t, inbound.Id, 0)
	reads := countInboundSettingsReads(t)

	_, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, 990002, 4242)
	if want := "Inbound Not Found For Traffic ID: 990002"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("setter error = %v, want %q", err, want)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("settings-bearing inbound reads = %d, want none", got)
	}
	if afterInbound := requireProbeClients(t, inbound.Id, 0); afterInbound.Settings != beforeInbound.Settings {
		t.Fatalf("settings changed on failed lookup")
	}
}

// A traffic row pointing at a deleted inbound with no client_inbounds link
// keeps the gorm record-not-found error and touches nothing.
func TestSetTelegramUserIDMissingInboundWithoutLink(t *testing.T) {
	setupProbeDB(t)
	inbound := probeInbound(t, 52456)
	beforeInbound := requireProbeClients(t, inbound.Id, 0)
	traffic := createProbeTraffic(t, 990003, "nobody@test")
	reads := countInboundSettingsReads(t)

	_, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 4242)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("setter error = %v, want gorm.ErrRecordNotFound", err)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("settings-bearing inbound reads = %d, want none", got)
	}
	if afterInbound := requireProbeClients(t, inbound.Id, 0); afterInbound.Settings != beforeInbound.Settings {
		t.Fatalf("settings changed on failed lookup")
	}
}

// A stale traffic pointer whose client_inbounds fallback also points at a
// missing inbound keeps gorm.ErrRecordNotFound without reading settings.
func TestSetTelegramUserIDDanglingFallbackLink(t *testing.T) {
	setupProbeDB(t)
	intact := probeInbound(t, 52459)
	beforeInbound := requireProbeClients(t, intact.Id, 0)

	danglingSettings := `{"clients":[{"email":"dangling@test","id":"ce8d33df-3a64-4f10-8f9b-91c3a8e0c555","enable":true,"subId":"sub-dangling"}],"decryption":"none"}`
	gone := mkInbound(t, 52460, model.VLESS, danglingSettings)
	clients, err := (&InboundService{}).GetClients(gone)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, gone.Id, clients); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Exec("DELETE FROM inbounds WHERE id = ?", gone.Id).Error; err != nil {
		t.Fatal(err)
	}
	traffic := createProbeTraffic(t, 990004, "dangling@test")
	reads := countInboundSettingsReads(t)

	_, err = (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 4242)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("setter error = %v, want gorm.ErrRecordNotFound", err)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("settings-bearing inbound reads = %d, want none", got)
	}
	if afterInbound := requireProbeClients(t, intact.Id, 0); afterInbound.Settings != beforeInbound.Settings {
		t.Fatalf("settings changed on failed lookup")
	}
}

// Unbinding (tgId=0) after a bind takes the same lightweight path.
func TestSetTelegramUserIDUnbindKeepsReadsLightweight(t *testing.T) {
	setupProbeDB(t)
	first, second := probeInbound(t, 52457), probeInbound(t, 52458)
	traffic := createProbeTraffic(t, first.Id, probeEmail)
	reads := countInboundRowReads(t)

	if _, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 4242); err != nil {
		t.Fatalf("bind: %v", err)
	}
	requireProbeClients(t, first.Id, 4242)
	requireProbeClients(t, second.Id, 4242)

	reads.Store(0)
	if _, err := (&ClientService{}).SetClientTelegramUserID(&InboundService{}, traffic.Id, 0); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("whole-row inbound reads = %d, want one per inbound", got)
	}
	requireProbeClients(t, first.Id, 0)
	requireProbeClients(t, second.Id, 0)
}
