package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const heldUUID = "33333333-3333-4333-8333-333333333333"

// syncedNode drives a fake node through the passes the traffic job makes.
type syncedNode struct {
	t        *testing.T
	remote   *inboundNode
	node     *model.Node
	svc      *InboundService
	fence    *NodeConfigFence
	sequence int64
	// run is the rest of the node's mark; empty is a build that sends only the count.
	run string
	// afterWrite runs once, when the node has stored the next pushed inbound and before the panel hears of it.
	afterWrite func()
	// recording guards what the requests below leave, as one operation can push several inbounds at once.
	recording sync.Mutex
	// clientCalls are the per-client requests; the fake node only stores whole inbounds.
	clientCalls []string
	// passwords are what the updates among those requests said.
	passwords []string
	// sentOn is whether those updates had the client on.
	sentOn []bool
	// claims are what the updates named as changed: the parts, then the clients.
	claims []string
	// joined are the clients each push of an inbound only adds to it, after the remark.
	joined []string
	// switches are what the admin of the node did to the client of an inbound, by remark; known is what the last
	// update of an inbound or a client said of them.
	switches map[string]xray.ClientTraffic
	known    string
	// later is how far the clock of the polls is ahead.
	later time.Duration
	// releaseAnswer is the status the node refuses to let go of a given-up move with; 0 is that it does.
	// vouches answers the check of a move before it begins.
	vouches       func(runtime.InboundMovePeerRequest) bool
	releaseAnswer atomic.Int32
}

func newSyncedNode(t *testing.T, mode string, tags []string, rows ...model.Inbound) *syncedNode {
	t.Helper()
	return newSyncedNodeOf(t, "", mode, tags, rows...)
}

func newSyncedNodeOf(t *testing.T, run, mode string, tags []string, rows ...model.Inbound) *syncedNode {
	t.Helper()
	setupConflictDB(t)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	useTestRuntimeManager(t)
	remote, direct := startInboundNode(t, rows...)
	remote.guid = "owner-guid"
	n := &syncedNode{t: t, remote: remote, svc: &InboundService{}, fence: &NodeConfigFence{}, sequence: 10, run: run}
	target, err := url.Parse(direct.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/inbounds/catalog") {
			w.Header().Set(wirecodec.ConfigSequenceHeader, strconv.FormatInt(n.sequence, 10))
			w.Header().Set(wirecodec.ConfigRunHeader, n.run)
		}
		n.record(r)
		if strings.Contains(r.URL.Path, "/clients/") {
			fmt.Fprint(w, `{"success":true}`)
			return
		}
		proxy.ServeHTTP(w, r)
		if writesInbound(r) {
			n.recording.Lock()
			hook := n.afterWrite
			n.afterWrite = nil
			n.recording.Unlock()
			if hook != nil {
				hook()
			}
		}
	}))
	t.Cleanup(front.Close)
	n.node = reconcileTestNode(t, front, "owner", mode, tags)
	if err := database.GetDB().Model(n.node).Updates(map[string]any{"guid": "owner-guid", "inbounds_adopted_at": 0}).Error; err != nil {
		t.Fatal(err)
	}
	n.sync()
	return n
}

func writesInbound(r *http.Request) bool {
	return strings.Contains(r.URL.Path, "/inbounds/update/") || strings.HasSuffix(r.URL.Path, "/inbounds/add")
}

func (n *syncedNode) record(r *http.Request) {
	n.recording.Lock()
	defer n.recording.Unlock()
	if strings.Contains(r.URL.Path, "/clients/") {
		n.clientCalls = append(n.clientCalls, r.URL.Path)
		n.known = r.URL.Query().Get(runtime.KnownSwitchParam)
		if strings.Contains(r.URL.Path, "/clients/update/") {
			var sent struct {
				Password string
				Enable   bool
			}
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				n.t.Errorf("%s: %v", r.URL.Path, err)
			}
			n.passwords = append(n.passwords, sent.Password)
			n.sentOn = append(n.sentOn, sent.Enable)
		}
		return
	}
	if !writesInbound(r) {
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	n.joined = append(n.joined, form.Get("remark")+":"+strings.Join(form["joinedClients"], ","))
	if strings.HasSuffix(r.URL.Path, "/inbounds/add") {
		return
	}
	claim := "everything"
	if form.Get("namesChanges") == "true" {
		claim = strings.Join(form["changedFields"], ",") + "|" + strings.Join(form["changedClients"], ",")
	}
	n.claims = append(n.claims, claim)
	n.known = strings.Join(form["switchEmails"], ",") + "@" + strings.Join(form["switchStamps"], ",")
}

// sync is a tick with a new runtime, so a refused push is tried again at once.
func (n *syncedNode) sync() {
	n.t.Helper()
	runtime.GetManager().InvalidateNode(n.node.Id)
	n.tick()
}

