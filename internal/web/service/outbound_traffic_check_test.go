package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
)

func TestOutboundChecksWithoutNodes(t *testing.T) {
	setupNodeTrafficSettings(t)
	svc := new(XraySettingService)
	rows, err := svc.OutboundTrafficChecks()
	if err != nil || len(rows) != 2 || rows[0].Tag != "edge-v4" || rows[1].Tag != "edge-v6" || rows[0].TrafficCheckInterval != 0 {
		t.Fatalf("available proxies: %+v, %v", rows, err)
	}
	req := OutboundTrafficRequest{Tag: "edge-v6", TrafficCheckInterval: 300, TrafficFailureThreshold: 2}
	if err := svc.SetOutboundTrafficCheck(req); err != nil {
		t.Fatal(err)
	}
	calls := 0
	probe := func(_ context.Context, tags []string, routes []any, _ json_util.RawMessage) map[string]outbound.TransferResult {
		calls++
		if !slices.Equal(tags, []string{"edge-v6"}) || len(routes) != 1 {
			t.Fatalf("unexpected probes: %v, %d routes", tags, len(routes))
		}
		return map[string]outbound.TransferResult{"edge-v6": {Reason: "partial"}}
	}
	for range 2 {
		if err := runOutboundTransfers(t.Context(), probe); err != nil {
			t.Fatal(err)
		}
	}
	rows, err = svc.OutboundTrafficChecks()
	if err != nil || calls != 1 || len(rows) != 2 || rows[1].TrafficCheck == nil || rows[1].TrafficCheck.Status != "pending" || rows[1].TrafficCheck.Failures != 1 || rows[0].TrafficCheck != nil {
		t.Fatalf("calls %d, result %+v, %v", calls, rows, err)
	}
	req.TrafficCheckInterval = 0
	if err := svc.SetOutboundTrafficCheck(req); err != nil {
		t.Fatal(err)
	}
	if err := runOutboundTransfers(t.Context(), probe); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.OutboundTrafficChecks()
	if err != nil || calls != 1 || rows[1].TrafficCheck != nil || rows[1].TrafficCheckInterval != 0 {
		t.Fatalf("disabled checks: %+v, %v", rows, err)
	}
}

func TestOutboundChecksRespectNodeOwnership(t *testing.T) {
	setupNodeTrafficSettings(t)
	n := testTransferNode(time.Now())
	n.Status = "offline"
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	svc := new(XraySettingService)
	err := svc.SetOutboundTrafficCheck(OutboundTrafficRequest{Tag: "edge-v6", TrafficCheckInterval: 300, TrafficFailureThreshold: 2})
	if err == nil || strings.TrimSpace(err.Error()) != "this transfer check is managed in Nodes" {
		t.Fatalf("duplicate owner: %v", err)
	}
	rows, err := svc.OutboundTrafficChecks()
	if err != nil || len(rows) != 2 || !rows[1].ManagedByNode || rows[1].NodeId != n.Id || rows[1].TrafficCheck.Status != "unknown" {
		t.Fatalf("offline: %+v %v", rows, err)
	}
}

func TestOutboundCheckRejectsMissingOrDisabledEndpoint(t *testing.T) {
	setupNodeTrafficSettings(t)
	const template = `{"outbounds":[{"protocol":"vless","tag":"ok","settings":{"vnext":[{"address":"proxy.example.org","port":443}]}},{"protocol":"freedom","tag":"alias","streamSettings":{"sockopt":{"dialerProxy":"ok"}}},{"tag":"sink","protocol":"blackhole"},{"tag":"missing","protocol":"socks","settings":{}},{"tag":"off","enabled":false,"protocol":"vless","settings":{"address":"192.0.2.1","port":443}}]}`
	if err := new(SettingService).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	svc := new(XraySettingService)
	rows, err := svc.OutboundTrafficChecks()
	if err != nil || len(rows) != 1 || rows[0].Tag != "ok" {
		t.Fatalf("eligible: %+v %v", rows, err)
	}
	for _, tag := range []string{"alias", "sink", "missing", "off", "unknown"} {
		err := svc.SetOutboundTrafficCheck(OutboundTrafficRequest{Tag: tag, TrafficCheckInterval: 300, TrafficFailureThreshold: 10})
		if err == nil || strings.TrimSpace(err.Error()) != "select an enabled proxy outbound with a server endpoint" {
			t.Fatalf("%s: %v", tag, err)
		}
	}
}

