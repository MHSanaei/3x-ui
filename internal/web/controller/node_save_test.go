package controller

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// panelStub answers a node probe as the panel process instance with panelGuid guid.
func panelStub(t *testing.T, instance, guid string, probes *atomic.Int32) (host string, port int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/server/descendants") {
			http.NotFound(w, r)
			return
		}
		if probes != nil {
			probes.Add(1)
		}
		w.Header().Set(wirecodec.InstanceHeader, instance)
		_, _ = fmt.Fprintf(w, `{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3.13.0","panelGuid":%q,"uptime":7,"netIO":{"up":3,"down":4}}}`, guid)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err = strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return u.Hostname(), port
}

func postNode(t *testing.T, engine *gin.Engine, path string, node map[string]any) (ok bool, msg string) {
	t.Helper()
	body := map[string]any{"scheme": "http", "basePath": "/", "apiToken": "token", "enable": true, "allowPrivateAddress": true}
	for k, v := range node {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/nodes"+path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	var reply struct {
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%s: %s", path, w.Body.String())
	}
	return reply.Success, reply.Msg
}

func storedNodes(t *testing.T) []model.Node {
	t.Helper()
	var nodes []model.Node
	if err := database.GetDB().Order("id").Find(&nodes).Error; err != nil {
		t.Fatal(err)
	}
	return nodes
}

func TestAddNodeRefusesThisPanelAndAServerAlreadyConnected(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	selfHost, selfPort := panelStub(t, global.PanelInstance, "own-guid", nil)
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "self", "address": selfHost, "port": selfPort}); ok || !strings.Contains(msg, "this panel itself") {
		t.Fatalf("adding the panel to itself: ok=%t %q", ok, msg)
	}

	host, port := panelStub(t, "process-1", "server-guid", nil)
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "first", "address": host, "port": port}); !ok {
		t.Fatalf("add: %s", msg)
	}
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "again", "address": host, "port": port, "remark": "same server"}); ok || !strings.Contains(msg, "already connected as node 1") {
		t.Fatalf("adding one server twice: ok=%t %q", ok, msg)
	}
	// A cloned server repeats the GUID but is another process, and stays allowed.
	cloneHost, clonePort := panelStub(t, "process-2", "server-guid", nil)
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "clone", "address": cloneHost, "port": clonePort}); !ok {
		t.Fatalf("add a clone: %s", msg)
	}
	if nodes := storedNodes(t); len(nodes) != 2 || nodes[0].Name != "first" || nodes[1].Name != "clone" {
		t.Fatalf("stored nodes = %+v, want first and clone", nodes)
	}
}

func TestAddNodeStoresWhatWasAsked(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	host, port := panelStub(t, "process-3", "guid-3", nil)
	if ok, msg := postNode(t, engine, "/add", map[string]any{"id": 99, "name": "ready", "address": host, "port": port}); !ok {
		t.Fatalf("add: %s", msg)
	}
	// Nothing listens there: a node saved as disabled need not answer yet.
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "later", "address": "127.0.0.1", "port": 1, "enable": false}); !ok {
		t.Fatalf("add disabled: %s", msg)
	}
	// Through an outbound nothing used to be checked before the node was stored.
	if ok, _ := postNode(t, engine, "/add", map[string]any{"name": "ghost", "address": "127.0.0.1", "port": 1, "outboundTag": "direct"}); ok {
		t.Fatal("a node that does not answer was accepted")
	}
	nodes := storedNodes(t)
	if len(nodes) != 2 {
		t.Fatalf("stored nodes = %+v, want ready and later", nodes)
	}
	if ready := nodes[0]; ready.Id != 1 || ready.Status != "online" || ready.Guid != "guid-3" {
		t.Fatalf("ready = id %d, %s, guid %q; want the first id, identified by the probe", ready.Id, ready.Status, ready.Guid)
	}
	if later := nodes[1]; later.Enable {
		t.Fatal("a node added disabled came up enabled")
	}
}

