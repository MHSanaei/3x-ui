package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const allOn, allOff = "on on on on", "off off off off"

// switchThere is what the node's own admin does to the client of an inbound.
func (n *syncedNode) switchThere(remark string, enable bool, at int64) {
	n.t.Helper()
	for id, ib := range n.remote.inbounds() {
		if ib.Remark == remark {
			n.remote.change(id+1, func(ib *model.Inbound) {
				ib.Settings = strings.NewReplacer(fmt.Sprintf(`"enable": %t`, !enable), fmt.Sprintf(`"enable": %t`, enable),
					fmt.Sprintf(`"enable":%t`, !enable), fmt.Sprintf(`"enable":%t`, enable)).Replace(ib.Settings)
			})
		}
	}
	if n.switches == nil {
		n.switches = map[string]xray.ClientTraffic{}
	}
	n.switches[remark] = xray.ClientTraffic{SwitchedAt: at, SwitchedOff: !enable}
}

// clientStates renders whether the client is on: its record, its usage row, its entry here and its entry there.
func (n *syncedNode) clientStates(remark string) string {
	n.t.Helper()
	var row xray.ClientTraffic
	if err := database.GetDB().Take(&row, "email = ?", remark).Error; err != nil {
		n.t.Fatal(err)
	}
	states := []bool{lookupClientRecord(n.t, remark).Enable, row.Enable}
	settings := []string{n.row(remark).Settings}
	for _, ib := range n.remote.inbounds() {
		if ib.Remark == remark {
			settings = append(settings, ib.Settings)
		}
	}
	for _, blob := range settings {
		clients, err := ParseInboundSettingsClients(blob)
		if err != nil || len(clients) != 1 {
			n.t.Fatalf("%d clients in %s: %v", len(clients), blob, err)
		}
		states = append(states, clients[0].Enable)
	}
	return strings.Trim(strings.NewReplacer("true", "on", "false", "off").Replace(fmt.Sprint(states)), "[]")
}

func switchHere(t *testing.T, email string, enable bool) {
	t.Helper()
	if _, _, err := (&ClientService{}).BulkSetEnable(&InboundService{}, []string{email}, enable); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchByTheAdminOfTheNodeOfAClient(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps func(n *syncedNode)
		want  string
	}{
		{"off there is off here", func(n *syncedNode) { n.switchThere("a", false, 100) }, allOff},
		{"on again there is on again here", func(n *syncedNode) {
			n.switchThere("a", false, 100)
			n.tick()
			n.switchThere("a", true, 200)
		}, allOn},
		{"on again here", func(n *syncedNode) {
			n.switchThere("a", false, 100)
			n.tick()
			switchHere(n.t, "a", true)
			if n.known != "100" {
				n.t.Errorf("the update of the client knows of the switch %q, want 100", n.known)
			}
			n.tick()
		}, allOn},
		{"off here stays off", func(n *syncedNode) {
			switchHere(n.t, "a", false)
			n.sync()
			n.switchThere("a", true, 200)
			n.tick()
		}, allOff},
		{"off there and then here", func(n *syncedNode) {
			n.switchThere("a", false, 100)
			n.tick()
			switchHere(n.t, "a", false)
			n.tick()
			n.switchThere("a", true, 200)
			n.tick()
		}, allOff},
		{"on there with a new quota for a spent client", func(n *syncedNode) {
			n.edit("a", func(ib *model.Inbound) {})
			if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "a").Updates(map[string]any{"enable": false, "total": 5, "up": 9}).Error; err != nil {
				n.t.Fatal(err)
			}
			if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", "a").Updates(map[string]any{"enable": false, "total_gb": 5}).Error; err != nil {
				n.t.Fatal(err)
			}
			n.switchThere("a", true, 100)
		}, allOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			n.sync()
			tc.steps(n)
			n.tick()
			n.tick()
			pushes := len(n.claims)
			n.later += time.Hour
			n.tick()
			if got := n.clientStates("a"); got != tc.want {
				t.Errorf("record, usage, entry here and there are %q, want %q", got, tc.want)
			}
			if again := n.claims[pushes:]; len(again) > 0 {
				t.Errorf("the node was sent %v once all agreed", again)
			}
		})
	}
}