// tick applies what is owed and merges two polls, as a few passes of the job do.
func (n *syncedNode) tick() {
	n.t.Helper()
	row := reloadNode(n.t, n.node.Id)
	if row.ConfigDirty {
		_, _, err := n.svc.ReconcileScheduledNode(n.t.Context(), runtime.GetManager(), row, n.fence)
		n.t.Logf("reconcile: %v", err)
	}
	for range 2 {
		row = reloadNode(n.t, n.node.Id)
		stats := map[string]xray.ClientTraffic{}
		for _, ib := range n.remote.inbounds() {
			clients, err := ParseInboundSettingsClients(ib.Settings)
			if err != nil {
				n.t.Fatal(err)
			}
			on := !slices.ContainsFunc(clients, func(c model.Client) bool { return c.Email == ib.Remark && !c.Enable })
			by := n.switches[ib.Remark]
			stats[ib.Remark] = xray.ClientTraffic{Enable: on, Up: ib.Up, Down: ib.Down, SwitchedAt: by.SwitchedAt, SwitchedOff: by.SwitchedOff}
		}
		snap := n.remote.snapshot(stats)
		snap.ConfigMark = model.ConfigMark{Sequence: n.sequence, Run: n.run}
		snap.RunsResetZones = !n.remote.oldSchedules
		for _, ib := range snap.Inbounds {
			ib.OriginNodeGuid, ib.LacksFlags = row.ScopedKey(ib.OriginNodeGuid), n.remote.oldFlags
		}
		authority, err := n.fence.Capture(n.t.Context(), row)
		if err != nil {
			n.t.Fatal(err)
		}
		move, err := ReadNodeMovePollStamp(n.t.Context(), row.Id)
		if err != nil {
			n.t.Fatal(err)
		}
		if err := (&NodeService{}).NoteConfigMark(n.t.Context(), row, snap.ConfigMark); err != nil {
			n.t.Fatal(err)
		}
		if err := ScopeNodeSnapshot(n.t.Context(), row, snap); err != nil {
			n.t.Fatal(err)
		}
		if _, err := n.svc.MergeScheduledNodeTraffic(n.t.Context(), row, snap, n.svc.BeginNodeOnlinePoll(row.Id), time.Now().Add(n.later), move, authority, true, nil); err != nil {
			n.t.Fatalf("merge: %v", err)
		}
	}
}

func (n *inboundNode) inbounds() []model.Inbound {
	n.mu.Lock()
	defer n.mu.Unlock()
	rows := make([]model.Inbound, 0, len(n.rows))
	for _, id := range slices.Sorted(maps.Keys(n.rows)) {
		rows = append(rows, *n.rows[id])
	}
	return rows
}

func (n *syncedNode) setStatus(status string) {
	n.t.Helper()
	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", n.node.Id).Update("status", status).Error; err != nil {
		n.t.Fatal(err)
	}
}

func (n *syncedNode) row(remark string) *model.Inbound {
	n.t.Helper()
	var row model.Inbound
	if err := database.GetDB().Where("remark = ?", remark).Order("id").Take(&row).Error; err != nil {
		n.t.Fatalf("panel inbound %q: %v", remark, err)
	}
	return &row
}

func (n *syncedNode) edit(remark string, change func(*model.Inbound)) {
	n.t.Helper()
	row := n.row(remark)
	change(row)
	if _, _, err := n.svc.UpdateInbound(row); err != nil {
		n.t.Fatalf("edit %s: %v", remark, err)
	}
}

func (n *syncedNode) movePort(remark string, port int) {
	n.t.Helper()
	n.edit(remark, func(ib *model.Inbound) { ib.Port, ib.Tag = port, fmt.Sprintf("in-%d-tcp", port) })
}

func (n *syncedNode) remove(remark string) {
	n.t.Helper()
	if _, err := n.svc.DelInbound(n.row(remark).Id); err != nil {
		n.t.Fatalf("delete %s: %v", remark, err)
	}
}

func (n *syncedNode) add(remark string, port int, uuid string) {
	n.t.Helper()
	fresh := identityInbound("", port, remark, uuid, 0)
	fresh.NodeID, fresh.UserId = &n.node.Id, 1
	if _, _, err := n.svc.AddInbound(&fresh); err != nil {
		n.t.Fatalf("add %s: %v", remark, err)
	}
}

// panel renders "port:remark:up" per inbound of the panel, in id order.
func (n *syncedNode) panel() string {
	n.t.Helper()
	var rows []model.Inbound
	if err := database.GetDB().Order("id").Find(&rows).Error; err != nil {
		n.t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%d:%s:%d", row.Port, row.Remark, row.Up))
	}
	return strings.Join(out, " ")
}

// What the panel remembers to have pushed is no proof that the node still has it: the node was changed since.
func TestEditBackToWhatTheNodeWasOnceSent(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	setTotal := func(total int64) { n.edit("a", func(ib *model.Inbound) { ib.Total = total }) }
	setTotal(100)
	n.tick()
	// Without the zone the poll that takes the change over owes the node a push at once.
	n.remote.change(1, func(ib *model.Inbound) { ib.Total, ib.TrafficResetZone = 200, "" })
	n.tick()
	if got := n.row("a").Total; got != 200 {
		t.Fatalf("panel took over a total of %d, want 200", got)
	}
	setTotal(100)
	n.tick()
	if here, there := n.row("a").Total, n.remote.inbounds()[0].Total; here != 100 || there != 100 {
		t.Fatalf("after the edit the panel has %d and the node %d, want 100", here, there)
	}
}