func TestUpdateNodeProbesOnlyAChangedConnection(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	var probes atomic.Int32
	host, port := panelStub(t, "process-4", "guid-4", &probes)
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "node", "address": host, "port": port}); !ok {
		t.Fatalf("add: %s", msg)
	}
	probes.Store(0)
	if ok, msg := postNode(t, engine, "/update/1", map[string]any{"name": "renamed", "address": host, "port": port, "apiToken": ""}); !ok || probes.Load() != 0 {
		t.Fatalf("rename: ok=%t %q after %d probes, want none", ok, msg, probes.Load())
	}
	// The form sends another mode for a node without TLS than the one stored for it.
	if ok, msg := postNode(t, engine, "/update/1", map[string]any{"name": "renamed", "address": host, "port": port, "apiToken": "", "tlsVerifyMode": "skip"}); !ok || probes.Load() != 0 {
		t.Fatalf("rename in the form: ok=%t %q after %d probes, want none", ok, msg, probes.Load())
	}
	if ok, _ := postNode(t, engine, "/update/1", map[string]any{"name": "moved", "address": "127.0.0.1", "port": 1, "apiToken": "its-own"}); ok {
		t.Fatal("an address that does not answer was accepted")
	}
	otherHost, otherPort := panelStub(t, "process-5", "guid-5", nil)
	if ok, msg := postNode(t, engine, "/update/1", map[string]any{"name": "moved", "address": otherHost, "port": otherPort, "apiToken": "its-own"}); !ok {
		t.Fatalf("move to another server: %s", msg)
	}
	if node := storedNodes(t)[0]; node.Name != "moved" || node.Guid != "guid-5" || node.Status != "online" || !node.ConfigDirty {
		t.Fatalf("after the move: %s guid=%s status=%s pending=%t, want the new server identified and owed the config", node.Name, node.Guid, node.Status, node.ConfigDirty)
	}
}

func TestNodeNameIsTakenOnce(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	add := func(name string, port int) (bool, string) {
		return postNode(t, engine, "/add", map[string]any{"name": name, "address": "127.0.0.1", "port": port, "enable": false})
	}
	for i, name := range []string{"tokyo", "osaka"} {
		if ok, msg := add(name, i+1); !ok {
			t.Fatalf("add %s: %s", name, msg)
		}
	}
	const refusal = `another node is already named "tokyo"`
	if ok, msg := add("tokyo", 3); ok || !strings.Contains(msg, refusal) {
		t.Errorf("a second tokyo: accepted=%t %q, want %q", ok, msg, refusal)
	}
	rename := map[string]any{"name": "tokyo", "address": "127.0.0.1", "port": 2, "enable": false, "apiToken": ""}
	if ok, msg := postNode(t, engine, "/update/2", rename); ok || !strings.Contains(msg, refusal) {
		t.Errorf("osaka renamed to tokyo: accepted=%t %q, want %q", ok, msg, refusal)
	}
	if ok, msg := postNode(t, engine, "/update/1", map[string]any{"name": "tokyo", "address": "127.0.0.1", "port": 9, "enable": false, "apiToken": "its-own"}); !ok {
		t.Errorf("tokyo moved under its own name: %s", msg)
	}
}

// nodeOwnerStub answers as a panel that has the nodes in below, listed by GUID.
func nodeOwnerStub(t *testing.T, instance, guid string, below ...model.NodeSummary) (host string, port int) {
	t.Helper()
	status, statusPort := panelStub(t, instance, guid, nil)
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(status, strconv.Itoa(statusPort))}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/server/descendants") {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": below})
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

