package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// inboundNode is a node that stores inbounds, refuses a taken port and replaces a taken tag, as a real panel does.
type inboundNode struct {
	mu     sync.Mutex
	rows   map[int]*model.Inbound
	nextID int
	log    []string
	// refuse and lose fail a write: before the node stores it, or after, as when the answer is lost.
	refuse, lose func(*model.Inbound) bool
	// idle is a port nothing serves on: a fallback there is refused, unless the inbound has it already. With
	// knowsServing so is one to a port that no inbound which is on has.
	idle         string
	knowsServing bool
	// asV3130 refuses a fallback like v3.13.0, which says neither which one nor that it is one.
	asV3130 bool
	// guid is what the node calls itself in the inbounds it runs.
	guid string
	// oldCatalog leaves out which server an inbound runs on, as builds before that field do.
	oldCatalog bool
	// oldSchedules is a build that runs every reset schedule by its own clock.
	oldSchedules bool
	// oldFlags is a build without the switches for the subscription and the flow.
	oldFlags bool
}

func startInboundNode(t *testing.T, rows ...model.Inbound) (*inboundNode, *httptest.Server) {
	t.Helper()
	n := &inboundNode{rows: map[int]*model.Inbound{}, nextID: 1}
	for i := range rows {
		row := rows[i]
		row.Id = n.nextID
		n.rows[row.Id] = &row
		n.nextID++
	}
	reply := func(w http.ResponseWriter, obj any, err error) {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		body := map[string]any{"success": err == nil, "msg": msg, "obj": obj}
		if dests, named := errors.AsType[wirecodec.RefusedFallbacks](err); named {
			body["obj"] = dests
		}
		if reason, typed := errors.AsType[wirecodec.InboundConfigRejection](err); typed {
			body["code"] = reason
		}
		_ = json.NewEncoder(w).Encode(body)
	}
	store := func(r *http.Request, id int) (*model.Inbound, error) {
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		port, _ := strconv.Atoi(r.Form.Get("port"))
		total, _ := strconv.ParseInt(r.Form.Get("total"), 10, 64)
		next := &model.Inbound{
			Id: id, Tag: r.Form.Get("tag"), Port: port, Protocol: model.Protocol(r.Form.Get("protocol")), Listen: r.Form.Get("listen"),
			Remark: r.Form.Get("remark"), Settings: r.Form.Get("settings"), StreamSettings: r.Form.Get("streamSettings"), Enable: r.Form.Get("enable") == "true",
			Total: total, TrafficReset: r.Form.Get("trafficReset"), TrafficResetZone: r.Form.Get("trafficResetZone"),
			ExcludeFromSub: r.Form.Get("excludeFromSub") == "true", DisableFlow: r.Form.Get("disableFlow") == "true",
		}
		if old := n.rows[id]; old != nil && r.Form.Get("namesChanges") == "true" {
			next.NamesChanges, next.ChangedFields, next.ChangedClients = true, r.Form["changedFields"], r.Form["changedClients"]
			next.RemovedClients = r.Form["removedClients"]
			if err := mergeNamedPush(next, old); err != nil {
				return nil, err
			}
		}
		if n.oldSchedules {
			next.TrafficResetZone = ""
		}
		if n.oldFlags {
			next.ExcludeFromSub, next.DisableFlow = false, false
		}
		if n.refuse != nil && n.refuse(next) {
			if n.asV3130 {
				return nil, wirecodec.InboundValidationFailed
			}
			return nil, fmt.Errorf("refused %s", next.Tag)
		}
		var refused wirecodec.RefusedFallbacks
		for _, rule := range settingsFallbacks(next.Settings) {
			_, to, local := strings.Cut(fmt.Sprint(rule["dest"]), "127.0.0.1:")
			stored := n.rows[id] != nil && slices.ContainsFunc(settingsFallbacks(n.rows[id].Settings), func(r map[string]any) bool { return r["dest"] == rule["dest"] })
			serves := to != n.idle && (!n.knowsServing || slices.ContainsFunc(slices.Collect(maps.Values(n.rows)), func(ib *model.Inbound) bool {
				return ib.Enable && strconv.Itoa(ib.Port) == to
			}))
			if local && !stored && !serves {
				refused = append(refused, fmt.Sprint(rule["dest"]))
			}
		}
		if len(refused) > 0 && n.asV3130 {
			return nil, wirecodec.InboundValidationFailed
		}
		if len(refused) > 0 {
			return nil, refused
		}
		for _, other := range n.rows {
			sameHost := (other.NodeID == nil) == (n.rows[id] == nil || n.rows[id].NodeID == nil)
			if other.Id != id && other.Port == next.Port && sameHost {
				return nil, fmt.Errorf("port %d is taken by %d", next.Port, other.Id)
			}
		}
		auto := fmt.Sprintf("in-%d-tcp", next.Port)
		if old := n.rows[id]; old != nil {
			auto = nodeTagPrefix(old.NodeID) + auto
		}
		for i := 1; slices.ContainsFunc(slices.Collect(maps.Values(n.rows)), func(other *model.Inbound) bool {
			return other.Id != id && other.Tag == next.Tag
		}); i++ {
			if next.Tag = auto; i > 1 {
				next.Tag = fmt.Sprintf("%s-%d", auto, i)
			}
		}
		if old := n.rows[id]; old != nil {
			next.Up, next.Down, next.NodeID, next.OriginNodeGuid = old.Up, old.Down, old.NodeID, old.OriginNodeGuid
			next.TrafficResetZone = cmp.Or(next.TrafficResetZone, old.TrafficResetZone)
		}
		n.rows[id], n.nextID = next, max(n.nextID, id+1)
		if n.lose != nil && n.lose(next) {
			panic(http.ErrAbortHandler)
		}
		return next, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/panel/api/inbounds/")
		verb, rawID, _ := strings.Cut(path, "/")
		id, _ := strconv.Atoi(rawID)
		if verb != "catalog" && verb != "get" {
			n.log = append(n.log, path)
		}
		switch verb {
		case "catalog", "list":
			list := make([]*model.Inbound, 0, len(n.rows))
			for _, row := range n.rows {
				listed := n.report(row)
				if verb == "catalog" && n.oldCatalog {
					listed.OriginNodeGuid = ""
				}
				list = append(list, listed)
			}
			slices.SortFunc(list, func(a, b *model.Inbound) int { return a.Id - b.Id })
			reply(w, list, nil)
		case "get":
			reply(w, n.rows[id], nil)
		case "add":
			row, err := store(r, n.nextID)
			reply(w, row, err)
		case "update":
			row, err := store(r, id)
			reply(w, row, err)
		case "del":
			delete(n.rows, id)
			reply(w, id, nil)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return n, srv
}

// mergeNamedPush is what UpdateInbound does on a node with a push that names its changes.
func mergeNamedPush(push, stored *model.Inbound) error {
	if err := keepUnclaimedParts(push, stored); err != nil || push.Protocol != stored.Protocol {
		return err
	}
	fields, _ := settingsObject(push.Settings)
	listed, err := ParseInboundSettingsClients(push.Settings)
	if err != nil {
		return err
	}
	held, err := ParseInboundSettingsClients(stored.Settings)
	if err != nil {
		return err
	}
	_, _, err = (&InboundService{}).keepUnremovedClients(database.GetDB(), push, stored, fields, held, listed)
	return err
}

// report is row as the node shows it, with the server it runs on.
func (n *inboundNode) report(row *model.Inbound) *model.Inbound {
	shown := *row
	if shown.NodeID == nil {
		shown.OriginNodeGuid = cmp.Or(shown.OriginNodeGuid, n.guid)
	}
	return &shown
}

// writes forgets the requests until now, or lists those that wrote an inbound since.
func (n *inboundNode) writes(forget bool) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if forget {
		n.log = nil
	}
	return slices.DeleteFunc(slices.Clone(n.log), func(path string) bool { return !strings.HasPrefix(path, "update/") && path != "add" })
}

// state renders "id:tag:port:remark:up" per inbound, in id order, with ":off" behind a disabled one.
func (n *inboundNode) state() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := make([]int, 0, len(n.rows))
	for id := range n.rows {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		row := n.rows[id]
		entry := fmt.Sprintf("%d:%s:%d:%s:%d", id, row.Tag, row.Port, row.Remark, row.Up)
		if !row.Enable {
			entry += ":off"
		}
		out = append(out, entry)
	}
	return strings.Join(out, " ")
}

