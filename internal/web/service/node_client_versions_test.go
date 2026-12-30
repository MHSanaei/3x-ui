package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// sharedLab is a panel with a client on its nodes 1 and 2, and on the panel itself when local.
type sharedLab struct {
	t   *testing.T
	db  *gorm.DB
	svc *InboundService
	now time.Time
	// usedUp are clients that a node counted over their quota.
	usedUp []string
}

func newSharedLab(t *testing.T, local bool) *sharedLab {
	t.Helper()
	lab := &sharedLab{t: t, db: initTrafficTestDB(t), svc: &InboundService{}, now: time.Now()}
	for id := 1; id <= 2; id++ {
		seedNodeRow(t, lab.db, &model.Node{
			Id: id, Name: fmt.Sprintf("node-%d", id), Address: "127.0.0.1", Port: 2096 + id, ApiToken: "tok", Enable: true, Status: "online", InboundSyncMode: "all",
		})
	}
	lab.report(1, sharedClient(nil), labNeighbour)
	createNodeInboundWithSettings(t, lab.db, 2, "on-2", 41002, `{"decryption":"none","clients":[`+sharedClient(nil)+`]}`)
	lab.link("on-2", "x")
	if local {
		seedMasterInbound(t, lab.db, "local", 41010, sharedClient(nil))
	}
	lab.clean()
	lab.report(1, sharedClient(nil), labNeighbour)
	lab.report(2, sharedClient(nil))
	if owed := lab.owed(); len(owed) > 0 {
		t.Fatalf("nodes %v are owed a push before anything happened", owed)
	}
	return lab
}

var labNeighbour = subscriberEntry("other", secondUUID, "subother")

// sharedClient is the entry of the client under test, with some values of another version of it.
func sharedClient(changes map[string]any) string {
	entry := map[string]any{"email": "x", "id": renamedUUID, "subId": "subx", "enable": true, "totalGB": 5 << 30, "expiryTime": 0}
	for key, value := range changes {
		entry[key] = value
	}
	raw, _ := json.Marshal(entry)
	return string(raw)
}

func (lab *sharedLab) link(tag, email string) {
	lab.t.Helper()
	if err := lab.db.Create(&model.ClientInbound{ClientId: lookupClientRecord(lab.t, email).Id, InboundId: nodeInboundID(lab.t, lab.db, tag)}).Error; err != nil {
		lab.t.Fatal(err)
	}
}

func (lab *sharedLab) report(nodeID int, entries ...string) {
	lab.t.Helper()
	settings := `{"decryption":"none","clients":[` + strings.Join(entries, ",") + `]}`
	clients, err := ParseInboundSettingsClients(settings)
	if err != nil {
		lab.t.Fatal(err)
	}
	ib := &model.Inbound{Id: 7, Tag: fmt.Sprintf("on-%d", nodeID), Enable: true, Port: 41000 + nodeID, Protocol: model.VLESS, Settings: settings}
	for _, c := range clients {
		stats := xray.ClientTraffic{Email: c.Email, Enable: c.Enable, Total: c.TotalGB, ExpiryTime: c.ExpiryTime, Up: 10}
		if slices.Contains(lab.usedUp, c.Email) {
			stats.Enable, stats.Up = false, c.TotalGB
		}
		ib.ClientStats = append(ib.ClientStats, stats)
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{ib}, StructuralRevision: settings}
	if _, err := lab.svc.setRemoteTrafficObserved(lab.t.Context(), nodeID, snap, false, false, nil, nil, lab.now, nil); err != nil {
		lab.t.Fatal(err)
	}
}

// clean is what a push that arrived leaves behind.
func (lab *sharedLab) clean() {
	lab.t.Helper()
	if err := lab.db.Model(&model.Node{}).Where("id > 0").Update("config_dirty", false).Error; err != nil {
		lab.t.Fatal(err)
	}
}