// Two panels that are each other's node add a client's usage on one to the other and back, without end.
func TestAddNodeRefusesAPanelThatHasThisOneAsItsNode(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	own, err := (&service.SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	started := global.PanelStarted
	t.Cleanup(func() { global.PanelStarted = started })
	global.PanelStarted = time.Now().Add(-time.Hour)
	on, off := true, false
	for _, tc := range []struct {
		name  string
		guid  string
		below model.NodeSummary
		ok    bool
	}{
		{"enabled there", "other", model.NodeSummary{Guid: own, Enabled: &on}, false},
		{"reported by an older build", "older", model.NodeSummary{Guid: own}, false},
		{"switched off there", "paused", model.NodeSummary{Guid: own, Enabled: &off}, true},
		{"below one of its nodes", "ring", model.NodeSummary{Guid: "middle", Enabled: &on, Below: []model.ServerRef{{Guid: "fourth"}, {Guid: own}}}, false},
		{"below a node switched off there", "open ring", model.NodeSummary{Guid: "middle", Enabled: &off, Below: []model.ServerRef{{Guid: own}}}, true},
		{"another panel is its node", "chain", model.NodeSummary{Guid: "third", Enabled: &on}, true},
		{"a clone of this panel is its node", "over a clone", model.NodeSummary{Guid: own, Instance: "clone", Enabled: &on}, true},
		{"this panel beside a clone of it", "over both", model.NodeSummary{Guid: own, Instance: "clone", Enabled: &on, Below: []model.ServerRef{{Guid: own, Instance: global.PanelInstance}}}, false},
		{"a clone that has this panel as its node", own, model.NodeSummary{Guid: own, Instance: global.PanelInstance, Enabled: &on}, false},
		{"a clone that has this panel's GUID itself", own, model.NodeSummary{Guid: own, Enabled: &on}, true},
	} {
		host, port := nodeOwnerStub(t, "owner "+tc.name, tc.guid, tc.below)
		ok, msg := postNode(t, engine, "/add", map[string]any{"name": tc.name, "address": host, "port": port})
		if ok != tc.ok || !ok && !strings.Contains(msg, "each other's node") {
			t.Errorf("%s: accepted=%t %q, want accepted=%t", tc.name, ok, msg, tc.ok)
		}
	}
}

// A server this panel reaches directly and through a node, or through two nodes, reports a client's usage on
// both ways, and each is added.
func TestAddNodeRefusesAServerReachedOnASecondWay(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	svc := &service.NodeService{}
	t.Cleanup(func() { svc.PruneNodeDescendants(nil) })
	on, off := true, false
	host, port := nodeOwnerStub(t, "middle", "middle-guid", model.NodeSummary{Guid: "leaf", Enabled: &on, Below: []model.ServerRef{{Guid: "deep"}}}, model.NodeSummary{Guid: "idle", Enabled: &off})
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "middle", "address": host, "port": port}); !ok {
		t.Fatalf("add: %s", msg)
	}
	svc.RefreshDescendants(t.Context(), &storedNodes(t)[0])
	for _, tc := range []struct {
		name, guid string
		below      []model.NodeSummary
		refusal    string
	}{
		{"the server its node has", "leaf", nil, "node 1 (middle) already has that server below it"},
		{"a server two levels down", "deep", nil, "node 1 (middle) already has that server below it"},
		{"a panel that has the node", "above", []model.NodeSummary{{Guid: "middle-guid", Enabled: &on}}, "that panel already has node 1 (middle) below it"},
		{"a panel that shares a server with it", "beside", []model.NodeSummary{{Guid: "deep"}}, "that panel and node 1 (middle) have a server in common"},
		{"the server its node has switched off", "idle", nil, ""},
		{"a panel with nodes of its own", "apart", []model.NodeSummary{{Guid: "other", Enabled: &on}}, ""},
	} {
		host, port := nodeOwnerStub(t, tc.name, tc.guid, tc.below...)
		ok, msg := postNode(t, engine, "/add", map[string]any{"name": tc.name, "address": host, "port": port})
		if ok != (tc.refusal == "") || !strings.Contains(msg, tc.refusal) {
			t.Errorf("%s: accepted=%t %q, want refusal %q", tc.name, ok, msg, tc.refusal)
		}
	}
}

// A panel whose list of nodes could not be read passed for one that has none, a ring included.
func TestAddNodeRefusesAPanelThatDoesNotSayWhatIsBelowIt(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	host, port := panelStub(t, "unread-1", "unread-guid", nil)
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(port))}
	proxy, answer := httputil.NewSingleHostReverseProxy(target), http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/server/descendants") && answer != http.StatusNotFound {
			w.WriteHeader(answer)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	node := map[string]any{"name": "node", "address": "127.0.0.1", "port": srv.Listener.Addr().(*net.TCPAddr).Port}
	if ok, msg := postNode(t, engine, "/add", node); ok || !strings.Contains(msg, "could not read which nodes that panel has") {
		t.Fatalf("a panel that fails to list its nodes: accepted=%t %q", ok, msg)
	}
	answer = http.StatusNotFound
	if ok, msg := postNode(t, engine, "/add", node); !ok {
		t.Fatalf("a panel too old to list them: %s", msg)
	}
	answer = http.StatusInternalServerError
	node["apiToken"] = "rotated"
	if ok, msg := postNode(t, engine, "/update/1", node); !ok {
		t.Fatalf("a new token for a node that is running: %s", msg)
	}
}