func TestOutboundCheckIgnoresInFlightDisable(t *testing.T) {
	setupNodeTrafficSettings(t)
	svc := new(XraySettingService)
	req := OutboundTrafficRequest{Tag: "edge-v6", TrafficCheckInterval: 300, TrafficFailureThreshold: 1}
	if err := svc.SetOutboundTrafficCheck(req); err != nil {
		t.Fatal(err)
	}
	err := runOutboundTransfers(t.Context(), func(_ context.Context, _ []string, _ []any, _ json_util.RawMessage) map[string]outbound.TransferResult {
		off := req
		off.TrafficCheckInterval = 0
		if err := svc.SetOutboundTrafficCheck(off); err != nil {
			t.Fatal(err)
		}
		if err := svc.SetOutboundTrafficCheck(req); err != nil {
			t.Fatal(err)
		}
		return map[string]outbound.TransferResult{"edge-v6": {Reason: "partial"}}
	})
	var check model.OutboundMonitor
	if err != nil || database.GetDB().First(&check).Error != nil || check.State != "" {
		t.Fatalf("stale result: %+v %v", check, err)
	}
}

func TestOutboundCheckNotifiesOncePerIncident(t *testing.T) {
	setupNodeTrafficSettings(t)
	oldBus := eventBus
	bus := eventbus.New(8)
	SetEventBus(bus)
	defer func() { SetEventBus(oldBus); bus.Stop() }()
	events := make(chan eventbus.Event, 8)
	bus.Subscribe("checks", func(e eventbus.Event) { events <- e })
	svc := new(XraySettingService)
	req := OutboundTrafficRequest{Tag: "edge-v6", TrafficCheckInterval: 300, TrafficFailureThreshold: 2}
	if err := svc.SetOutboundTrafficCheck(req); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	for i, reason := range []string{"partial", "timeout", "connection", ""} {
		if i > 0 {
			var row model.OutboundMonitor
			if err := db.First(&row).Error; err != nil {
				t.Fatal(err)
			}
			state := readMonitor(row).state
			if state.Notified != (i >= 2) {
				t.Fatalf("notification state after %d failures: %v", i, state.Notified)
			}
			state.Started -= 301
			raw, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&row).Update("state", string(raw)).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := runOutboundTransfers(t.Context(), func(_ context.Context, _ []string, _ []any, _ json_util.RawMessage) map[string]outbound.TransferResult {
			return map[string]outbound.TransferResult{req.Tag: {Reason: reason}}
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []eventbus.EventType{eventbus.EventOutboundTrafficFailed, eventbus.EventOutboundTrafficRecovered} {
		select {
		case e := <-events:
			if e.Type != want || e.NotificationSource() != req.Tag || e.Data.(*eventbus.NodeTrafficData).Failures != []int{2, 0}[i] {
				t.Fatalf("event %d: %+v", i, e)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing event %s", want)
		}
	}
}

func TestOutboundCheckNeverFollowsReusedTag(t *testing.T) {
	setupNodeTrafficSettings(t)
	svc := new(XraySettingService)
	req := OutboundTrafficRequest{Tag: "edge-v6", TrafficCheckInterval: 300, TrafficFailureThreshold: 2}
	if err := svc.SetOutboundTrafficCheck(req); err != nil {
		t.Fatal(err)
	}
	const replacement = `{"outbounds":[{"tag":"edge-v6","protocol":"socks","settings":{"address":"192.0.2.8","port":1080}}]}`
	if err := new(SettingService).saveSetting("xrayTemplateConfig", replacement); err != nil {
		t.Fatal(err)
	}
	if err := runOutboundTransfers(t.Context(), func(_ context.Context, _ []string, _ []any, _ json_util.RawMessage) map[string]outbound.TransferResult {
		t.Fatal("unexpected probe of a replacement endpoint")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.OutboundTrafficChecks()
	if err != nil || len(rows) != 1 || rows[0].TrafficCheckInterval != 0 || rows[0].TrafficCheck != nil {
		t.Fatalf("reused tag inherited check: %+v %v", rows, err)
	}
}