func (lab *sharedLab) owed() (nodes []int) {
	lab.t.Helper()
	if err := lab.db.Model(&model.Node{}).Where("config_dirty = ?", true).Order("id").Pluck("id", &nodes).Error; err != nil {
		lab.t.Fatal(err)
	}
	return nodes
}

// named are the clients a push of the inbound would change on its node.
func (lab *sharedLab) named(tag string) []string {
	lab.t.Helper()
	ib, err := (&InboundService{}).GetInbound(nodeInboundID(lab.t, lab.db, tag))
	if err != nil {
		lab.t.Fatal(err)
	}
	if err := loadInboundBasesTx(lab.db, []*model.Inbound{ib}); err != nil {
		lab.t.Fatal(err)
	}
	ib.RosterScoped = true
	_, clients, known := runtime.InboundChanges(ib, *ib.NodeID)
	if !known {
		lab.t.Fatalf("a push of %s would claim everything", tag)
	}
	return clients
}

// version is what the panel has of the client under either name: on the record, its traffic row and each inbound.
func (lab *sharedLab) version(name string) string {
	lab.t.Helper()
	record := lookupClientRecord(lab.t, name)
	var row xray.ClientTraffic
	if err := lab.db.Where("email = ?", name).Take(&row).Error; err != nil {
		lab.t.Fatal(err)
	}
	seen := []string{
		fmt.Sprintf("%.4s %d %d", record.UUID, record.TotalGB>>30, record.ExpiryTime),
		fmt.Sprintf("%.4s %d %d", record.UUID, row.Total>>30, row.ExpiryTime),
	}
	var inbounds []model.Inbound
	if err := lab.db.Order("id").Find(&inbounds).Error; err != nil {
		lab.t.Fatal(err)
	}
	for _, ib := range inbounds {
		clients, err := ParseInboundSettingsClients(ib.Settings)
		if err != nil {
			lab.t.Fatal(err)
		}
		for _, c := range clients {
			if c.Email == name {
				seen = append(seen, fmt.Sprintf("%.4s %d %d", c.ID, c.TotalGB>>30, c.ExpiryTime))
			}
		}
	}
	slices.Sort(seen)
	return strings.Join(slices.Compact(seen), " | ")
}

const labUUID = "44444444-4444-4444-8444-444444444444"

// An edit on one node must neither reach the client's other servers nor split it for good.
func TestSharedClientKeepsThisPanelsVersionWhereTheServersDiffer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		there map[string]any
	}{
		{"values", map[string]any{"id": labUUID, "totalGB": 9 << 30}},
		{"a deadline where there is none", map[string]any{"expiryTime": 1000}},
		{"a name", map[string]any{"email": "y"}},
		{"a name and values", map[string]any{"email": "y", "totalGB": 9 << 30}},
	} {
		for _, local := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, local %t", tc.name, local), func(t *testing.T) {
				lab := newSharedLab(t, local)
				there := sharedClient(tc.there)
				lab.report(1, there, labNeighbour)
				lab.now = lab.now.Add(20 * time.Second)
				lab.report(2, sharedClient(nil))
				lab.report(1, there, labNeighbour)
				if got := lab.version("x"); got != "1111 5 0" {
					t.Errorf("the panel has %q, want its own version", got)
				}
				if owed, named := lab.owed(), lab.named("on-1"); len(owed) > 0 || len(named) > 0 {
					t.Errorf("before the pause is over nodes %v are owed a push, which names %v", owed, named)
				}
				lab.now = lab.now.Add(40 * time.Second)
				lab.report(1, there, labNeighbour)
				if owed, named := lab.owed(), lab.named("on-1"); !slices.Equal(owed, []int{1}) || !slices.Equal(named, []string{"x"}) {
					t.Errorf("after the pause nodes %v are owed a push, which names %v, want node 1 and x", owed, named)
				}
				if got := lab.version("x"); got != "1111 5 0" {
					t.Errorf("in the end the panel has %q, want its own version", got)
				}
				var usage xray.ClientTraffic
				if err := lab.db.Where("email = ?", "x").Take(&usage).Error; err != nil || usage.Up != 10 {
					t.Errorf("usage = %d (%v), want what both nodes counted", usage.Up, err)
				}
			})
		}
	}
}

