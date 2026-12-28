package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// nodeSnapshot reports what the fake node holds, each inbound with one client named after its remark.
func (n *inboundNode) snapshot(stats map[string]xray.ClientTraffic) *runtime.TrafficSnapshot {
	n.mu.Lock()
	defer n.mu.Unlock()
	snap := &runtime.TrafficSnapshot{}
	for _, row := range n.rows {
		ib := n.report(row)
		if cs, ok := stats[row.Remark]; ok {
			cs.Email = row.Remark
			ib.ClientStats = []xray.ClientTraffic{cs}
		}
		snap.Inbounds = append(snap.Inbounds, ib)
	}
	slices.SortFunc(snap.Inbounds, func(a, b *model.Inbound) int { return a.Id - b.Id })
	// A node names the state of its config, and the panel skips what it merged before under the same name.
	config := make([]model.Inbound, len(snap.Inbounds))
	for i, ib := range snap.Inbounds {
		config[i] = *ib
		config[i].Up, config[i].Down, config[i].ClientStats = 0, 0, nil
	}
	named, _ := json.Marshal(config)
	snap.StructuralRevision = fmt.Sprintf("%x", sha256.Sum256(named))
	return snap
}

// One inbound a node cannot take must not stop the sync of everything else on that node.
func TestRefusedInboundDoesNotHoldTheRestOfTheNode(t *testing.T) {
	const day = int64(86_400_000)
	for _, tc := range []struct {
		name string
		// refuse sets up the inbound the node will not take and returns the remark of the panel's row.
		refuse   func(t *testing.T, node *model.Node, svc *InboundService)
		wantNode string
		// wantRow is the held panel row: tag and usage after the merge.
		wantTag string
		wantUp  int64
	}{
		{
			name: "a new inbound on a port the node uses itself",
			refuse: func(t *testing.T, node *model.Node, _ *InboundService) {
				row := identityInbound(fmt.Sprintf("n%d-in-444-tcp", node.Id), 444, "held", oursUUID, 0)
				row.NodeID, row.UserId = &node.Id, 1
				if err := database.GetDB().Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantNode: "1:in-443-tcp:443:good:700 2:in-444-tcp:444:private:5 3:in-445-tcp:445:moved:40",
			wantTag:  "in-444-tcp",
		},
		{
			name: "a port edit onto a port the node uses itself",
			refuse: func(t *testing.T, node *model.Node, svc *InboundService) {
				db := database.GetDB()
				row := identityInbound(fmt.Sprintf("n%d-in-445-tcp", node.Id), 445, "held", oursUUID, 40)
				row.NodeID, row.UserId, row.OriginNodeGuid = &node.Id, 1, node.Guid
				if err := db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
				row.Port = 444
				if _, _, err := svc.UpdateInbound(&row); err != nil {
					t.Fatal(err)
				}
			},
			wantNode: "1:in-443-tcp:443:good:700 2:in-444-tcp:444:private:5 3:in-445-tcp:445:moved:40",
			wantTag:  "in-444-tcp",
			wantUp:   40,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			StartTrafficWriter()
			t.Cleanup(StopTrafficWriter)
			db := database.GetDB()
			remote, ts := startInboundNode(t,
				identityInbound("in-443-tcp", 443, "good", oursUUID, 700),
				identityInbound("in-444-tcp", 444, "private", privateUUID, 5),
				identityInbound("in-445-tcp", 445, "moved", oursUUID, 40))
			node := reconcileTestNode(t, ts, "hold", "all", nil)
			if err := db.Model(node).Updates(map[string]any{"guid": "hold-guid", "status": "online", "inbounds_adopted_at": 1}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Take(node, node.Id).Error; err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			good := identityInbound(fmt.Sprintf("n%d-in-443-tcp", node.Id), 443, "good", oursUUID, 700)
			good.NodeID, good.UserId, good.OriginNodeGuid = &node.Id, 1, node.Guid
			if err := db.Create(&good).Error; err != nil {
				t.Fatal(err)
			}
			clients, err := ParseInboundSettingsClients(good.Settings)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&ClientService{}).SyncInbound(nil, good.Id, clients); err != nil {
				t.Fatal(err)
			}
			tc.refuse(t, node, svc)
			if tc.wantUp == 0 {
				if err := (&NodeService{}).MarkNodeDirty(node.Id); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Create(&xray.ClientTraffic{InboundId: good.Id, Email: "good", Enable: true, ExpiryTime: -day}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Take(node, node.Id).Error; err != nil {
				t.Fatal(err)
			}

			fence := &NodeConfigFence{}
			mgr := runtime.NewManager(runtime.LocalDeps{})
			_, dirtyAt, err := svc.ReconcileScheduledNode(t.Context(), mgr, node, fence)
			if !NodeConfigHeld(err) || dirtyAt != node.ConfigDirtyAt {
				t.Fatalf("reconcile = %v at %d, want a held inbound at %d", err, dirtyAt, node.ConfigDirtyAt)
			}

			// The client connected on the node for the first time: its clock started there.
			started := map[string]xray.ClientTraffic{
				"good":    {Enable: true, ExpiryTime: 30 * day * 1000, Up: 9, Down: 9},
				"private": {Enable: true, Up: 5, Down: 5},
			}
			for range 2 {
				authority, err := fence.Capture(t.Context(), node)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
				if err != nil {
					t.Fatal(err)
				}
				snap := remote.snapshot(started)
				if _, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id), snap.ObservedAt, move, authority, true, nil); err != nil {
					t.Fatal(err)
				}
			}

			if got := readTraffic(t, db, "good"); got.ExpiryTime != 30*day*1000 {
				t.Fatalf("the healthy inbound's client expires at %d, want the start the node reported", got.ExpiryTime)
			}
			var held model.Inbound
			if err := db.Where("remark = ?", "held").Take(&held).Error; err != nil {
				t.Fatalf("the held inbound is gone from the panel: %v", err)
			}
			if want := fmt.Sprintf("n%d-%s", node.Id, tc.wantTag); held.Tag != want || held.Up != tc.wantUp {
				t.Fatalf("held inbound = %s with %d bytes, want %s with %d", held.Tag, held.Up, want, tc.wantUp)
			}
			var adopted int64
			if err := db.Model(&model.Inbound{}).Where("remark = ?", "private").Count(&adopted).Error; err != nil || adopted != 0 {
				t.Fatalf("the node's own inbound was imported over the held tag %d times (%v)", adopted, err)
			}
			if got := remote.state(); got != tc.wantNode {
				t.Fatalf("node holds %q, want %q", got, tc.wantNode)
			}
			if _, _, dirty, _, err := (&NodeService{}).NodeSyncState(node.Id); err != nil || !dirty {
				t.Fatalf("the node reads as synced although it refused an inbound (%v)", err)
			}
		})
	}
}