const (
	oursUUID    = "11111111-1111-4111-8111-111111111111"
	privateUUID = "99999999-9999-4999-8999-999999999999"
)

func identityInbound(tag string, port int, remark, uuid string, up int64) model.Inbound {
	return model.Inbound{
		Tag: tag, Port: port, Remark: remark, Protocol: model.VLESS, Enable: true, Up: up, StreamSettings: `{"network":"tcp"}`,
		Settings: `{"clients":[{"email":"` + remark + `","id":"` + uuid + `","enable":true,"subId":"s-` + remark + `"}],"decryption":"none"}`,
	}
}

func TestReconcileNodeKeepsInboundIdentity(t *testing.T) {
	type edit struct {
		remark string
		port   int
	}
	for _, tc := range []struct {
		name string
		// node and panel list the inbounds by remark; an owned panel row was reported by the node before.
		node      []model.Inbound
		panel     []model.Inbound
		owned     bool
		edits     []edit
		wantNode  string
		wantError string
	}{
		{
			name:  "an edited port moves the same inbound and keeps its counters",
			node:  []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 700)},
			panel: []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 700)},
			owned: true, edits: []edit{{"a", 8443}},
			wantNode: "1:in-8443-tcp:8443:a:700",
		},
		{
			name:      "a new inbound does not take over the node's own one on the same port",
			node:      []model.Inbound{identityInbound("in-443-tcp", 443, "private", privateUUID, 5)},
			panel:     []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 0)},
			wantNode:  "1:in-443-tcp:443:private:5",
			wantError: `holds "in-443-tcp"`,
		},
		{
			name: "a port edit onto the node's own inbound changes neither",
			node: []model.Inbound{
				identityInbound("in-443-tcp", 443, "a", oursUUID, 700),
				identityInbound("in-444-tcp", 444, "private", privateUUID, 5),
			},
			panel: []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 700)},
			owned: true, edits: []edit{{"a", 444}},
			wantNode:  "1:in-443-tcp:443:a:700 2:in-444-tcp:444:private:5",
			wantError: `holds "in-444-tcp"`,
		},
		{
			name: "a port edit under a custom tag onto the node's own inbound changes neither",
			node: []model.Inbound{
				identityInbound("alpha", 443, "a", oursUUID, 700),
				identityInbound("custom", 444, "private", privateUUID, 5),
			},
			panel: []model.Inbound{identityInbound("alpha", 443, "a", oursUUID, 700)},
			owned: true, edits: []edit{{"a", 444}},
			wantNode:  "1:alpha:443:a:700 2:custom:444:private:5",
			wantError: `holds "custom"`,
		},
		{
			name:     "an add whose answer was lost is recognised by its clients",
			node:     []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 3)},
			panel:    []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 0)},
			wantNode: "1:in-443-tcp:443:a:3",
		},
		{
			name:     "ours under a tag the node chose is taken over in place",
			node:     []model.Inbound{identityInbound("custom", 443, "a", oursUUID, 3)},
			panel:    []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 0)},
			wantNode: "1:in-443-tcp:443:a:3",
		},
		{
			name:      "the node's own inbound under another tag is left alone too",
			node:      []model.Inbound{identityInbound("custom", 443, "private", privateUUID, 3)},
			panel:     []model.Inbound{identityInbound("in-443-tcp", 443, "a", oursUUID, 0)},
			wantNode:  "1:custom:443:private:3",
			wantError: `holds "custom"`,
		},
		{
			name: "one inbound takes the port another one leaves",
			node: []model.Inbound{
				identityInbound("in-443-tcp", 443, "a", oursUUID, 1),
				identityInbound("in-444-tcp", 444, "b", oursUUID, 2),
			},
			panel: []model.Inbound{
				identityInbound("in-443-tcp", 443, "a", oursUUID, 1),
				identityInbound("in-444-tcp", 444, "b", oursUUID, 2),
			},
			owned: true, edits: []edit{{"b", 555}, {"a", 444}},
			wantNode: "1:in-444-tcp:444:a:1 2:in-555-tcp:555:b:2",
		},
		{
			name: "two inbounds that swapped ports keep their own copies",
			node: []model.Inbound{
				identityInbound("in-443-tcp", 443, "a", oursUUID, 1),
				identityInbound("in-444-tcp", 444, "b", oursUUID, 2),
			},
			panel: []model.Inbound{
				identityInbound("in-443-tcp", 443, "a", oursUUID, 1),
				identityInbound("in-444-tcp", 444, "b", oursUUID, 2),
			},
			owned: true, edits: []edit{{"b", 555}, {"a", 444}, {"b", 443}},
			wantNode: "1:in-444-tcp:444:a:1 2:in-443-tcp:443:b:2",
		},
		{
			name: "two inbounds with tags of their own swapped ports",
			node: []model.Inbound{
				identityInbound("alpha", 443, "a", oursUUID, 1),
				identityInbound("beta", 444, "b", oursUUID, 2),
			},
			panel: []model.Inbound{
				identityInbound("alpha", 443, "a", oursUUID, 1),
				identityInbound("beta", 444, "b", oursUUID, 2),
			},
			owned: true, edits: []edit{{"b", 555}, {"a", 444}, {"b", 443}},
			wantNode: "1:alpha:444:a:1 2:beta:443:b:2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			db := database.GetDB()
			remote, ts := startInboundNode(t, tc.node...)
			node := reconcileTestNode(t, ts, "identity", "all", nil)
			node.Guid = "identity-guid"
			if err := db.Model(node).Update("guid", node.Guid).Error; err != nil {
				t.Fatal(err)
			}
			svc := InboundService{}
			for _, row := range tc.panel {
				row.NodeID, row.UserId, row.Tag = &node.Id, 1, fmt.Sprintf("n%d-%s", node.Id, row.Tag)
				if tc.owned {
					row.OriginNodeGuid = node.Guid
				}
				if err := db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, e := range tc.edits {
				var row model.Inbound
				if err := db.Where("remark = ?", e.remark).Take(&row).Error; err != nil {
					t.Fatal(err)
				}
				row.Port = e.port
				if _, _, err := svc.UpdateInbound(&row); err != nil {
					t.Fatalf("edit %s: %v", e.remark, err)
				}
			}

			rt := runtime.NewRemote(node, nil)
			err := svc.ReconcileNode(context.Background(), rt, node)
			switch {
			case tc.wantError == "" && err != nil:
				t.Fatalf("ReconcileNode: %v (node calls %v)", err, remote.log)
			case tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)):
				t.Fatalf("ReconcileNode error = %v, want one naming %q", err, tc.wantError)
			}
			if got := remote.state(); got != tc.wantNode {
				t.Fatalf("node holds %q\nwant %q\ncalls %v", got, tc.wantNode, remote.log)
			}
			if tc.wantError != "" {
				return
			}
			var owed int64
			if err := db.Table("inbounds").Joins("LEFT JOIN node_inbound_links AS link ON link.inbound_id = inbounds.id").
				Where("link.tag IS NULL OR link.tag <> inbounds.tag OR link.remote_id = 0").Count(&owed).Error; err != nil || owed != 0 {
				t.Fatalf("%d inbounds are not tied to their copy after a clean pass (%v)", owed, err)
			}
		})
	}
}