// Another panel of the same nodes edits the client on each of them, one after the other.
func TestSharedClientFollowsWhatAllItsServersHave(t *testing.T) {
	for _, tc := range []struct {
		name  string
		there map[string]any
		as    string
		want  string
	}{
		{"values", map[string]any{"id": labUUID, "totalGB": 9 << 30, "expiryTime": 4102444800000}, "x", "4444 9 4102444800000"},
		{"a name", map[string]any{"email": "y"}, "y", "1111 5 0"},
		{"a name and values", map[string]any{"email": "y", "totalGB": 9 << 30}, "y", "1111 9 0"},
		{"a name and a deadline", map[string]any{"email": "y", "expiryTime": 4102444800000}, "y", "1111 5 4102444800000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newSharedLab(t, false)
			there := sharedClient(tc.there)
			lab.report(1, there, labNeighbour)
			lab.now = lab.now.Add(10 * time.Second)
			lab.report(2, there)
			lab.report(1, there, labNeighbour)
			if got := lab.version(tc.as); got != tc.want {
				t.Errorf("the panel has %q, want %q", got, tc.want)
			}
			if owed := lab.owed(); len(owed) > 0 || len(lab.named("on-1"))+len(lab.named("on-2")) > 0 {
				t.Errorf("nodes %v are owed a push, which names %v and %v, want none", owed, lab.named("on-1"), lab.named("on-2"))
			}
		})
	}
}

// A server that cannot be asked has not said no: the edit may be waiting for it too.
func TestSharedClientWaitsForAServerThatIsAway(t *testing.T) {
	lab := newSharedLab(t, false)
	there := sharedClient(map[string]any{"totalGB": 9 << 30})
	if err := lab.db.Model(&model.Node{}).Where("id = 2").Update("status", "offline").Error; err != nil {
		t.Fatal(err)
	}
	for range 5 {
		lab.report(1, there, labNeighbour)
		lab.now = lab.now.Add(time.Hour)
	}
	if owed, named := lab.owed(), lab.named("on-1"); len(owed)+len(named) > 0 || lab.version("x") != "1111 5 0" {
		t.Fatalf("while node 2 is away the panel has %q, and nodes %v are owed a push that names %v", lab.version("x"), owed, named)
	}
	if err := lab.db.Model(&model.Node{}).Where("id = 2").Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	lab.report(2, there)
	lab.report(1, there, labNeighbour)
	if got := lab.version("x"); got != "1111 9 0" {
		t.Fatalf("once node 2 has it too the panel has %q, want 9 GB", got)
	}
}

// Two panels that both insist would otherwise push their versions in turn for ever.
func TestGivingAClientBackWaitsLongerEachTime(t *testing.T) {
	lab := newSharedLab(t, true)
	var waits []time.Duration
	for range 4 {
		began := lab.now
		for len(lab.owed()) == 0 {
			if lab.now.Sub(began) > time.Hour {
				t.Fatalf("never given back again, after waits of %v", waits)
			}
			lab.report(1, sharedClient(map[string]any{"totalGB": 9 << 30}), labNeighbour)
			lab.now = lab.now.Add(5 * time.Second)
		}
		waits = append(waits, lab.now.Sub(began))
		lab.clean()
		lab.report(1, sharedClient(nil), labNeighbour)
	}
	for i := 1; i < len(waits); i++ {
		if waits[i] <= waits[i-1] {
			t.Fatalf("the waits are %v, want each longer than the last", waits)
		}
	}
	lab.now = lab.now.Add(24 * time.Hour)
	if err := lab.db.Model(&model.ClientRecord{}).Where("email = ?", "x").UpdateColumn("updated_at", lab.now.UnixMilli()).Error; err != nil {
		t.Fatal(err)
	}
	lab.report(1, sharedClient(nil), labNeighbour)
	began := lab.now
	for len(lab.owed()) == 0 && lab.now.Sub(began) < time.Hour {
		lab.report(1, sharedClient(map[string]any{"totalGB": 9 << 30}), labNeighbour)
		lab.now = lab.now.Add(5 * time.Second)
	}
	if wait := lab.now.Sub(began); wait > waits[1] {
		t.Fatalf("a day later the wait is %v, want it to start short again", wait)
	}
}

