package service

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"

	"gorm.io/gorm"
)

func TestMtprotoRoutesThroughXray(t *testing.T) {
	cases := map[string]struct {
		ib   *model.Inbound
		want bool
	}{
		"routed":      {&model.Inbound{Protocol: model.MTProto, Settings: `{"routeThroughXray":true}`}, true},
		"off":         {&model.Inbound{Protocol: model.MTProto, Settings: `{"routeThroughXray":false}`}, false},
		"absent":      {&model.Inbound{Protocol: model.MTProto, Settings: `{}`}, false},
		"non-mtproto": {&model.Inbound{Protocol: model.VLESS, Settings: `{"routeThroughXray":true}`}, false},
		"bad json":    {&model.Inbound{Protocol: model.MTProto, Settings: `{nope`}, false},
		"nil":         {nil, false},
	}
	for name, c := range cases {
		if got := mtprotoRoutesThroughXray(c.ib); got != c.want {
			t.Fatalf("%s: got %v want %v", name, got, c.want)
		}
	}
}

func routeXrayPortOf(t *testing.T, settings string) int {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		t.Fatalf("settings not valid JSON: %v\n%s", err, settings)
	}
	return settingsRouteXrayPort(parsed)
}

func TestNormalizeMtprotoXrayPort(t *testing.T) {
	setupConflictDB(t)
	s := &InboundService{}

	// Non-mtproto inbounds are left alone.
	ib := &model.Inbound{Protocol: model.VLESS, Settings: `{"x":1}`}
	if err := s.normalizeMtprotoXrayPort(database.GetDB(), ib, ""); err != nil {
		t.Fatal(err)
	}
	if ib.Settings != `{"x":1}` {
		t.Fatalf("non-mtproto settings must be untouched, got %s", ib.Settings)
	}

	// Routing on with no existing port allocates a fresh one.
	ib = &model.Inbound{Protocol: model.MTProto, Settings: `{"routeThroughXray":true}`}
	if err := s.normalizeMtprotoXrayPort(database.GetDB(), ib, ""); err != nil {
		t.Fatal(err)
	}
	if p := routeXrayPortOf(t, ib.Settings); p <= 0 {
		t.Fatalf("a routed inbound must get a port, got %d", p)
	}

	// On update, the stored port wins over both a missing and a client-echoed
	// value — the backend owns it, so no churn and no client override.
	ib = &model.Inbound{Protocol: model.MTProto, Settings: `{"routeThroughXray":true,"routeXrayPort":99999}`}
	if err := s.normalizeMtprotoXrayPort(database.GetDB(), ib, `{"routeThroughXray":true,"routeXrayPort":51000}`); err != nil {
		t.Fatal(err)
	}
	if p := routeXrayPortOf(t, ib.Settings); p != 51000 {
		t.Fatalf("stored port must win, got %d", p)
	}

	// An already-present port (no old settings) is stable and not re-marshaled.
	const stable = `{"routeThroughXray":true,"routeXrayPort":52000}`
	ib = &model.Inbound{Protocol: model.MTProto, Settings: stable}
	if err := s.normalizeMtprotoXrayPort(database.GetDB(), ib, ""); err != nil {
		t.Fatal(err)
	}
	if ib.Settings != stable {
		t.Fatalf("stable settings must pass through untouched, got %s", ib.Settings)
	}

	// Turning routing off strips both the bridge port and the inert outbound.
	ib = &model.Inbound{Protocol: model.MTProto, Settings: `{"routeThroughXray":false,"routeXrayPort":53000,"outboundTag":"warp"}`}
	if err := s.normalizeMtprotoXrayPort(database.GetDB(), ib, ""); err != nil {
		t.Fatal(err)
	}
	if p := routeXrayPortOf(t, ib.Settings); p != 0 {
		t.Fatalf("disabling routing must drop the port, got %d", p)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(ib.Settings), &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed["outboundTag"]; ok {
		t.Fatalf("disabling routing must drop the inert outbound tag, got %s", ib.Settings)
	}
}

// A clone or an import posts the settings of another inbound, its bridge port included. Two bridges
// on one port keep Xray from starting.
func TestRoutedMtprotoInboundsDoNotShareABridgePort(t *testing.T) {
	setupConflictDB(t)
	s := &InboundService{}
	const settings = `{"clients":[],"routeThroughXray":true,"routeXrayPort":%d}`
	add := func(port, bridge int) *model.Inbound {
		t.Helper()
		ib, _, err := s.AddInbound(&model.Inbound{
			UserId: 1, Port: port, Protocol: model.MTProto, Settings: fmt.Sprintf(settings, bridge),
		})
		if err != nil {
			t.Fatal(err)
		}
		return ib
	}

	source := add(46150, 51234)
	if p := routeXrayPortOf(t, source.Settings); p != 51234 {
		t.Fatalf("a free posted port must be kept, got %d", p)
	}
	for id, protocol := range map[int]model.Protocol{810: model.TUIC, 820: model.AmneziaWG} {
		row := &model.Inbound{Id: id, Tag: string(protocol), Port: 46100 + id, Protocol: protocol, Settings: `{"clients":[]}`}
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for name, bridge := range map[string]int{
		"bridge of another inbound":      51234,
		"public port of another inbound": 46150,
		"relay port of a TUIC inbound":   tuic.RelayPortForInbound(810),
		"relay port of an AWG inbound":   amneziawgnet.SOCKSPortForInbound(820),
	} {
		clone := add(46151, bridge)
		if p := routeXrayPortOf(t, clone.Settings); p <= 0 || p == bridge {
			t.Fatalf("%s: the added inbound got bridge port %d", name, p)
		}
		if _, err := s.DelInbound(clone.Id); err != nil {
			t.Fatal(err)
		}
	}

	// A pair stored before this check is separated by the next edit of either one.
	pair := add(46152, 0)
	if err := database.GetDB().Model(pair).Update("settings", fmt.Sprintf(settings, 51234)).Error; err != nil {
		t.Fatal(err)
	}
	edit, err := s.GetInbound(pair.Id)
	if err != nil {
		t.Fatal(err)
	}
	edited, _, err := s.UpdateInbound(edit)
	if err != nil {
		t.Fatal(err)
	}
	if p := routeXrayPortOf(t, edited.Settings); p <= 0 || p == 51234 {
		t.Fatalf("the edited inbound still has bridge port %d", p)
	}
}

// The panel picks the bridge port and shows it nowhere, so another inbound can be given the same one.
// Xray then refuses the whole config, or does not start.
func TestAnInboundCannotTakeAnMtprotoBridgePort(t *testing.T) {
	setupConflictDB(t)
	s := &InboundService{}
	const bridge = 51234
	source, _, err := s.AddInbound(&model.Inbound{
		UserId: 1, Port: 46150, Protocol: model.MTProto, Remark: "tg",
		Settings: fmt.Sprintf(`{"clients":[],"routeThroughXray":true,"routeXrayPort":%d}`, bridge),
	})
	if err != nil {
		t.Fatal(err)
	}
	vless := func(port int) *model.Inbound {
		return &model.Inbound{UserId: 1, Port: port, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`}
	}
	want := fmt.Sprintf("port %d (tcp) already used by inbound 'tg' (#%d) on 127.0.0.1", bridge, source.Id)
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got error %v, want %q", what, err, want)
		}
	}

	_, _, err = s.AddInbound(vless(bridge))
	refused("add", err)

	other, _, err := s.AddInbound(vless(46151))
	if err != nil {
		t.Fatal(err)
	}
	other.Port = bridge
	_, _, err = s.UpdateInbound(other)
	refused("edit", err)

	elsewhere := vless(bridge)
	elsewhere.Listen = "192.0.2.1"
	udp := vless(bridge)
	udp.StreamSettings = `{"network":"kcp","security":"none","kcpSettings":{}}`
	for name, free := range map[string]*model.Inbound{"another address": elsewhere, "UDP": udp} {
		if conflict, err := s.checkPortConflict(free, 0); err != nil || conflict != nil {
			t.Fatalf("%s does not collide with the bridge: %v, %v", name, conflict, err)
		}
	}

	// With routing switched off the port is stored nowhere and free again.
	source.Settings = `{"clients":[],"routeThroughXray":false}`
	if _, _, err := s.UpdateInbound(source); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddInbound(vless(bridge)); err != nil {
		t.Fatalf("the port of a removed bridge is still refused: %v", err)
	}
}

// v3.13.5 stored a clone disabled and on its source's bridge port. Switching it on is all the admin does.
func TestEnablingAnMtprotoInboundSeparatesItsBridge(t *testing.T) {
	setupConflictDB(t)
	s := &InboundService{}
	const routed = `{"clients":[],"routeThroughXray":true,"routeXrayPort":51234}`
	var clone *model.Inbound
	for port, enable := range map[int]bool{46150: true, 46151: false} {
		row := &model.Inbound{
			UserId: 1, Port: port, Tag: fmt.Sprintf("in-%d-tcp", port), Protocol: model.MTProto, Settings: routed,
		}
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Model(row).Update("enable", enable).Error; err != nil {
			t.Fatal(err)
		}
		if !enable {
			clone = row
		}
	}
	if _, err := s.SetInboundEnable(clone.Id, true); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetInbound(clone.Id)
	if err != nil {
		t.Fatal(err)
	}
	if p := routeXrayPortOf(t, stored.Settings); !stored.Enable || p <= 0 || p == 51234 {
		t.Fatalf("enabled=%v with bridge port %d, want it on and off its source's port", stored.Enable, p)
	}
}

// An AmneziaWG forward listens on every interface, so whichever of the two binds second gets nothing.
func TestMtprotoBridgeAndAmneziaWGForwardDoNotShareAPort(t *testing.T) {
	const port = 51234
	bridge := func() *model.Inbound {
		return &model.Inbound{
			UserId: 1, Port: 46150, Protocol: model.MTProto, Enable: true, Remark: "tg",
			Settings: fmt.Sprintf(`{"clients":[],"routeThroughXray":true,"routeXrayPort":%d}`, port),
		}
	}
	forward := func(t *testing.T) *model.Inbound {
		return &model.Inbound{
			UserId: 1, Port: 51820, Protocol: model.AmneziaWG, Enable: true, Tag: "awg-fwd",
			Settings: awgRelayWindowSettingsWithForward(t, "awg-fwd", strconv.Itoa(port)),
		}
	}
	s := &InboundService{}

	t.Run("a forward on a bridge", func(t *testing.T) {
		setupConflictDB(t)
		if _, _, err := s.AddInbound(bridge()); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.AddInbound(forward(t))
		want := fmt.Sprintf("forwardedPorts collides with inbound 'tg' (#1)'s own internal relay port (%d)", port)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got error %v, want %q", err, want)
		}
	})
	t.Run("a bridge on a forward", func(t *testing.T) {
		setupConflictDB(t)
		if _, _, err := s.AddInbound(forward(t)); err != nil {
			t.Fatal(err)
		}
		added, _, err := s.AddInbound(bridge())
		if err != nil {
			t.Fatal(err)
		}
		if p := routeXrayPortOf(t, added.Settings); p <= 0 || p == port {
			t.Fatalf("the bridge got port %d, which a peer forwards", p)
		}
	})
}

// A TUIC or AmneziaWG inbound gets a loopback port from its id, which a bridge may hold already.
func TestARelayPortOnAnMtprotoBridgeIsRefused(t *testing.T) {
	for name, check := range map[string]struct {
		port  int
		check func(*gorm.DB, int) (*portConflictDetail, error)
	}{
		"tuic":      {tuic.RelayPortForInbound(77), checkTuicRelayReverseConflict},
		"amneziawg": {amneziawgnet.SOCKSPortForInbound(77), checkAmneziawgnetSocksReverseConflict},
	} {
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			bridge, _, err := (&InboundService{}).AddInbound(&model.Inbound{
				UserId: 1, Port: 46150, Protocol: model.MTProto,
				Settings: fmt.Sprintf(`{"clients":[],"routeThroughXray":true,"routeXrayPort":%d}`, check.port),
			})
			if err != nil {
				t.Fatal(err)
			}
			conflict, err := check.check(database.GetDB(), 77)
			if err != nil {
				t.Fatal(err)
			}
			if conflict == nil || conflict.InboundID != bridge.Id || conflict.Port != check.port || !conflict.Relay {
				t.Fatalf("got conflict %+v, want relay port %d held by inbound %d", conflict, check.port, bridge.Id)
			}
		})
	}
}

func TestFillProtocolDefaultsMtproto(t *testing.T) {
	cs := &ClientService{}
	ib := &model.Inbound{Protocol: model.MTProto, Settings: `{"fakeTlsDomain":"example.com"}`}

	c := &model.Client{Email: "u"}
	if err := cs.fillProtocolDefaults(c, ib); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Secret, "ee") || !strings.HasSuffix(c.Secret, hex.EncodeToString([]byte("example.com"))) {
		t.Fatalf("mtproto client should get a FakeTLS secret fronting the inbound domain, got %q", c.Secret)
	}

	// An existing secret is not overwritten.
	pre := &model.Client{Email: "v", Secret: "eepreset"}
	if err := cs.fillProtocolDefaults(pre, ib); err != nil {
		t.Fatal(err)
	}
	if pre.Secret != "eepreset" {
		t.Fatalf("an existing secret must be preserved, got %q", pre.Secret)
	}

	// With no inbound domain the default fronting host is used.
	c2 := &model.Client{Email: "w"}
	if err := cs.fillProtocolDefaults(c2, &model.Inbound{Protocol: model.MTProto, Settings: `{}`}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(c2.Secret, hex.EncodeToString([]byte(defaultMtprotoDomain))) {
		t.Fatalf("a domainless inbound should front the default host, got %q", c2.Secret)
	}
}

func TestNormalizeMtprotoSecretHealsClients(t *testing.T) {
	s := &InboundService{}
	ib := &model.Inbound{Protocol: model.MTProto, Settings: `{"fakeTlsDomain":"a.com","secret":"eedeadbeef","clients":[{"email":"x","secret":""}]}`}
	s.normalizeMtprotoSecret(ib)

	var parsed map[string]any
	if err := json.Unmarshal([]byte(ib.Settings), &parsed); err != nil {
		t.Fatalf("healed settings not valid json: %v", err)
	}
	if _, ok := parsed["secret"]; ok {
		t.Fatalf("the vestigial inbound-level secret must be stripped, got %q", ib.Settings)
	}
	clients := parsed["clients"].([]any)
	got := clients[0].(map[string]any)["secret"].(string)
	if !strings.HasPrefix(got, "ee") || !strings.HasSuffix(got, hex.EncodeToString([]byte("a.com"))) {
		t.Fatalf("client secret should be healed to front the inbound domain, got %q", got)
	}
}
