package service

import (
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
)

func carryCollisionSettings(mode string, primaryEnd, first, last int, enabled bool) string {
	return fmt.Sprintf(`{"server":{"transport":%q,"portEnd":%d},"carry":{"enabled":%t,"port":%d,"portEnd":%d,"password":"fixture-carry-password"}}`, mode, primaryEnd, enabled, first, last)
}

func TestTsubasaCarryReservations(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    portReservation
		present bool
	}{
		{``, portReservation{}, false},
		{`{}`, portReservation{}, false},
		{`{"carry":{"enabled":false,"port":15350,"password":"fixture-password"}}`, portReservation{portSpan{15350, 15350}, transportUDP}, true},
		{`{"carry":{"enabled":true,"port":15350,"portEnd":15381,"password":"fixture-password"}}`, portReservation{portSpan{15350, 15381}, transportUDP}, true},
		// Credentials/options are invalid, but the uniquely known UDP span remains reserved.
		{`{"carry":{"enabled":"bad","port":15350,"portEnd":15355,"password":null}}`, portReservation{portSpan{15350, 15355}, transportUDP}, true},
		{`{"carry":{"port":15350,"portEnd":15355,"unexpected":true}}`, portReservation{portSpan{15350, 15355}, transportUDP}, true},
		{`{"carry":null}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":{"port":15350,"portEnd":null}}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":{"port":15350,"portEnd":15382}}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":{"port":15350,"portEnd":"bad"}}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":{"port":15350,"Port":15360}}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":{"port":15350},"Carry":{"port":15360}}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":{"port":0}}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`{"carry":[]}`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
		{`invalid`, portReservation{portSpan{1, 65535}, transportTCP | transportUDP}, true},
	} {
		got, present := carryPortReservation(tc.raw)
		if got != tc.want || present != tc.present {
			t.Fatalf("settings %q got=%+v present=%v want=%+v/%v", tc.raw, got, present, tc.want, tc.present)
		}
	}
	ib := &model.Inbound{Protocol: model.Tsubasa, Port: 15300, Settings: carryCollisionSettings("faketcp", 15303, 15350, 15355, false)}
	if reservationAt(ib, 15302) != transportTCP || reservationAt(ib, 15352) != transportUDP || reservationAt(ib, 15320) != 0 {
		t.Fatal("primary and carry interval masks mixed or gap filled")
	}
	if inboundPortSpan(ib) != (portSpan{15300, 15303}) || inboundTransports(ib.Protocol, ib.StreamSettings, ib.Settings) != transportTCP {
		t.Fatal("primary summary/tag changed")
	}
}

func TestTsubasaCarryCollisionBothDirections(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	svc := &InboundService{}
	seedInboundConflict(t, "udp-holder", "0.0.0.0", 45104, model.Hysteria, `{}`, `{}`)
	seedInboundConflict(t, "tcp-holder", "0.0.0.0", 45105, model.VLESS, `{}`, `{}`)
	row := &model.Inbound{Protocol: model.Tsubasa, Tag: "carry-row", Port: 45000, Listen: "::", Settings: carryCollisionSettings("faketcp", 45003, 45102, 45107, false)}
	got, err := svc.checkPortConflict(row, 0)
	if err != nil || got == nil || got.Port != 45104 || got.Transports != transportUDP || got.Tag != "udp-holder" {
		t.Fatalf("new carry conflicts=%v err=%v", got, err)
	}
	row.Settings = carryCollisionSettings("faketcp", 45003, 45202, 45207, false)
	if got, err := svc.checkPortConflict(row, 0); err != nil || got != nil {
		t.Fatalf("gap incorrectly reserved: %v %v", got, err)
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(row).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		port     int
		protocol model.Protocol
		listen   string
		want     transportBits
	}{
		{45001, model.VLESS, "127.0.0.1", transportTCP},
		{45001, model.Hysteria, "127.0.0.1", 0},
		{45204, model.VLESS, "127.0.0.1", 0},
		{45204, model.Hysteria, "127.0.0.1", transportUDP},
		{45201, model.Hysteria, "127.0.0.1", 0},
		{45208, model.Hysteria, "127.0.0.1", 0},
		{45110, model.Hysteria, "127.0.0.1", 0},
	} {
		ib := &model.Inbound{Protocol: tc.protocol, Port: tc.port, Listen: tc.listen}
		got, err := svc.checkPortConflict(ib, 0)
		if err != nil || (tc.want == 0 && got != nil) || (tc.want != 0 && (got == nil || got.Port != tc.port || got.Transports != tc.want)) {
			t.Fatalf("%+v got=%v err=%v", tc, got, err)
		}
	}
	if got, err := svc.checkPortConflict(row, row.Id); err != nil || got != nil {
		t.Fatalf("own edit: %v %v", got, err)
	}
	// Both independent cross combinations: new primary vs saved carry, and
	// new carry vs saved primary; two carry intervals also overlap by UDP.
	for _, tc := range []struct {
		port, end, carry, carryEnd int
		mode                       string
		want                       int
	}{
		{45204, 45205, 45300, 45303, "udp", 45204},
		{45204, 45205, 45300, 45303, "faketcp", 0},
		{45300, 45303, 45206, 45210, "faketcp", 45206},
		{45300, 45303, 45001, 45002, "faketcp", 0},
	} {
		ib := &model.Inbound{Protocol: model.Tsubasa, Port: tc.port, Settings: carryCollisionSettings(tc.mode, tc.end, tc.carry, tc.carryEnd, true)}
		got, err := svc.checkPortConflict(ib, 0)
		if err != nil || (tc.want == 0 && got != nil) || (tc.want != 0 && (got == nil || got.Port != tc.want || got.Transports != transportUDP)) {
			t.Fatalf("%+v got=%v err=%v", tc, got, err)
		}
	}
	remote := &model.Inbound{Protocol: model.Hysteria, Port: 45204, NodeID: new(9)}
	if got, err := svc.checkPortConflict(remote, 0); err != nil || got != nil {
		t.Fatalf("remote scope: %v %v", got, err)
	}
	if err := db.Model(row).Update("listen", "127.0.0.2").Error; err != nil {
		t.Fatal(err)
	}
	if got, err := svc.checkPortConflict(&model.Inbound{Protocol: model.Hysteria, Port: 45204, Listen: "127.0.0.1"}, 0); err != nil || got != nil {
		t.Fatalf("different specific addresses: %v %v", got, err)
	}
	if err := db.Model(row).Updates(map[string]any{"listen": "::", "settings": `{"carry":{"port":"bad"}}`}).Error; err != nil {
		t.Fatal(err)
	}
	if got, err := svc.checkPortConflict(&model.Inbound{Protocol: model.VLESS, Port: 45999}, 0); err != nil || got == nil || got.Port != 45999 || got.Transports != transportTCP {
		t.Fatalf("unknown restored carry failed open: %v %v", got, err)
	}
}

func TestTsubasaCarryReservedTCPListeners(t *testing.T) {
	setupConflictDB(t)
	for _, port := range []int{reservedAPIPort(), amneziawgnet.EgressPort(), 2053, 2096} {
		ib := &model.Inbound{Protocol: model.Tsubasa, Port: 46000, Listen: "::", Settings: carryCollisionSettings("faketcp", 46003, port-1, port+1, false)}
		if got, err := (&InboundService{}).checkPortConflict(ib, 0); err != nil || got != nil {
			t.Fatalf("valid UDP carry must coexist with TCP-only reserved port %d: %v %v", port, got, err)
		}
	}
	db := database.GetDB()
	row := &model.Inbound{Protocol: model.Tsubasa, Tag: "carry-panel", Port: 46000, Enable: false, Settings: carryCollisionSettings("faketcp", 46003, 46100, 46104, false)}
	if err := db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(row).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	next := []panelListener{{name: webListenerName, port: 46102, bind: bindAddr{listen: "127.0.0.1"}}}
	if err := checkPanelListenersFreeFrom(db, nil, next); err != nil {
		t.Fatalf("valid carry blocked TCP panel: %v", err)
	}
	if err := db.Model(row).Update("settings", `{"carry":{"port":46100,"portEnd":null}}`).Error; err != nil {
		t.Fatal(err)
	}
	if err := checkPanelListenersFreeFrom(db, nil, next); err == nil || !strings.Contains(err.Error(), "46102") {
		t.Fatalf("malformed restored carry did not block new TCP bind: %v", err)
	}
}

func TestTsubasaCarryRelayConflictsBothDirections(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	seedInboundConflict(t, "awg-carry", "0.0.0.0", 51820, model.AmneziaWG, "", amneziawgRoutedSettings)
	seedInboundConflict(t, "tuic-carry", "0.0.0.0", 8443, model.TUIC, "", `{"clients":[{"uuid":"u","password":"p","email":"e"}]}`)
	for _, tc := range []struct {
		tag     string
		relay   func(int) int
		reverse func(*gorm.DB, int) (*portConflictDetail, error)
	}{
		{"awg-carry", amneziawgnet.SOCKSPortForInbound, checkAmneziawgnetSocksReverseConflict},
		{"tuic-carry", tuic.RelayPortForInbound, checkTuicRelayReverseConflict},
	} {
		var owner model.Inbound
		if err := db.Where("tag = ?", tc.tag).First(&owner).Error; err != nil {
			t.Fatal(err)
		}
		port := tc.relay(owner.Id)
		ib := &model.Inbound{Protocol: model.Tsubasa, Port: 47000, Listen: "::", Tag: "carry-" + tc.tag, Settings: carryCollisionSettings("faketcp", 47003, port-1, port+1, false)}
		got, err := (&InboundService{}).checkPortConflict(ib, 0)
		if err != nil || got == nil || got.InboundID != owner.Id || got.Port != port || got.Transports != transportUDP {
			t.Fatalf("relay %s forward=%v err=%v", tc.tag, got, err)
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(ib).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		got, err = tc.reverse(db, owner.Id)
		if err != nil || got == nil || got.InboundID != ib.Id || got.Port != port {
			t.Fatalf("relay %s reverse=%v err=%v", tc.tag, got, err)
		}
		if err := db.Delete(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestTsubasaCarryForwardedPortBothDirections(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	svc := &InboundService{}
	seedInboundConflict(t, "awg-carry-forward", "0.0.0.0", 51820, model.AmneziaWG, "", awgRelayWindowSettingsWithForward(t, "awg-carry-forward", "48104"))
	ib := &model.Inbound{Protocol: model.Tsubasa, Port: 48000, Listen: "127.0.0.2", Settings: carryCollisionSettings("faketcp", 48003, 48100, 48107, true)}
	got, err := svc.checkPortConflict(ib, 0)
	if err != nil || got == nil || got.Port != 48104 || got.Transports != transportUDP || got.ForwardedBy != "awg-carry-forward@relay-window" {
		t.Fatalf("carry forward=%v err=%v", got, err)
	}
	ib.Tag = "carry-forward"
	ib.Settings = carryCollisionSettings("faketcp", 48003, 48200, 48207, false)
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(ib).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	ctx, err := svc.loadPortConflictContext(db, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if hit := svc.checkForwardedPortsConflict(ctx, "48204"); !strings.Contains(hit, "carry-forward") || !strings.Contains(hit, "48204") {
		t.Fatalf("carry reverse=%q", hit)
	}
	if hit := svc.checkForwardedPortsConflict(ctx, "48208"); hit != "" {
		t.Fatalf("unclaimed port blocked: %q", hit)
	}
}

func TestTsubasaCarrySummaryConfigured(t *testing.T) {
	for _, tc := range []struct {
		raw         string
		first, last int
	}{
		{`{}`, 0, 0},
		{carryCollisionSettings("faketcp", 15303, 15350, 15350, false), 15350, 0},
		{carryCollisionSettings("faketcp", 15303, 15350, 15355, true), 15350, 15355},
		{carryCollisionSettings("faketcp", 15303, 15301, 15302, true), 0, 0},
		{`{"carry":{"enabled":true,"port":15350,"password":"short"}}`, 0, 0},
		{`{"carry":{"enabled":true,"port":15350,"password":"fixture-carry-password"},"clients":[{"password":"fixture-carry-password"}]}`, 0, 0},
		{`{"carry":{"enabled":true,"port":15350,"portEnd":null,"password":"fixture-carry-password"}}`, 0, 0},
	} {
		row := inboundSummaryMetadata(&model.Inbound{Protocol: model.Tsubasa, Port: 15300, Settings: tc.raw}, nil)
		var first, last int
		if row.TsubasaCarryPort != nil {
			first = *row.TsubasaCarryPort
		}
		if row.TsubasaCarryPortEnd != nil {
			last = *row.TsubasaCarryPortEnd
		}
		if first != tc.first || last != tc.last {
			t.Fatalf("%s got=%d/%d want=%d/%d", tc.raw, first, last, tc.first, tc.last)
		}
	}
}