// Two panels that manage one node put each other's deadline back in turn, tick after tick.
func TestDeadlineEditedOnTheNodeIsTakenOver(t *testing.T) {
	const before, after = int64(4102444800000), int64(4105123200000)
	for _, tc := range []struct {
		name, as string
		reported int64
	}{
		{"a later one", "x", after},
		{"an earlier one", "x", before - 86400000},
		{"none", "x", 0},
		{"one that starts with the first use", "x", -86400000},
		{"an earlier one, and a new name", "y", before - 86400000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := &sharedLab{t: t, db: initTrafficTestDB(t), svc: &InboundService{}, now: time.Now()}
			seedNodeRow(t, lab.db, &model.Node{Id: 1, Name: "node-1", Address: "127.0.0.1", Port: 2097, ApiToken: "tok", Enable: true, Status: "online", InboundSyncMode: "all"})
			lab.report(1, sharedClient(map[string]any{"expiryTime": before}), labNeighbour)
			lab.report(1, sharedClient(map[string]any{"email": tc.as, "expiryTime": tc.reported}), labNeighbour)
			lab.report(1, sharedClient(map[string]any{"email": tc.as, "expiryTime": tc.reported}), labNeighbour)
			if got, want := lab.version(tc.as), fmt.Sprintf("1111 5 %d", tc.reported); got != want || len(lab.owed()) > 0 {
				t.Errorf("the panel has %q, want %q; nodes %v are owed a push", got, want, lab.owed())
			}
		})
	}
}

// The panel's own version has to arrive, and must not take along what the node's admin changed for others.
func TestSharedClientIsPutBackOnTheNode(t *testing.T) {
	for _, tc := range []struct{ name, entry string }{
		{"values", subscriberEntry("a", labUUID, "s-a")},
		{"a name", subscriberEntry("b", oursUUID, "s-a")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := identityInbound("in-443-tcp", 443, "a", oursUUID, 0)
			clients := func(a, neighbour string) string {
				return `{"decryption":"none","clients":[` + a + `,` + neighbour + `]}`
			}
			row.Settings = clients(subscriberEntry("a", oursUUID, "s-a"), labNeighbour)
			n := newSyncedNode(t, "all", nil, row)
			here := mkInbound(t, 45443, model.VLESS, `{"decryption":"none","clients":[]}`)
			if _, err := (&ClientService{}).AttachByEmail(n.svc, "a", []int{here.Id}); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.claims = nil
			neighbour := subscriberEntry("other", heldUUID, "subother")
			n.remote.change(1, func(ib *model.Inbound) { ib.Settings = clients(tc.entry, neighbour) })
			n.sequence++
			n.sync()
			if len(n.claims) > 0 {
				t.Fatalf("the node was sent %v at once", n.claims)
			}
			n.later = 2 * firstVersionPause
			for range 3 {
				n.tick()
			}
			if !slices.Equal(n.claims, []string{"|a"}) {
				t.Errorf("the node was sent %q, want one push that names a alone", n.claims)
			}
			if got := lookupClientRecord(t, "other").UUID; got != heldUUID {
				t.Errorf("the other client has %s here, want the one the node's admin gave it", got)
			}
			if a := lookupClientRecord(t, "a"); a.UUID != oursUUID {
				t.Errorf("a has %s here, want its own", a.UUID)
			}
		})
	}
}