// A client that was off when the panel took its inbound over is off here for no other reason than that.
func TestClientTakenOverWhileOffComesOnWithItsNode(t *testing.T) {
	off := identityInbound("in-443-tcp", 443, "a", oursUUID, 0)
	off.Settings = strings.Replace(off.Settings, `"enable":true`, `"enable":false`, 1)
	n := newSyncedNode(t, "all", nil, off)
	if got := n.clientStates("a"); got != allOff {
		t.Fatalf("taken over as %q, want it off", got)
	}
	n.switchThere("a", true, 100)
	n.tick()
	n.tick()
	if got := n.clientStates("a"); got != allOn {
		t.Fatalf("record, usage, entry here and there are %q, want it on", got)
	}
}

// While the panel owes the node a push it takes nothing of the client over, or half of it would stay as it was.
func TestSwitchOfAClientWaitsForThePushOwed(t *testing.T) {
	db := initTrafficTestDB(t)
	seedNodeRow(t, db, &model.Node{Id: 1, Name: "n1", Address: "127.0.0.1", Port: 2097, ApiToken: "tok", Enable: true})
	createNodeInboundWithSettings(t, db, 1, "on-1", 41001, `{"decryption":"none","clients":[]}`)
	entry := subscriberEntry("one", renamedUUID, "subone")
	reportFromNode(t, 1, "on-1", 41001, []xray.ClientTraffic{{Email: "one", Enable: true}}, entry)
	off := func() *runtime.TrafficSnapshot {
		return &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
			Tag: "on-1", Enable: true, Port: 41001, Protocol: model.VLESS,
			Settings:    `{"decryption":"none","clients":[` + strings.Replace(entry, `"enable":true`, `"enable":false`, 1) + `]}`,
			ClientStats: []xray.ClientTraffic{{Email: "one", SwitchedAt: 100, SwitchedOff: true}},
		}}}
	}
	for _, step := range []struct {
		owed bool
		want string
	}{{true, "true true true"}, {false, "false false false"}} {
		if _, err := (&InboundService{}).setRemoteTrafficLocked(1, off(), step.owed, false); err != nil {
			t.Fatal(err)
		}
		var ib model.Inbound
		var row xray.ClientTraffic
		if err := db.Take(&ib, "tag = ?", "on-1").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Take(&row, "email = ?", "one").Error; err != nil {
			t.Fatal(err)
		}
		clients, err := ParseInboundSettingsClients(ib.Settings)
		if err != nil || len(clients) != 1 {
			t.Fatalf("%d clients: %v", len(clients), err)
		}
		if got := fmt.Sprint(lookupClientRecord(t, "one").Enable, row.Enable, clients[0].Enable); got != step.want {
			t.Errorf("with a push owed %t the record, the usage and the entry are %s, want %s", step.owed, got, step.want)
		}
	}
}

// Off and on again between two polls leaves the client as it was, but the panel has to hear of the later switch.
func TestSwitchesOfAClientChangeWhatTheNodeReports(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	client := model.Client{Email: "a", ID: oursUUID, SubID: "suba", Enable: true}
	ib := mkInbound(t, 40101, model.VLESS, clientsSettings(t, []model.Client{client}))
	if err := db.Model(ib).Update("user_id", 1).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "a", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	before, err := nodeTrafficSnapshot(db, 1, "", "node")
	if err != nil {
		t.Fatal(err)
	}
	if err := stampClientSwitch(db, []string{"a"}, true); err != nil {
		t.Fatal(err)
	}
	after, err := nodeTrafficSnapshot(db, 1, before.Revision, "node")
	if err != nil || after.Revision == before.Revision || len(after.Clients) != 1 || after.Clients[0].SwitchedAt == 0 {
		t.Fatalf("the report still has the revision %s with %+v (%v)", after.Revision, after.Clients, err)
	}
}