// A node can be given the server after both were saved, which no save here sees.
func TestAServerGivenToANodeLaterIsLoggedOnce(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	svc := &service.NodeService{}
	t.Cleanup(func() { svc.PruneNodeDescendants(nil) })
	below := []model.NodeSummary{{Guid: "elsewhere"}}
	host, port := nodeOwnerStub(t, "later-1", "later-middle", below...)
	leafHost, leafPort := panelStub(t, "later-2", "later-leaf", nil)
	for _, node := range []map[string]any{{"name": "later-m", "address": host, "port": port}, {"name": "later-l", "address": leafHost, "port": leafPort}} {
		if ok, msg := postNode(t, engine, "/add", node); !ok {
			t.Fatalf("add %s: %s", node["name"], msg)
		}
	}
	warnings := func() int {
		svc.RefreshDescendants(t.Context(), &storedNodes(t)[0])
		return strings.Count(strings.Join(logger.GetLogs(1000, "WARNING"), "\n"), "node 1 (later-m): that panel already has node 2 (later-l) below it")
	}
	if n := warnings(); n != 0 {
		t.Fatalf("%d warnings before the node has the server", n)
	}
	below[0].Guid = "later-leaf"
	if first, second := warnings(), warnings(); first != 1 || second != 1 {
		t.Fatalf("%d warnings after the first look and %d after the second, want one in all", first, second)
	}
}

// An entry must not take a server away from the one that is using it, whichever of them is older.
func TestAServerInUseIsNotTakenOverByAnotherEntry(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	oldHost, oldPort := panelStub(t, "take-1", "guid-a", nil)
	host, port := panelStub(t, "take-2", "guid-b", nil)
	for name, at := range map[string]map[string]any{
		"parked": {"address": host, "port": port, "enable": false},
	} {
		if ok, msg := postNode(t, engine, "/add", map[string]any{"name": name, "address": at["address"], "port": at["port"], "enable": at["enable"]}); !ok {
			t.Fatalf("add %s: %s", name, msg)
		}
	}
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "older", "address": oldHost, "port": oldPort}); !ok {
		t.Fatalf("add older: %s", msg)
	}
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "running", "address": host, "port": port}); !ok {
		t.Fatalf("add running: %s", msg)
	}
	const inUse = "already connected as node 3"
	if ok, msg := postNode(t, engine, "/setEnable/1", nil); ok || !strings.Contains(msg, inUse) {
		t.Fatalf("switching on a second entry for the server: ok=%t %q", ok, msg)
	}
	if ok, msg := postNode(t, engine, "/update/2", map[string]any{"name": "older", "address": host, "port": port, "apiToken": "its-own"}); ok || !strings.Contains(msg, inUse) {
		t.Fatalf("pointing an older entry at the server: ok=%t %q", ok, msg)
	}
	nodes := storedNodes(t)
	if nodes[0].Enable || nodes[1].Port != oldPort || nodes[2].Status != "online" {
		t.Fatalf("stored: parked enabled=%t, older on port %d, running %s", nodes[0].Enable, nodes[1].Port, nodes[2].Status)
	}
	// A server that is down can still be switched on; the heartbeat waits for it.
	if err := database.GetDB().Model(&model.Node{}).Where("id = 1").Update("port", 1).Error; err != nil {
		t.Fatal(err)
	}
	if ok, msg := postNode(t, engine, "/setEnable/1", nil); !ok || !storedNodes(t)[0].Enable {
		t.Fatalf("switching on a node that does not answer: ok=%t %q", ok, msg)
	}
}

func TestNodeSaveWithoutTheEnableField(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	host, port := panelStub(t, "enable-1", "guid-e", nil)
	if ok, msg := postNode(t, engine, "/add", map[string]any{"name": "node", "address": host, "port": port, "enable": nil}); !ok {
		t.Fatalf("add: %s", msg)
	}
	if node := storedNodes(t)[0]; !node.Enable || node.Status != "online" {
		t.Fatalf("a new node: enabled=%t %s, want it on and checked", node.Enable, node.Status)
	}
	for _, enabled := range []bool{true, false} {
		if err := database.GetDB().Model(&model.Node{}).Where("id = 1").Update("enable", enabled).Error; err != nil {
			t.Fatal(err)
		}
		if ok, msg := postNode(t, engine, "/update/1", map[string]any{"name": "renamed", "address": host, "port": port, "apiToken": "", "enable": nil}); !ok {
			t.Fatalf("update: %s", msg)
		}
		if got := storedNodes(t)[0].Enable; got != enabled {
			t.Fatalf("an update that does not mention enable turned %t into %t", enabled, got)
		}
	}
}