// An unchanged report is not gone over, until the usage in it cuts somebody off.
func TestDisputedNameOutlivesACutOffOnItsInbound(t *testing.T) {
	lab := newSharedLab(t, true)
	limited := strings.Replace(labNeighbour, `"enable":true`, `"enable":true,"totalGB":1000`, 1)
	for range 3 {
		lab.report(1, sharedClient(map[string]any{"email": "y"}), limited)
	}
	lab.usedUp = []string{"other"}
	lab.report(1, sharedClient(map[string]any{"email": "y"}), limited)
	if lookupClientRecord(t, "other").Enable {
		t.Fatal("the other client was not cut off")
	}
	if listed, linked := clientNamesOn(t, lab.db, "on-1"); !slices.Equal(listed, []string{"other", "x"}) || !slices.Equal(linked, listed) {
		t.Fatalf("the inbound lists %v (linked %v), want both clients under their names here", listed, linked)
	}
}

// VLESS has no password, so what a node lists there is left over from another inbound of the client.
func TestUnusedPasswordOfASharedClientChangesNothing(t *testing.T) {
	lab := newSharedLab(t, true)
	if err := lab.db.Model(&model.ClientRecord{}).Where("email = ?", "x").Update("password", "from-here").Error; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		lab.report(1, sharedClient(map[string]any{"password": "from-there"}), labNeighbour)
		lab.now = lab.now.Add(time.Minute)
	}
	if got := lookupClientRecord(t, "x").Password; got != "from-here" {
		t.Errorf("the client's password is %q, want %q", got, "from-here")
	}
	if owed, named := lab.owed(), lab.named("on-1"); len(owed)+len(named) > 0 {
		t.Errorf("nodes %v are owed a push, which names %v, want none", owed, named)
	}
}

// Two panels that each want their own version: the one where the client was changed last gets its way.
func TestALaterChangeHereIsPutBackSooner(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		changed, atLeast, atMost time.Duration
	}{
		{"just now", 0, 30 * time.Second, time.Minute},
		{"yesterday", 24 * time.Hour, 3 * time.Minute, 6 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newSharedLab(t, true)
			if err := lab.db.Model(&model.ClientRecord{}).Where("email = ?", "x").UpdateColumn("updated_at", lab.now.Add(-tc.changed).UnixMilli()).Error; err != nil {
				t.Fatal(err)
			}
			began := lab.now
			for len(lab.owed()) == 0 && lab.now.Sub(began) <= tc.atMost {
				lab.report(1, sharedClient(map[string]any{"totalGB": 9 << 30}), labNeighbour)
				lab.now = lab.now.Add(5 * time.Second)
			}
			if wait := lab.now.Sub(began); wait < tc.atLeast || wait > tc.atMost {
				t.Fatalf("the client is given back after %v, want %v to %v", wait, tc.atLeast, tc.atMost)
			}
		})
	}
}

// What a node said before it was switched off here says nothing about it now.
func TestSharedClientAsksANodeThatIsBackAnew(t *testing.T) {
	lab := newSharedLab(t, false)
	there := sharedClient(map[string]any{"totalGB": 9 << 30})
	lab.report(2, there)
	for _, enable := range []bool{false, true} {
		if err := lab.db.Model(&model.Node{}).Where("id = 2").Update("enable", enable).Error; err != nil {
			t.Fatal(err)
		}
		var nodes []*model.Node
		if err := lab.db.Find(&nodes).Error; err != nil {
			t.Fatal(err)
		}
		if err := lab.svc.RetainNodeSnapshotCaches(nodes); err != nil {
			t.Fatal(err)
		}
	}
	lab.report(1, there, labNeighbour)
	if got := lab.version("x"); got != "1111 5 0" {
		t.Fatalf("before node 2 was heard again the panel has %q, want its own version", got)
	}
	lab.report(2, there)
	lab.report(1, there, labNeighbour)
	if got := lab.version("x"); got != "1111 9 0" {
		t.Fatalf("after node 2 was heard again the panel has %q, want 9 GB", got)
	}
}