// The node can have a reason of its own to keep a client off, as its clock or the count of another panel. The panel
// says that it allows the client, and then says it again less and less often, not at every poll.
func TestClientTheNodeKeepsOffIsNotPushedAtEveryPoll(t *testing.T) {
	n := newSyncedNode(t, "all", nil)
	n.add("a", 443, oursUUID)
	n.sync()
	cutOff := func() {
		n.remote.change(1, func(ib *model.Inbound) {
			ib.Settings = strings.NewReplacer(`"enable": true`, `"enable": false`, `"enable":true`, `"enable":false`).Replace(ib.Settings)
		})
	}
	pushes := func(ticks int, every time.Duration) int {
		t.Helper()
		before := len(n.claims)
		for range ticks {
			cutOff()
			n.tick()
			n.later += every
		}
		return len(n.claims) - before
	}
	if got := pushes(4, 10*time.Second); got != 1 {
		t.Fatalf("%d pushes in the first 40 seconds, want 1", got)
	}
	if got := pushes(360, 10*time.Second); got < 4 || got > 8 {
		t.Fatalf("%d pushes in the hour after that, want a few", got)
	}
	if clients, err := ParseInboundSettingsClients(n.row("a").Settings); err != nil || !clients[0].Enable {
		t.Fatalf("the panel has the client %+v, err %v, want it on", clients, err)
	}
	// What the panel changes itself does not wait.
	n.edit("a", func(ib *model.Inbound) { ib.Total = 5 })
	if got := pushes(1, 0); got != 1 {
		t.Fatalf("%d pushes after an edit, want 1", got)
	}
}

// A group is part of the client on the node too: one renamed only here comes back with the next poll.
func TestGroupChangesReachTheNode(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func() (int, error)
	}{
		{"rename", "gold", func() (int, error) { return (&ClientService{}).RenameGroup("vip", "gold") }},
		{"delete", "", func() (int, error) { return (&ClientService{}).DeleteGroup("vip") }},
		{"leave", "", func() (int, error) { return (&ClientService{}).RemoveFromGroup([]string{"a"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil)
			n.add("a", 443, oursUUID)
			if _, err := (&ClientService{}).AddToGroup([]string{"a"}, "vip"); err != nil {
				t.Fatal(err)
			}
			n.sync()
			if changed, err := tc.change(); err != nil || changed != 1 {
				t.Fatalf("changed %d clients, err %v", changed, err)
			}
			n.sync()
			for where, settings := range map[string]string{"panel": n.row("a").Settings, "node": n.remote.inbounds()[0].Settings} {
				clients, err := ParseInboundSettingsClients(settings)
				if err != nil || len(clients) != 1 || clients[0].Group != tc.want {
					t.Errorf("the %s has %d clients, err %v, not one in the group %q", where, len(clients), err, tc.want)
				}
			}
			var record model.ClientRecord
			if err := database.GetDB().Take(&record, "email = ?", "a").Error; err != nil || record.Group != tc.want {
				t.Errorf("the client is in the group %q, err %v, want %q", record.Group, err, tc.want)
			}
		})
	}
}