// Its admin speaks for the node, not for the other servers the client runs on.
func TestSwitchByTheAdminOfOneOfTheNodesOfAClient(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	entry, err := ParseInboundSettingsClients(n.row("a").Settings)
	if err != nil {
		t.Fatal(err)
	}
	seedMasterInbound(t, database.GetDB(), "local", 41010, subscriberEntry("a", oursUUID, entry[0].SubID))
	n.switchThere("a", false, 100)
	pushes := len(n.claims)
	for range 40 {
		n.tick()
		n.later += time.Minute
	}
	if got := n.clientStates("a"); got != "on on on off" || len(n.claims) != pushes {
		t.Fatalf("record, usage, entry here and there are %q after the pushes %v, want it off only there", got, n.claims[pushes:])
	}

	n.edit("a", func(ib *model.Inbound) { ib.Total = 5 })
	n.tick()
	if n.known != "@" {
		t.Fatalf("an edit of the inbound claims to know of the switch: %q", n.known)
	}
	n.switchThere("a", false, 100)
	switchHere(t, "a", true)
	n.tick()
	n.tick()
	if got := n.clientStates("a"); got != allOn || n.known != "a@100" {
		t.Fatalf("switched on here: %q, the push knows of %q, want it on everywhere and a@100", got, n.known)
	}
}

// What the panel takes over is an edit like one made here: it shows in the client's history, and a panel above this
// one is told of it.
func TestSwitchTakenOverFromANodeIsRecorded(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	n.switchThere("a", false, 100)
	n.tick()
	n.switchThere("a", true, 200)
	n.tick()
	var log []string
	if err := database.GetDB().Model(&model.ClientChangeLog{}).Where("email = ? AND field = ? AND source = ?", "a", "enable", clientChangeSourceNode).
		Order("id").Pluck("new_value", &log).Error; err != nil || !slices.Equal(log, []string{"false", "true"}) {
		t.Errorf("the history has the switches %v (%v), want false and true", log, err)
	}
	var row xray.ClientTraffic
	if err := database.GetDB().Take(&row, "email = ?", "a").Error; err != nil || row.SwitchedAt == 0 || row.SwitchedOff {
		t.Errorf("the panel's own switch is at %d, off %t (%v), want the last one on", row.SwitchedAt, row.SwitchedOff, err)
	}
}

