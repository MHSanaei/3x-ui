package web

import (
	"context"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Whatever a panel sends a node, a client that the node's own admin switched off comes back on only by a push that
// knows of that switch, or by one of a panel too old to say.
func TestPushesToANodeWhoseAdminSwitchedAClientOff(t *testing.T) {
	ctx := context.Background()
	second := func() *model.Inbound {
		ib := masterInbound("second", true, "c0")
		ib.Tag, ib.Port = "in-51002-tcp", 51002
		return ib
	}
	one := model.Client{Email: "c0", ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000000", SubID: "s-c0", Enable: true}
	for _, tc := range []struct {
		name  string
		push  func(master *runtime.Remote, known int64) error
		known bool
		old   bool
		want  bool
	}{
		{name: "its inbound", push: func(master *runtime.Remote, _ int64) error {
			ib := masterInbound("edited", true, "c0", "c1")
			return master.UpdateInbound(ctx, ib, ib)
		}},
		{name: "the client", push: func(master *runtime.Remote, _ int64) error {
			edited := one
			edited.TotalGB = 5 << 30
			_, err := master.UpdateUser(ctx, masterInbound("first", true), "c0", edited)
			return err
		}},
		{name: "another inbound with the client", push: func(master *runtime.Remote, _ int64) error {
			return master.AddInbound(ctx, second())
		}},
		{name: "the client for another inbound", push: func(master *runtime.Remote, _ int64) error {
			empty := second()
			empty.Settings = `{"clients":[],"decryption":"none"}`
			if err := master.AddInbound(ctx, empty); err != nil {
				return err
			}
			_, err := master.AddClient(ctx, empty, one)
			return err
		}},
		{name: "its inbound, knowing of the switch", want: true, push: func(master *runtime.Remote, known int64) error {
			ib := masterInbound("edited", true, "c0", "c1")
			ib.SwitchEmails, ib.SwitchStamps = []string{"c0"}, []int64{known}
			return master.UpdateInbound(ctx, ib, ib)
		}},
		{name: "the client, knowing of the switch", want: true, push: func(master *runtime.Remote, known int64) error {
			edited := one
			edited.KnownSwitch = known
			_, err := master.UpdateUser(ctx, masterInbound("first", true), "c0", edited)
			return err
		}},
		{name: "the client, knowing of the one before", push: func(master *runtime.Remote, known int64) error {
			edited := one
			edited.KnownSwitch = known - 1
			_, err := master.UpdateUser(ctx, masterInbound("first", true), "c0", edited)
			return err
		}},
		{name: "its inbound, from an old panel", old: true, want: true, push: func(master *runtime.Remote, _ int64) error {
			ib := masterInbound("edited", true, "c0", "c1")
			return master.UpdateInbound(ctx, ib, ib)
		}},
	} {
		for _, wire := range []string{"protobuf", "json"} {
			t.Run(tc.name+"/"+wire, func(t *testing.T) {
				node := startContractNode(t)
				node.stripProtobuf.Store(wire == "json")
				node.oldMaster.Store(tc.old)
				master := node.masterWithToken(t, model.ApiScopeNodeSync)
				if err := master.AddInbound(ctx, masterInbound("first", true, "c0", "c1")); err != nil {
					t.Fatal(err)
				}
				if _, _, err := (&service.ClientService{}).BulkSetEnable(&service.InboundService{}, []string{"c0"}, false); err != nil {
					t.Fatal(err)
				}
				reported := func() xray.ClientTraffic {
					t.Helper()
					snap, err := master.FetchTrafficSnapshot(ctx)
					if err != nil {
						t.Fatal(err)
					}
					for _, ib := range snap.Inbounds {
						for _, cs := range ib.ClientStats {
							if cs.Email == "c0" {
								return cs
							}
						}
					}
					t.Fatal("the node does not report the client")
					return xray.ClientTraffic{}
				}
				before := reported()
				if before.Enable || !before.SwitchedOff || before.SwitchedAt == 0 {
					t.Fatalf("the node reports the client on=%t, switched off %t at %d", before.Enable, before.SwitchedOff, before.SwitchedAt)
				}
				if err := tc.push(master, before.SwitchedAt); err != nil {
					t.Fatal(err)
				}
				after := reported()
				if after.Enable != tc.want || after.SwitchedOff == tc.want || tc.want != (after.SwitchedAt > before.SwitchedAt) {
					t.Errorf("the node reports the client on=%t, switched off %t at %d after %d, want it on=%t",
						after.Enable, after.SwitchedOff, after.SwitchedAt, before.SwitchedAt, tc.want)
				}
				var record model.ClientRecord
				if err := database.GetDB().Take(&record, "email = ?", "c0").Error; err != nil || record.Enable != tc.want {
					t.Errorf("the client's record is on=%t (%v), want %t", record.Enable, err, tc.want)
				}
				var rows []model.Inbound
				if err := database.GetDB().Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					clients, err := service.ParseInboundSettingsClients(row.Settings)
					if err != nil {
						t.Fatal(err)
					}
					for _, c := range clients {
						if c.Enable != (tc.want || c.Email != "c0") {
							t.Errorf("%s has %s on=%t", row.Tag, c.Email, c.Enable)
						}
					}
				}
			})
		}
	}
}
