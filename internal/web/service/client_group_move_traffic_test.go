package service

import (
	"context"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// A group counts what its clients use while they are in it, whichever way a client joins or leaves.
func TestGroupCountsOnlyWhatIsUsedInIt(t *testing.T) {
	type env struct {
		svc      *ClientService
		inbounds *InboundService
		first    *model.Inbound
	}
	edit := func(body string) func(*testing.T, env) {
		return func(t *testing.T, e env) {
			if _, err := e.svc.UpdateByEmailJSON(e.inbounds, "mover", []byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	deleteAndImport := func(traffic *ClientPortableTraffic, attached bool) func(*testing.T, env) {
		return func(t *testing.T, e env) {
			if _, err := e.svc.DeleteByEmail(e.inbounds, "mover", true); err != nil {
				t.Fatal(err)
			}
			item := ClientCreatePayload{Client: model.Client{Email: "mover", SubID: "sub-mover", Enable: true, Group: "new"}, Traffic: traffic}
			if attached {
				item.InboundIds = []int{e.first.Id}
			}
			if result, _, err := e.svc.ImportClients(e.inbounds, []ClientCreatePayload{item}); err != nil || result.Created != 1 {
				t.Fatalf("ImportClients = %+v, %v, want 1 created", result, err)
			}
		}
	}
	for _, tc := range []struct {
		name     string
		inbounds int
		move     func(*testing.T, env)
		// email is the mover's name afterwards; left and joined are its groups, "" when it has none.
		email, left, joined string
	}{
		{"added to another group", 1, func(t *testing.T, e env) {
			if n, err := e.svc.AddToGroup([]string{"mover", "host"}, "new"); err != nil || n != 1 {
				t.Fatalf("AddToGroup = %d, %v, want 1 moved", n, err)
			}
		}, "mover", "old", "new"},
		{"removed from its group", 1, func(t *testing.T, e env) {
			if _, err := e.svc.RemoveFromGroup([]string{"mover"}); err != nil {
				t.Fatal(err)
			}
		}, "mover", "old", ""},
		{"picked in the group dialog", 1, func(t *testing.T, e env) {
			selection := GroupClientSelection{Mode: "explicit", ClientIDs: []int{lookupClientRecord(t, "mover").Id}}
			if n, err := e.svc.ChangeGroupSelection(context.Background(), "new", "add", selection); err != nil || n != 1 {
				t.Fatalf("ChangeGroupSelection = %d, %v, want 1 moved", n, err)
			}
		}, "mover", "old", "new"},
		{"added with its inbound", 1, func(t *testing.T, e env) {
			if n, err := e.svc.AddInboundToGroup(context.Background(), e.first.Id, "new"); err != nil || n != 1 {
				t.Fatalf("AddInboundToGroup = %d, %v, want 1 moved", n, err)
			}
		}, "mover", "old", "new"},
		{"edited on one inbound", 1, edit(`{"group":"new"}`), "mover", "old", "new"},
		{"edited on two inbounds", 2, edit(`{"group":"new"}`), "mover", "old", "new"},
		{"edited without an inbound", 0, edit(`{"group":"new"}`), "mover", "old", "new"},
		{"renamed with the move", 1, edit(`{"email":"renamed","group":"new"}`), "renamed", "old", "new"},
		{"renamed with the move on two inbounds", 2, edit(`{"email":"renamed","group":"new"}`), "renamed", "old", "new"},
		{"renamed with the move without an inbound", 0, edit(`{"email":"renamed","group":"new"}`), "renamed", "old", "new"},
		{"group cleared in an edit", 1, edit(`{"group":""}`), "mover", "old", ""},
		{"moved and moved back", 1, func(t *testing.T, e env) {
			edit(`{"group":"new"}`)(t, e)
			edit(`{"group":"old"}`)(t, e)
		}, "mover", "", "old"},
		{"synced from the settings of its inbound", 1, func(t *testing.T, e env) {
			clients, err := e.inbounds.GetClients(e.first)
			if err != nil {
				t.Fatal(err)
			}
			clients[0].Group = "new"
			if err := runSerializedTx(func(tx *gorm.DB) error { return e.svc.SyncInbound(tx, e.first.Id, clients) }); err != nil {
				t.Fatal(err)
			}
		}, "mover", "old", "new"},
		{"deleted with its usage kept and made again", 1, func(t *testing.T, e env) {
			if _, err := e.svc.DeleteByEmail(e.inbounds, "mover", true); err != nil {
				t.Fatal(err)
			}
			if _, err := e.svc.Create(e.inbounds, &ClientCreatePayload{
				Client: model.Client{Email: "mover", SubID: "sub-mover", Enable: true, Group: "new"}, InboundIds: []int{e.first.Id},
			}); err != nil {
				t.Fatal(err)
			}
		}, "mover", "old", "new"},
		{"deleted with its usage kept and imported", 1, deleteAndImport(nil, true), "mover", "old", "new"},
		{"imported with other usage", 1, deleteAndImport(&ClientPortableTraffic{Up: 600, Down: 60}, true), "mover", "old", "new"},
		{"imported without an inbound", 1, deleteAndImport(nil, false), "mover", "old", "new"},
		{"imported with other usage and no inbound", 1, deleteAndImport(&ClientPortableTraffic{Up: 600, Down: 60}, false), "mover", "old", "new"},
		{"the group itself renamed", 1, func(t *testing.T, e env) {
			if _, err := e.svc.RenameGroup("old", "older"); err != nil {
				t.Fatal(err)
			}
		}, "mover", "", "older"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			useTestRuntimeManager(t).SetLocalRuntimeOverride(&recordingBatchRuntime{})
			e := env{svc: &ClientService{}, inbounds: &InboundService{}}
			e.first = mkInbound(t, 22061, model.VLESS, `{"decryption":"none","clients":[]}`)
			second := mkInbound(t, 22062, model.VLESS, `{"decryption":"none","clients":[]}`)
			use := func(email string, up, down int64) {
				t.Helper()
				if _, _, err := e.inbounds.AddTraffic(nil, []*xray.ClientTraffic{{Email: email, Up: up, Down: down}}); err != nil {
					t.Fatal(err)
				}
			}
			total := func(name string, up, down int64) {
				t.Helper()
				if got := groupByName(t, e.svc, name); got.Up != up || got.Down != down {
					t.Errorf("group %s counts %d up, %d down, want %d and %d", name, got.Up, got.Down, up, down)
				}
			}
			for _, c := range []struct {
				email, group string
				inbounds     []int
			}{
				{"mover", "old", []int{e.first.Id, second.Id}[:max(tc.inbounds, 1)]},
				{"stays", "old", []int{second.Id}},
				{"host", "new", []int{second.Id}},
			} {
				if _, err := e.svc.Create(e.inbounds, &ClientCreatePayload{
					Client: model.Client{Email: c.email, SubID: "sub-" + c.email, Enable: true, Group: c.group}, InboundIds: c.inbounds,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.inbounds == 0 {
				if _, err := e.svc.DetachByEmail(e.inbounds, e.first.Id, "mover"); err != nil {
					t.Fatal(err)
				}
			}
			use("mover", 1000, 2000)
			use("stays", 50, 0)
			use("host", 40, 4)
			if err := e.svc.ResetGroupTraffic("old"); err != nil {
				t.Fatal(err)
			}
			use("mover", 30, 300)
			use("stays", 5, 0)
			total("old", 35, 300)

			if e.first, _ = e.inbounds.GetInbound(e.first.Id); e.first == nil {
				t.Fatal("the first inbound is gone")
			}
			tc.move(t, e)
			if tc.left != "" {
				total(tc.left, 35, 300)
			}
			if tc.joined == "new" {
				total("new", 40, 4)
			} else if tc.joined != "" {
				total(tc.joined, 35, 300)
			}

			use(tc.email, 7, 70)
			if tc.left != "" {
				total(tc.left, 35, 300)
			}
			if tc.joined == "new" {
				total("new", 47, 74)
			} else if tc.joined != "" {
				total(tc.joined, 42, 370)
			}
		})
	}
}