// The certificate is read to fill in its pin, so the form asks for it with the pin still empty.
func TestCertificateIsReadBeforeItsPinIsKnown(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)
	ok, msg := postNode(t, engine, "/certFingerprint", map[string]any{
		"name": "node", "scheme": "https", "address": "127.0.0.1", "port": addr.Port, "tlsVerifyMode": "pin", "pinnedCertSha256": "",
	})
	if !ok {
		t.Fatalf("read the certificate: %s", msg)
	}
}

// An entry that shares its server with another one keeps running, so its token and address can change too.
// Another server, or an entry that is switched off, is a new claim.
func TestARunningEntryKeepsTheServerItShares(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	process := fmt.Sprint("share ", time.Now().UnixNano())
	host, port := panelStub(t, process, "share-guid", nil)
	otherHost, otherPort := panelStub(t, process+" other", "share-other", nil)
	for _, node := range []map[string]any{{"name": "first", "address": host, "port": port}, {"name": "other", "address": otherHost, "port": otherPort}} {
		if ok, msg := postNode(t, engine, "/add", node); !ok {
			t.Fatal(msg)
		}
	}
	var second model.Node
	if err := database.GetDB().Where("name = ?", "first").Take(&second).Error; err != nil {
		t.Fatal(err)
	}
	second.Id, second.Name = 0, "second"
	if err := database.GetDB().Create(&second).Error; err != nil {
		t.Fatal(err)
	}
	path := func(verb string) string { return fmt.Sprint("/", verb, "/", second.Id) }
	at := func(host string, port int, token string) map[string]any {
		return map[string]any{"name": "second", "address": host, "port": port, "apiToken": token}
	}
	for _, step := range []struct {
		name, path string
		body       map[string]any
		ok         bool
	}{
		{"it is running", path("probe"), nil, true},
		{"a new token", path("update"), at(host, port, "rotated"), true},
		{"the server under another name", path("update"), at("localhost", port, "rotated"), true},
		{"the server of a third entry", path("update"), at(otherHost, otherPort, "rotated"), false},
		{"switched off", path("setEnable"), map[string]any{"enable": false}, true},
		{"switched on again", path("setEnable"), map[string]any{"enable": true}, false},
		{"switched on by a save", path("update"), map[string]any{"name": "second", "address": host, "port": port, "enable": true}, false},
	} {
		ok, msg := postNode(t, engine, step.path, step.body)
		if ok != step.ok || !ok && !strings.Contains(msg, "already connected as node") {
			t.Errorf("%s: accepted=%t %q, want accepted=%t", step.name, ok, msg, step.ok)
		}
	}
	var stored model.Node
	if err := database.GetDB().Take(&stored, second.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Address != "localhost" || stored.Guid != "share-guid" || stored.Enable {
		t.Fatalf("the entry is at %s, server %s, enabled=%t; want localhost, share-guid, false", stored.Address, stored.Guid, stored.Enable)
	}
}

// While the server is down nothing tells whether two entries lead to one. The one that was off has its place
// in line behind the one that is on.
func TestSwitchingOnTheOldEntryOfAServerThatIsDown(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	host, port := panelStub(t, "twin-1", "twin-guid", nil)
	otherHost, otherPort := panelStub(t, "twin-2", "twin-guid", nil)
	for _, body := range []map[string]any{{"name": "old", "address": host, "port": port}, {"name": "clone", "address": otherHost, "port": otherPort}} {
		if ok, msg := postNode(t, engine, "/add", body); !ok {
			t.Fatal(msg)
		}
	}
	switchTo := func(on bool) (bool, string) { return postNode(t, engine, "/setEnable/1", map[string]any{"enable": on}) }
	if ok, msg := switchTo(false); !ok {
		t.Fatal(msg)
	}
	if ok, msg := switchTo(true); !ok {
		t.Fatalf("a clone that answers was not switched on: %s", msg)
	}
	if ok, msg := switchTo(false); !ok {
		t.Fatal(msg)
	}
	if err := database.GetDB().Model(&model.Node{}).Where("id = 1").Update("port", 1).Error; err != nil {
		t.Fatal(err)
	}
	if ok, msg := switchTo(true); ok || !strings.Contains(msg, "node 2 (clone)") {
		t.Fatalf("switched on without an answer: ok=%t %q, want a refusal that names node 2", ok, msg)
	}
	if storedNodes(t)[0].Enable {
		t.Fatal("the refused entry is on")
	}
}