// A switch by hand overrules what the nodes' admins did to the client so far. One that only follows from the limits
// does not, though the panel above has to hear of it just the same.
func TestSwitchesOfAClientHereAreMarked(t *testing.T) {
	update := func(change func(*model.Client)) func(*testing.T) error {
		return func(t *testing.T) error {
			record := lookupClientRecord(t, "a")
			client := *record.ToClient()
			change(&client)
			_, err := (&ClientService{}).Update(&InboundService{}, record.Id, client, 0)
			return err
		}
	}
	const uuid = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name       string
		protocol   model.Protocol
		spent      bool
		act        func(*testing.T) error
		marked     string
		overruling bool
	}{
		{"off in the client's form", model.VLESS, false, update(func(c *model.Client) { c.Enable = false }), "off", true},
		{"off in the form of a tunnel's client", model.WireGuard, false, update(func(c *model.Client) { c.Enable = false }), "off", true},
		{"another edit in the form", model.VLESS, false, update(func(c *model.Client) { c.Comment = "vip" }), "", false},
		{"a higher quota for a spent client", model.VLESS, true, update(func(c *model.Client) { c.TotalGB = 50 }), "on", false},
		{"off in the list", model.VLESS, false, func(*testing.T) error {
			_, _, err := (&ClientService{}).BulkSetEnable(&InboundService{}, []string{"a"}, false)
			return err
		}, "off", true},
		{"off in Telegram", model.VLESS, false, func(*testing.T) error {
			_, _, err := (&ClientService{}).ToggleClientEnableByEmail(&InboundService{}, "a")
			return err
		}, "off", true},
		{"off by a chat command", model.VLESS, false, func(*testing.T) error {
			_, _, err := (&ClientService{}).SetClientEnableByEmail(&InboundService{}, "a", false)
			return err
		}, "off", true},
		{"a reset of a spent client", model.VLESS, true, func(*testing.T) error {
			_, _, err := (&ClientService{}).BulkResetTrafficWithRestart(&InboundService{}, []string{"a"})
			return err
		}, "on", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			db := database.GetDB()
			client := model.Client{Email: "a", ID: uuid, SubID: "suba", Enable: !tc.spent, TotalGB: 10}
			if tc.protocol == model.WireGuard {
				client.PublicKey, client.AllowedIPs = "xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg=", []string{"10.0.0.2/32"}
			}
			ib := mkInbound(t, 40101, tc.protocol, clientsSettings(t, []model.Client{client}))
			if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{client}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "a", Enable: !tc.spent, Total: 10, Up: map[bool]int64{true: 20}[tc.spent]}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.NodeClientSwitch{NodeId: 7, Email: "a", ToldAt: 100}).Error; err != nil {
				t.Fatal(err)
			}
			if err := tc.act(t); err != nil {
				t.Fatal(err)
			}
			var row xray.ClientTraffic
			var there model.NodeClientSwitch
			if err := db.Take(&row, "email = ?", "a").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Take(&there, "email = ?", "a").Error; err != nil {
				t.Fatal(err)
			}
			marked := ""
			if row.SwitchedAt > 0 {
				marked = map[bool]string{true: "off", false: "on"}[row.SwitchedOff]
			}
			if marked != tc.marked || (there.KnownAt == there.ToldAt) != tc.overruling {
				t.Errorf("marked %q, the node's switch known %t, want %q and %t", marked, there.KnownAt == there.ToldAt, tc.marked, tc.overruling)
			}
		})
	}
}

// A client is attached to more servers while its node's admin keeps it off, so it is off there for that reason only.
func TestClientAttachedWhileOffComesOnEverywhere(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	db := database.GetDB()
	seedNodeRow(t, db, &model.Node{Id: 77, Name: "another", Address: "127.0.0.1", Port: 2099, ApiToken: "tok", Enable: true, Status: "online"})
	createNodeInboundWithSettings(t, db, 77, "on-another", 41077, `{"decryption":"none","clients":[]}`)
	others := []int{seedMasterInbound(t, db, "local", 41010, subscriberEntry("z", secondUUID, "subz")).Id, nodeInboundID(t, db, "on-another")}
	n.switchThere("a", false, 100)
	n.tick()
	if _, _, err := (&ClientService{}).BulkAttach(n.svc, []string{"a"}, others); err != nil {
		t.Fatal(err)
	}
	for _, id := range others {
		if inboundClientByEmail(t, id, "a").Enable {
			t.Fatalf("inbound %d got the client switched on", id)
		}
	}
	n.tick()
	if err := db.Model(&model.Node{}).Where("id = 77").Update("config_dirty", false).Error; err != nil {
		t.Fatal(err)
	}
	(&XrayService{}).IsNeedRestartAndSetFalse()

	n.switchThere("a", true, 200)
	n.tick()
	for _, id := range others {
		if !inboundClientByEmail(t, id, "a").Enable {
			t.Errorf("inbound %d still has the client switched off", id)
		}
	}
	if got := n.clientStates("a"); got != "on on on on" {
		t.Errorf("the client is %q, want it on everywhere", got)
	}
	if !(&XrayService{}).IsNeedRestartAndSetFalse() {
		t.Error("the core here was not told")
	}
	if !reloadNode(t, 77).ConfigDirty {
		t.Error("the other node is not owed the client")
	}
}
