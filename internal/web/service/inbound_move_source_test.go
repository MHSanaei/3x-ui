package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The zone is not configuration: the panel keeps its own on every node inbound, and sends it only with a schedule.
func TestMoveDigestsLeaveTheResetZoneOut(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-42001-tcp", 42001, "plain", oursUUID, 700))
	if err := (&SettingService{}).saveSetting("timeLocation", "Asia/Tehran"); err != nil {
		t.Fatal(err)
	}
	if err := n.svc.AlignResetZones(); err != nil {
		t.Fatal(err)
	}
	here := n.row("plain")
	clients, err := n.svc.clientService.ListForInbound(database.GetDB(), here.Id)
	if err != nil {
		t.Fatal(err)
	}
	there := *here
	there.TrafficResetZone = n.remote.inbounds()[0].TrafficResetZone
	if there.TrafficResetZone == here.TrafficResetZone {
		t.Fatalf("both hold the zone %q; the test needs them apart", here.TrafficResetZone)
	}
	digests := func(row model.Inbound) [2]string {
		t.Helper()
		source, err := moveSourceConfigDigest(row, clients)
		if err != nil {
			t.Fatal(err)
		}
		_, stage, err := encodeDisabledMoveStage(row, clients)
		if err != nil {
			t.Fatal(err)
		}
		return [2]string{source, stage}
	}
	if panel, node := digests(*here), digests(there); panel != node {
		t.Errorf("source and stage digest on the panel %v, on the node %v", panel, node)
	}
}

// v3.13.0 computed these for the same row. A node on it compares them, and so does a move begun before the upgrade.
func TestMoveDigestsAreThoseOfTheLastRelease(t *testing.T) {
	row := model.Inbound{
		Tag: "in-443-tcp", Port: 443, Protocol: model.VLESS, Remark: "edge", TrafficReset: "daily", TrafficResetDay: 1, SubSortIndex: 1,
		TrafficResetZone: "Asia/Tehran", Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp"}`,
	}
	clients := []model.Client{{Email: "a", ID: "0f0e5fb4-6c5c-4f0e-9d3a-3f7f6e1f0a01", Enable: true}}
	source, err := moveSourceConfigDigest(row, clients)
	if want := "aa7d4129d28cc38803fb59c9d50b620c28b1dc4d96426b2dfc51a269d00a0665"; err != nil || source != want {
		t.Errorf("source digest = %s (%v), want %s", source, err, want)
	}
	_, stage, err := encodeDisabledMoveStage(row, clients)
	if want := "9b1eb65196dbb8490f326158523428396a31ba038daf1eadcdc90698cd50984b"; err != nil || stage != want {
		t.Errorf("stage digest = %s (%v), want %s", stage, err, want)
	}
}
