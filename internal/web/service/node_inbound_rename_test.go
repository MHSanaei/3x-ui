package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A port changed on the node renames its inbound there: the panel's row, its hosts and its usage must follow.
func TestPortChangedOnTheNodeKeepsThePanelInbound(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  string
		reply func(ib *model.Inbound)
		kept  bool
	}{
		{name: "all inbounds synced", mode: "all", kept: true},
		{name: "selected inbounds synced", mode: "selected", kept: true},
		{
			name: "another inbound that reuses the id is not the same one", mode: "all",
			reply: func(ib *model.Inbound) { *ib = identityInbound(ib.Tag, ib.Port, "stranger", privateUUID, 0) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			db := database.GetDB()
			node := &model.Node{Name: "renamer", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "renamer-guid", InboundSyncMode: tc.mode, InboundTags: []string{"in-443-tcp", "in-9000-tcp"}}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			other := identityInbound("in-9000-tcp", 9000, "other", "22222222-2222-4222-8222-222222222222", 1)
			other.Id = 8
			merge := func(ib model.Inbound, id int) {
				t.Helper()
				ib.Id = id
				ib.ClientStats = []xray.ClientTraffic{{Email: ib.Remark, Enable: true, Up: ib.Up, Down: ib.Up}}
				rest := other
				snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&ib, &rest}}
				if err := ScopeNodeSnapshot(t.Context(), node, snap); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.SetRemoteTraffic(node.Id, snap, false, false); err != nil {
					t.Fatal(err)
				}
			}
			merge(identityInbound("in-443-tcp", 443, "a", oursUUID, 700), 7)
			var before model.Inbound
			if err := db.Where("remark = ?", "a").Take(&before).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Host{InboundId: before.Id, Remark: "cdn", Address: "cdn.example.test"}).Error; err != nil {
				t.Fatal(err)
			}

			moved := identityInbound("in-8443-tcp", 8443, "a", oursUUID, 900)
			if tc.reply != nil {
				tc.reply(&moved)
			}
			merge(moved, 7)

			var hosts int64
			if err := db.Model(&model.Host{}).Where("inbound_id = ?", before.Id).Count(&hosts).Error; err != nil {
				t.Fatal(err)
			}
			var after model.Inbound
			err := db.Take(&after, before.Id).Error
			if !tc.kept {
				if err == nil {
					t.Fatalf("a stranger took over inbound %d: %s:%d", after.Id, after.Tag, after.Port)
				}
				return
			}
			if err != nil || after.Tag != "in-8443-tcp" || after.Port != 8443 || after.Up != 900 || hosts != 1 {
				t.Fatalf("after the port change: %s:%d up=%d hosts=%d (%v), want the same row on in-8443-tcp with its host", after.Tag, after.Port, after.Up, hosts, err)
			}
			if tc.mode == "selected" {
				if got := reloadNode(t, node.Id).InboundTags; len(got) != 3 || got[2] != "in-8443-tcp" {
					t.Fatalf("selection = %v, want the new tag managed", got)
				}
			}
		})
	}
}