// A panel may only change what it put on a node, and has to find it again after any mix of edits, lost
// answers, restarts and backups on either side.
func TestPanelFindsItsOwnInboundsOnANode(t *testing.T) {
	a := identityInbound("in-443-tcp", 443, "a", oursUUID, 700)
	b := identityInbound("in-444-tcp", 444, "b", "22222222-2222-4222-8222-222222222222", 5)
	own := identityInbound("in-444-tcp", 444, "private", privateUUID, 5)
	c := identityInbound("in-445-tcp", 445, "c", heldUUID, 9)
	alpha, beta := identityInbound("alpha", 443, "a", oursUUID, 700), identityInbound("beta", 444, "b", heldUUID, 5)
	swapPorts := func(n *syncedNode) {
		n.setStatus("offline")
		for _, move := range []struct {
			remark string
			port   int
		}{{"b", 555}, {"a", 444}, {"b", 443}} {
			n.edit(move.remark, func(ib *model.Inbound) { ib.Port = move.port })
		}
		n.setStatus("online")
	}
	// The node has a node of its own, whose inbounds it lists as well.
	below := identityInbound("n7-in-443-tcp", 443, "below", heldUUID, 50)
	below.NodeID, below.OriginNodeGuid = new(7), "below-guid"
	// The node's admin moves a to another port, and can put an inbound of their own on the old one.
	nodeMovesOnly := func(n *syncedNode) {
		n.remote.change(1, func(ib *model.Inbound) { ib.Port, ib.Tag = 445, "in-445-tcp" })
	}
	nodeMoves := func(n *syncedNode) {
		nodeMovesOnly(n)
		n.remote.mu.Lock()
		defer n.remote.mu.Unlock()
		private := identityInbound("in-443-tcp", 443, "private", privateUUID, 3)
		private.Id = n.remote.nextID
		n.remote.rows[private.Id], n.remote.nextID = &private, private.Id+1
	}
	disable := func(n *syncedNode) {
		if _, err := n.svc.SetInboundEnable(n.row("a").Id, false); err != nil {
			n.t.Fatal(err)
		}
	}
	selected := []string{"in-443-tcp"}
	const untouched = "1:in-443-tcp:443:a:700 2:in-444-tcp:444:private:5"
	for _, tc := range []struct {
		name      string
		selected  []string
		rows      []model.Inbound
		steps     func(n *syncedNode)
		wantNode  string
		wantPanel string
		wantDirty bool
	}{
		{
			name: "deleted and made again on the same port while the node is away", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.setStatus("offline")
				n.remove("a")
				n.add("again", 443, heldUUID)
				n.setStatus("online")
			},
			wantNode: "2:in-443-tcp:443:again:0", wantPanel: "443:again:0",
		},
		{
			name: "another inbound moves onto the port of a deleted one while the node is away", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.setStatus("offline")
				n.remove("a")
				n.movePort("b", 443)
				n.setStatus("online")
			},
			wantNode: "2:in-443-tcp:443:b:5", wantPanel: "443:b:5",
		},
		{
			name: "disabled before the node took a port edit", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.movePort("a", 8443)
				if _, err := n.svc.SetInboundEnable(n.row("a").Id, false); err != nil {
					n.t.Fatal(err)
				}
			},
			wantNode: "1:in-8443-tcp:8443:a:700:off", wantPanel: "8443:a:700",
		},
		{
			name: "deleted before the node took a port edit", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.movePort("a", 8443)
				n.remove("a")
			},
			wantNode: "2:in-444-tcp:444:b:5", wantPanel: "444:b:5",
		},
		{
			name: "a refused inbound is deleted", rows: []model.Inbound{a, own}, selected: selected,
			steps: func(n *syncedNode) {
				n.add("held", 444, heldUUID)
				n.sync()
				n.remove("held")
			},
			wantNode: untouched, wantPanel: "443:a:700",
		},
		{
			name: "a refused inbound is switched off", rows: []model.Inbound{a, own}, selected: selected,
			steps: func(n *syncedNode) {
				n.add("held", 444, heldUUID)
				n.sync()
				if _, err := n.svc.SetInboundEnable(n.row("held").Id, false); err != nil {
					n.t.Fatal(err)
				}
			},
			wantNode: untouched, wantPanel: "443:a:700 444:held:0", wantDirty: true,
		},
		{
			name: "a refused inbound moves to a free port", rows: []model.Inbound{a, own}, selected: selected,
			steps: func(n *syncedNode) {
				n.add("held", 444, heldUUID)
				n.sync()
				n.movePort("held", 555)
			},
			wantNode: untouched + " 3:in-555-tcp:555:held:0", wantPanel: "443:a:700 555:held:0",
		},
		{
			name: "a port the node uses for its own is tried and taken back", rows: []model.Inbound{a, own}, selected: selected,
			steps: func(n *syncedNode) {
				n.movePort("a", 444)
				n.sync()
				n.movePort("a", 443)
			},
			wantNode: untouched, wantPanel: "443:a:700",
		},
		{
			name: "an inbound leaves a port the panel also manages an inbound on", rows: []model.Inbound{a, b}, selected: []string{"in-443-tcp", "in-444-tcp"},
			steps: func(n *syncedNode) {
				n.setStatus("offline")
				n.movePort("b", 555)
				n.movePort("a", 444)
				n.movePort("a", 443)
				n.movePort("b", 444)
				n.setStatus("online")
			},
			wantNode: "1:in-443-tcp:443:a:700 2:in-444-tcp:444:b:5", wantPanel: "443:a:700 444:b:5",
		},
		{
			name: "an inbound switched off here never takes over the node's own one", rows: []model.Inbound{a, own}, selected: selected,
			steps: func(n *syncedNode) {
				draft := identityInbound("", 444, "draft", heldUUID, 0)
				draft.NodeID, draft.UserId, draft.Enable = &n.node.Id, 1, false
				if _, _, err := n.svc.AddInbound(&draft); err != nil {
					n.t.Fatal(err)
				}
			},
			wantNode: untouched, wantPanel: "443:a:700 444:draft:0",
		},
		{
			name: "the port is changed on the node", rows: []model.Inbound{a, own}, selected: selected,
			steps: func(n *syncedNode) {
				n.remote.change(1, func(ib *model.Inbound) { ib.Tag, ib.Port, ib.Up = "in-8443-tcp", 8443, 900 })
			},
			wantNode: "1:in-8443-tcp:8443:a:900 2:in-444-tcp:444:private:5", wantPanel: "8443:a:900",
		},
		{
			name: "moved on the node onto a port given to a new inbound meanwhile", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.setStatus("offline")
				n.remote.change(1, func(ib *model.Inbound) { ib.Tag, ib.Port = "in-8443-tcp", 8443 })
				n.add("fresh", 8443, heldUUID)
				n.setStatus("online")
				n.sync()
				n.sync()
				n.movePort("fresh", 9443)
			},
			// The panel lists them by id: "a" keeps its own instead of being taken for one of the node's.
			wantNode:  "1:in-8443-tcp:8443:a:700 2:in-9443-tcp:9443:fresh:0",
			wantPanel: "8443:a:700 9443:fresh:0",
		},
		{
			name: "renamed on a node without an identity while an edit is owed", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				if err := database.GetDB().Model(n.node).Update("guid", "").Error; err != nil {
					n.t.Fatal(err)
				}
				n.edit("a", func(ib *model.Inbound) { ib.Remark = "edited" })
				n.remote.change(1, func(ib *model.Inbound) { ib.Tag = "renamed-there" })
			},
			wantNode: "1:renamed-there:443:edited:700", wantPanel: "443:edited:700",
		},
		{
			name: "edited again while the node was taking a new tag", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.edit("a", func(ib *model.Inbound) { ib.Tag = "custom" })
				n.afterWrite = func() { n.edit("a", func(ib *model.Inbound) { ib.Port = 8443 }) }
				n.sync()
			},
			wantNode: "1:custom:8443:a:700", wantPanel: "8443:a:700",
		},
		{
			name: "edited again while the node was taking a new inbound without clients", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				fresh := identityInbound("", 555, "fresh", heldUUID, 0)
				fresh.Settings, fresh.NodeID, fresh.UserId = `{"clients":[],"decryption":"none"}`, &n.node.Id, 1
				if _, _, err := n.svc.AddInbound(&fresh); err != nil {
					n.t.Fatal(err)
				}
				n.afterWrite = func() { n.edit("fresh", func(ib *model.Inbound) { ib.StreamSettings = `{"network":"ws"}` }) }
				n.sync()
			},
			wantNode: "1:in-443-tcp:443:a:700 2:in-555-tcp:555:fresh:0", wantPanel: "443:a:700 555:fresh:0",
		},
		{
			name: "the node goes back to a backup from before a port edit", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.movePort("a", 8443)
				n.sequence = 20
				n.sync()
				n.remote.restore(11, a)
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-8443-tcp:8443:a:700", wantPanel: "8443:a:700",
		},
		{
			name: "the node goes back to a backup from before a deletion", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.remove("b")
				n.sequence = 20
				n.sync()
				n.remote.restore(11, a, b)
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-443-tcp:443:a:700", wantPanel: "443:a:700",
		},
		{
			name: "the node goes back to a backup from before two inbounds swapped tags", rows: []model.Inbound{alpha, beta},
			steps: func(n *syncedNode) {
				for _, name := range []struct{ remark, tag string }{{"b", "gamma"}, {"a", "beta"}, {"b", "alpha"}} {
					n.edit(name.remark, func(ib *model.Inbound) { ib.Tag = name.tag })
					n.sync()
				}
				n.sequence = 20
				n.sync()
				n.remote.restore(11, alpha, beta)
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:beta:443:a:700 2:alpha:444:b:5", wantPanel: "443:a:700 444:b:5",
		},
		{
			name: "the node goes back to a backup and has changed more since than the panel had seen", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.sequence, n.run = 11, "data/first/10"
				n.sync()
				n.remove("b")
				n.add("later", 555, heldUUID)
				n.sequence = 20
				n.sync()
				n.remote.restore(11, a, b)
				n.sequence, n.run = 40, "data/second/11"
			},
			wantNode: "1:in-443-tcp:443:a:700 11:in-555-tcp:555:later:0", wantPanel: "443:a:700 555:later:0",
		},
		{
			name: "the node is restarted", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.sequence, n.run = 11, "data/first/10"
				n.sync()
				n.remote.change(1, func(ib *model.Inbound) { ib.Remark = "renamed there" })
				n.sequence, n.run = 13, "data/second/12"
			},
			wantNode: "1:in-443-tcp:443:renamed there:700 2:in-444-tcp:444:b:5", wantPanel: "443:renamed there:700 444:b:5",
		},
		{
			name: "three inbounds take each other's ports", rows: []model.Inbound{a, b, c},
			steps: func(n *syncedNode) {
				n.setStatus("offline")
				n.movePort("c", 555)
				n.movePort("b", 445)
				n.movePort("a", 444)
				n.movePort("c", 443)
				n.setStatus("online")
			},
			wantNode:  "1:in-444-tcp:444:a:700 2:in-445-tcp:445:b:5 3:in-443-tcp:443:c:9",
			wantPanel: "444:a:700 445:b:5 443:c:9",
		},
		{
			name: "the node refuses one of two inbounds that swap ports", rows: []model.Inbound{alpha, beta},
			steps: func(n *syncedNode) {
				n.remote.refuse = func(ib *model.Inbound) bool { return ib.Remark == "b" }
				swapPorts(n)
				n.edit("b", func(ib *model.Inbound) { ib.StreamSettings = `{"network":"grpc"}` })
			},
			wantNode: "1:alpha:443:a:700 2:beta:444:b:5", wantPanel: "444:a:700 443:b:5", wantDirty: true,
		},
		{
			name: "the node fails half way through a swap of ports", rows: []model.Inbound{alpha, beta},
			steps: func(n *syncedNode) {
				aside := false
				n.remote.refuse = func(ib *model.Inbound) bool {
					failed := aside
					aside = aside || !ib.Enable
					return failed
				}
				swapPorts(n)
				n.sync()
				n.remote.refuse = nil
			},
			wantNode: "1:alpha:444:a:700 2:beta:443:b:5", wantPanel: "444:a:700 443:b:5",
		},
		{
			name: "one of two inbounds that swap tags stays aside while the other one is used",
			rows: []model.Inbound{alpha, beta, identityInbound("gamma", 445, "c", "22222222-2222-4222-8222-222222222222", 9)},
			steps: func(n *syncedNode) {
				aside := false
				n.remote.refuse = func(ib *model.Inbound) bool {
					aside = aside || !ib.Enable
					return aside && ib.Enable && ib.Remark == "c"
				}
				n.setStatus("offline")
				n.edit("c", func(ib *model.Inbound) { ib.Tag, ib.Port = "delta", 446 })
				n.edit("b", func(ib *model.Inbound) { ib.Tag = "gamma" })
				n.edit("c", func(ib *model.Inbound) { ib.Tag = "beta" })
				// "a" asks for the port of "c" first, which sets the later one of the two aside.
				n.edit("a", func(ib *model.Inbound) { ib.Port = 445 })
				n.setStatus("online")
				n.sync()
				n.remote.change(2, func(ib *model.Inbound) { ib.Up = 105 })
				n.sync()
				n.remote.refuse = nil
			},
			wantNode: "1:alpha:445:a:700 2:gamma:444:b:105 3:beta:446:c:9", wantPanel: "445:a:700 444:b:105 446:c:9",
		},
		{
			name: "the answer is lost while two inbounds swap ports and one is edited again", rows: []model.Inbound{
				{Tag: "alpha", Port: 443, Remark: "a", Protocol: model.VLESS, Enable: true, Up: 700, StreamSettings: `{"network":"tcp"}`, Settings: `{"clients":[],"decryption":"none"}`}, beta,
			}, selected: []string{"alpha", "beta"},
			steps: func(n *syncedNode) {
				n.remote.lose = func(ib *model.Inbound) bool { return !ib.Enable }
				swapPorts(n)
				n.sync()
				n.remote.lose = nil
				n.edit("a", func(ib *model.Inbound) { ib.StreamSettings = `{"network":"grpc"}` })
			},
			wantNode: "1:alpha:444:a:700 2:beta:443:b:5", wantPanel: "444:a:700 443:b:5",
		},
		{
			name: "the node goes back to a backup from before two inbounds swapped ports", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				for _, move := range []struct {
					remark string
					port   int
				}{{"b", 555}, {"a", 444}, {"b", 443}} {
					n.movePort(move.remark, move.port)
					n.sync()
				}
				n.sequence = 20
				n.sync()
				n.remote.restore(11, a, b)
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-444-tcp:444:a:700 2:in-443-tcp:443:b:5", wantPanel: "444:a:700 443:b:5",
		},
		{
			name: "edited while the node moves the inbound and uses its tag itself", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.setStatus("offline")
				n.edit("a", func(ib *model.Inbound) { ib.StreamSettings = `{"network":"grpc"}` })
				nodeMoves(n)
				n.setStatus("online")
			},
			wantNode: "1:in-445-tcp:445:a:700 2:in-444-tcp:444:b:5 3:in-443-tcp:443:private:3", wantPanel: "445:a:700 444:b:5 443:private:3",
		},
		{
			name: "the node moves an inbound and uses its tag itself", rows: []model.Inbound{a, b}, steps: nodeMoves,
			wantNode: "1:in-445-tcp:445:a:700 2:in-444-tcp:444:b:5 3:in-443-tcp:443:private:3", wantPanel: "445:a:700 444:b:5 443:private:3",
		},
		{
			name: "it moves to another port after the answer to its creation was lost", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.remote.lose = func(ib *model.Inbound) bool { return ib.Remark == "new" }
				n.add("new", 445, heldUUID)
				n.sync()
				n.remote.lose = nil
				n.movePort("new", 446)
			},
			wantNode: "1:in-443-tcp:443:a:700 2:in-446-tcp:446:new:0", wantPanel: "443:a:700 446:new:0",
		},
		{
			name: "one with a tag of its own moves to another port after that", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.remote.lose = func(ib *model.Inbound) bool { return ib.Remark == "new" }
				fresh := identityInbound("edge", 445, "new", heldUUID, 0)
				fresh.NodeID, fresh.UserId = &n.node.Id, 1
				if _, _, err := n.svc.AddInbound(&fresh); err != nil {
					n.t.Fatal(err)
				}
				n.sync()
				n.remote.lose = nil
				n.edit("new", func(ib *model.Inbound) { ib.Port = 446 })
			},
			wantNode: "1:in-443-tcp:443:a:700 2:edge:446:new:0", wantPanel: "443:a:700 446:new:0",
		},
		{
			name: "it is deleted after the answer to its creation was lost", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.remote.lose = func(ib *model.Inbound) bool { return ib.Remark == "new" }
				n.add("new", 445, heldUUID)
				n.sync()
				n.remote.lose = nil
				n.remove("new")
			},
			wantNode: "1:in-443-tcp:443:a:700", wantPanel: "443:a:700",
		},
		{
			name: "it moves to another port after the node refused it and took its place for the same client", rows: []model.Inbound{a},
			steps: func(n *syncedNode) {
				n.remote.refuse = func(*model.Inbound) bool { panic(http.ErrAbortHandler) }
				n.add("new", 445, heldUUID)
				n.sync()
				n.remote.refuse = func(ib *model.Inbound) bool { return ib.Port == 445 }
				n.sync()
				n.remote.mu.Lock()
				private := identityInbound("in-445-tcp", 445, "private", heldUUID, 3)
				private.Id = n.remote.nextID
				n.remote.rows[private.Id], n.remote.nextID = &private, private.Id+1
				n.remote.mu.Unlock()
				n.movePort("new", 446)
			},
			wantNode: "1:in-443-tcp:443:a:700 2:in-445-tcp:445:private:3 3:in-446-tcp:446:new:0", wantPanel: "443:a:700 446:new:0 445:private:3",
		},
		{
			name: "switched off right after the node moved it", rows: []model.Inbound{a, b},
			steps:    func(n *syncedNode) { nodeMovesOnly(n); disable(n) },
			wantNode: "1:in-445-tcp:445:a:700:off 2:in-444-tcp:444:b:5", wantPanel: "445:a:700 444:b:5",
		},
		{
			name: "switched off right after the node moved it and used its tag itself", rows: []model.Inbound{a, b},
			steps:    func(n *syncedNode) { nodeMoves(n); disable(n) },
			wantNode: "1:in-445-tcp:445:a:700:off 2:in-444-tcp:444:b:5 3:in-443-tcp:443:private:3", wantPanel: "445:a:700 444:b:5 443:private:3",
		},
		{
			name: "deleted right after the node moved it", rows: []model.Inbound{a, b},
			steps:    func(n *syncedNode) { nodeMovesOnly(n); n.remove("a") },
			wantNode: "2:in-444-tcp:444:b:5", wantPanel: "444:b:5",
		},
		{
			name: "deleted right after the node moved it and used its tag itself", rows: []model.Inbound{a, b},
			steps:    func(n *syncedNode) { nodeMoves(n); n.remove("a") },
			wantNode: "2:in-444-tcp:444:b:5 3:in-443-tcp:443:private:3", wantPanel: "444:b:5 443:private:3",
		},
		{
			name: "an edit waits while the node goes back to a backup from before the inbound took another's port", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.movePort("a", 555)
				n.sync()
				n.movePort("b", 443)
				n.sequence = 20
				n.sync()
				n.setStatus("offline")
				n.edit("b", func(ib *model.Inbound) { ib.StreamSettings = `{"network":"grpc"}` })
				n.remote.restore(11, a, b)
				n.sequence = 11
				n.setStatus("online")
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-555-tcp:555:a:700 2:in-443-tcp:443:b:5", wantPanel: "555:a:700 443:b:5",
		},
		{
			name: "the node goes back to a backup from before a port edit and a deletion", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.movePort("b", 8443)
				n.sync()
				n.remove("b")
				n.sequence = 20
				n.sync()
				n.remote.restore(11, a, b)
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-443-tcp:443:a:700", wantPanel: "443:a:700",
		},
		{
			name: "the node goes back to a backup from before the first client of an inbound deleted since", rows: []model.Inbound{a, b},
			steps: func(n *syncedNode) {
				n.movePort("b", 8443)
				n.sync()
				n.remove("b")
				n.sequence = 20
				n.sync()
				empty := b
				empty.Settings = `{"clients":[],"decryption":"none"}`
				n.remote.restore(11, a, empty)
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-443-tcp:443:a:700", wantPanel: "443:a:700",
		},
		{
			name: "an inbound is deleted while a swap of ports has it set aside", rows: []model.Inbound{
				{Tag: "alpha", Port: 443, Remark: "a", Protocol: model.VLESS, Enable: true, Up: 700, StreamSettings: `{"network":"tcp"}`, Settings: `{"clients":[],"decryption":"none"}`}, beta,
			},
			steps: func(n *syncedNode) {
				n.remote.lose = func(ib *model.Inbound) bool { return !ib.Enable }
				swapPorts(n)
				n.sync()
				n.remote.lose = nil
				n.setStatus("offline")
				n.edit("a", func(ib *model.Inbound) { ib.StreamSettings = `{"network":"grpc"}` })
				n.remove("a")
				n.setStatus("online")
			},
			wantNode: "2:beta:443:b:5", wantPanel: "443:b:5",
		},
		{
			name: "an inbound shares its port with one below the node", rows: []model.Inbound{below, a},
			steps: func(n *syncedNode) {
				n.edit("a", func(ib *model.Inbound) { ib.Remark = "edited" })
				n.edit("below", func(ib *model.Inbound) { ib.Remark = "edited below" })
			},
			wantNode: "1:n7-in-443-tcp:443:edited below:50 2:in-443-tcp:443:edited:700", wantPanel: "443:edited below:50 443:edited:700",
		},
		{
			name: "an inbound is added on a port that one below the node has", rows: []model.Inbound{below},
			steps:    func(n *syncedNode) { n.add("fresh", 443, oursUUID) },
			wantNode: "1:n7-in-443-tcp:443:below:50 2:in-443-tcp:443:fresh:0", wantPanel: "443:below:50 443:fresh:0",
		},
		{
			name: "an inbound is added on a port that one below the node has, which this panel does not manage",
			rows: []model.Inbound{below}, selected: []string{},
			steps:    func(n *syncedNode) { n.add("fresh", 443, oursUUID) },
			wantNode: "1:n7-in-443-tcp:443:below:50 2:in-443-tcp:443:fresh:0", wantPanel: "443:fresh:0",
		},
		{
			name: "an inbound moves to a port that one below the node has", rows: []model.Inbound{below, b},
			steps:    func(n *syncedNode) { n.movePort("b", 443) },
			wantNode: "1:n7-in-443-tcp:443:below:50 2:in-443-tcp:443:b:5", wantPanel: "443:below:50 443:b:5",
		},
		{
			name: "the node gives a deleted inbound's id to one of its own", rows: []model.Inbound{a, b}, selected: []string{"in-443-tcp", "in-444-tcp"},
			steps: func(n *syncedNode) {
				n.remove("b")
				n.sequence = 20
				n.sync()
				n.remote.restore(11, a, identityInbound("in-9000-tcp", 9000, "private", privateUUID, 5))
				n.sequence = 11
				n.sync()
				n.sequence = 25
			},
			wantNode: "1:in-443-tcp:443:a:700 2:in-9000-tcp:9000:private:5", wantPanel: "443:a:700",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := "all"
			if tc.selected != nil {
				mode = "selected"
			}
			n := newSyncedNode(t, mode, tc.selected, tc.rows...)
			tc.steps(n)
			for range 3 {
				n.sync()
			}
			if got := n.remote.state(); got != tc.wantNode {
				t.Errorf("node holds  %q\nwant        %q", got, tc.wantNode)
			}
			if got := n.panel(); got != tc.wantPanel {
				t.Errorf("panel holds %q\nwant        %q", got, tc.wantPanel)
			}
			if got := reloadNode(t, n.node.Id).ConfigDirty; got != tc.wantDirty {
				t.Errorf("config pending = %t, want %t", got, tc.wantDirty)
			}
		})
	}
}

