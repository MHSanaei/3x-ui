package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// inboundResetRuntime is a node that zeroes the inbounds it is asked to, unless it is unreachable.
type inboundResetRuntime struct {
	fakeNodeRuntime
	down bool
	got  []string
}

func (r *inboundResetRuntime) ResetInboundTraffic(_ context.Context, ib *model.Inbound) error {
	if r.down {
		return errors.New("node unreachable")
	}
	r.got = append(r.got, ib.Tag)
	return nil
}

func TestInboundResetIsOwedUntilTheNodeTakesIt(t *testing.T) {
	resets := []struct {
		name string
		run  func(svc *InboundService, id int) error
		want []string
	}{
		{"one inbound", func(svc *InboundService, id int) error { _, err := svc.ResetInboundTraffic(id); return err }, []string{"in-443-tcp"}},
		{"all inbounds", func(svc *InboundService, _ int) error { _, err := svc.ResetAllTraffics(); return err }, []string{"in-443-tcp", "in-9000-tcp"}},
	}
	for _, reset := range resets {
		t.Run(reset.name, func(t *testing.T) {
			setupConflictDB(t)
			db := database.GetDB()
			mgr := useTestRuntimeManager(t)
			node := &model.Node{Name: "owing", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "owing-guid", InboundSyncMode: "all"}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			rt := &inboundResetRuntime{down: true}
			mgr.SetRuntimeOverride(node.Id, rt)
			svc := &InboundService{}
			merge := func(used int64) model.Inbound {
				t.Helper()
				first := identityInbound("in-443-tcp", 443, "a", oursUUID, used)
				second := identityInbound("in-9000-tcp", 9000, "b", privateUUID, used)
				first.Id, second.Id = 7, 8
				if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&first, &second}}, false, false); err != nil {
					t.Fatal(err)
				}
				var row model.Inbound
				if err := db.Where("tag = ?", "in-443-tcp").Take(&row).Error; err != nil {
					t.Fatal(err)
				}
				return row
			}
			id := merge(700).Id
			before := time.Now().UnixMilli()
			if err := reset.run(svc, id); err != nil {
				t.Fatal(err)
			}
			if row := merge(700); row.Up != 0 || row.LastTrafficResetTime < before {
				t.Fatalf("after the reset: up=%d stamped=%t, want 0 and the time of the reset", row.Up, row.LastTrafficResetTime >= before)
			}
			// Long after the reset the unreachable node still counts the old usage.
			if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).UpdateColumn("last_traffic_reset_time", before-time.Hour.Milliseconds()).Error; err != nil {
				t.Fatal(err)
			}
			if row := merge(700); row.Up != 0 {
				t.Fatalf("up = %d, the usage from before the reset came back", row.Up)
			}

			rt.down = false
			if err := svc.DeliverNodeResets(t.Context(), node.Id, rt); err != nil {
				t.Fatal(err)
			}
			if err := svc.DeliverNodeResets(t.Context(), node.Id, rt); err != nil {
				t.Fatal(err)
			}
			slices.Sort(rt.got)
			if !slices.Equal(rt.got, reset.want) {
				t.Fatalf("node was asked to reset %v, want %v once each", rt.got, reset.want)
			}
			if row := merge(40); row.Up != 40 {
				t.Fatalf("up = %d after the delivery, want the node's new usage 40", row.Up)
			}
		})
	}
}

// A node inbound its own cap switched off comes back with the counters, as a local one does.
func TestResetRestoresAQuotaDisabledNodeInbound(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	mgr := useTestRuntimeManager(t)
	node := &model.Node{Name: "capped", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "capped-guid"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	mgr.SetRuntimeOverride(node.Id, &inboundResetRuntime{})
	capped := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	capped.NodeID, capped.OriginNodeGuid, capped.Total, capped.UserId, capped.Enable = &node.Id, node.Guid, 500, 1, false
	if err := db.Create(&capped).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&capped).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (&InboundService{}).ResetInboundTraffic(capped.Id); err != nil {
		t.Fatal(err)
	}
	var row model.Inbound
	if err := db.Take(&row, capped.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !row.Enable || row.Up != 0 {
		t.Fatalf("enable=%t up=%d, want the inbound back on at 0", row.Enable, row.Up)
	}
}