// The node took an add whose answer was lost. Without a client to go by, its copy has to be known by the config,
// also where a protocol has no stream settings or the node fills in a value of its own.
func TestPanelKnowsAnInboundWithoutClientsAgain(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	db := database.GetDB()
	node := &model.Node{Name: "n", Scheme: "http", Address: "127.0.0.1", Port: 1, BasePath: "/", ApiToken: "t", Enable: true, Status: "offline", PanelVersion: "v3.13.0"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		name             string
		protocol         model.Protocol
		settings, stream string
		other            string
	}{
		{"vless", model.VLESS, `{"clients":[],"decryption":"none","fallbacks":[]}`, `{"network":"tcp","security":"none"}`, `{"network":"ws","security":"none"}`},
		{"mtproto", model.MTProto, `{"fakeTlsDomain":"www.cloudflare.com","clients":[]}`, "", ""},
		{"mtproto through Xray", model.MTProto, `{"fakeTlsDomain":"www.cloudflare.com","routeThroughXray":true,"clients":[]}`, "", ""},
		{"amneziawg", model.AmneziaWG, `{}`, "", ""},
		{"tuic", model.TUIC, `{"clients":[],"congestion_control":"bbr","certificate":"/a","private_key":"/b"}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ours := &model.Inbound{UserId: 1, NodeID: &node.Id, Port: 20000 + i, Enable: true, Protocol: tc.protocol, Settings: tc.settings, StreamSettings: tc.stream}
			if _, _, err := (&InboundService{}).AddInbound(ours); err != nil {
				t.Fatal(err)
			}
			pushed, err := (&InboundService{}).buildInboundForNodePush(db, ours)
			if err != nil {
				t.Fatal(err)
			}
			held := *pushed
			held.Id, held.NodeID, held.Tag = 0, nil, "copy"
			if _, _, err := (&InboundService{FromNodeSync: true, MasterGuid: "master"}).AddInbound(&held); err != nil {
				t.Fatal(err)
			}
			if !sharesInboundIdentity(ours, &held) {
				t.Errorf("not known again\npanel %s %q\nnode  %s %q", ours.Settings, ours.StreamSettings, held.Settings, held.StreamSettings)
			}
			if tc.other != "" {
				held.StreamSettings = tc.other
			} else {
				held.Settings = strings.NewReplacer("cloudflare", "example", `"bbr"`, `"cubic"`, `"privateKey": "`, `"privateKey": "x`).Replace(held.Settings)
			}
			if sharesInboundIdentity(ours, &held) {
				t.Errorf("another config is taken for ours: %s %q", held.Settings, held.StreamSettings)
			}
			if err := db.Delete(&model.Inbound{}, held.Id).Error; err != nil {
				t.Fatal(err)
			}
		})
	}
}