// restore puts the node back to rows, which take ids from 1 on, as a database backup does.
func (n *inboundNode) restore(nextID int, rows ...model.Inbound) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rows, n.nextID = make(map[int]*model.Inbound, len(rows)), nextID
	for i := range rows {
		row := rows[i]
		row.Id = i + 1
		n.rows[row.Id] = &row
	}
}

func (n *inboundNode) change(id int, change func(*model.Inbound)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change(n.rows[id])
}

// The node runs its own inbound on the tag of one it refused; nothing done to the panel's may reach it.
func TestLiveChangesStayOffAnInboundTheNodeRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(n *syncedNode) error
	}{
		{"a client is added", func(n *syncedNode) error {
			_, err := (&ClientService{}).Create(n.svc, &ClientCreatePayload{
				Client:     model.Client{Email: "newcomer", ID: "44444444-4444-4444-8444-444444444444", Enable: true, SubID: "s-newcomer"},
				InboundIds: []int{n.row("held").Id},
			})
			return err
		}},
		{"a client is deleted", func(n *syncedNode) error {
			_, err := (&ClientService{}).DeleteByEmail(n.svc, "held", false)
			return err
		}},
		{"a client runs out", func(n *syncedNode) error {
			if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "held").
				Update("expiry_time", time.Now().Add(-time.Hour).UnixMilli()).Error; err != nil {
				return err
			}
			_, _, err := n.svc.AddTraffic(nil, nil)
			return err
		}},
		{"its counters are reset", func(n *syncedNode) error {
			db := database.GetDB()
			if err := db.Create(&model.NodePendingInboundReset{InboundId: n.row("held").Id, NodeId: n.node.Id, QueuedAt: 1}).Error; err != nil {
				return err
			}
			rt, err := runtime.GetManager().RuntimeFor(&n.node.Id)
			if err != nil {
				return err
			}
			return n.svc.DeliverNodeResets(n.t.Context(), n.node.Id, rt)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "selected", []string{"in-443-tcp"},
				identityInbound("in-443-tcp", 443, "a", oursUUID, 700), identityInbound("in-444-tcp", 444, "private", privateUUID, 5))
			n.add("held", 444, heldUUID)
			n.sync()
			n.remote.mu.Lock()
			n.remote.log = nil
			n.remote.mu.Unlock()
			if err := tc.change(n); err != nil {
				t.Fatal(err)
			}
			n.remote.mu.Lock()
			calls := append(n.clientCalls, n.remote.log...)
			n.remote.mu.Unlock()
			if len(calls) != 0 {
				t.Fatalf("the node was asked for %v", calls)
			}
		})
	}
}

// A panel upgraded while a node was away recorded none of its deletions: what serves this panel's clients
// there and belongs to no inbound here was deleted, what the node made for itself was not.
func TestUpgradedPanelDropsWhatAPendingNodeStillHolds(t *testing.T) {
	n := newSyncedNode(t, "all", nil,
		identityInbound("in-443-tcp", 443, "a", oursUUID, 700), identityInbound("in-444-tcp", 444, "b", heldUUID, 5))
	db := database.GetDB()
	n.setStatus("offline")
	n.remove("b")
	n.movePort("a", 8443)
	for _, recorded := range []any{&model.NodePendingInboundDelete{}, &model.NodeInboundLink{}} {
		if err := db.Where("1 = 1").Delete(recorded).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.NodePendingInboundDelete{NodeId: n.node.Id}).Error; err != nil {
		t.Fatal(err)
	}
	own := identityInbound("in-9000-tcp", 9000, "private", privateUUID, 5)
	own.Id = 3
	// It serves a client of this panel, but on a server the node only reports.
	firstNode := 1
	below := identityInbound("in-9001-tcp", 9001, "a", oursUUID, 6)
	below.Id, below.NodeID, below.OriginNodeGuid = 4, &firstNode, "below-guid"
	n.remote.mu.Lock()
	n.remote.rows[3], n.remote.rows[4], n.remote.nextID, n.remote.oldCatalog = &own, &below, 5, true
	n.remote.mu.Unlock()
	n.setStatus("online")
	for range 3 {
		n.sync()
	}
	if got, want := n.remote.state(), "3:in-9000-tcp:9000:private:5 4:in-9001-tcp:9001:a:6 5:in-8443-tcp:8443:a:0"; got != want {
		t.Fatalf("node holds %q, want %q", got, want)
	}
	var waiting int64
	if err := db.Model(&model.NodePendingInboundDelete{}).Where("settled_at = 0").Count(&waiting).Error; err != nil || waiting != 0 {
		t.Fatalf("%d deletions still wait after a clean pass (%v)", waiting, err)
	}
}
