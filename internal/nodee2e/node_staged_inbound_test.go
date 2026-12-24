package nodee2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

type stageProxyCounters struct {
	stageBegin         atomic.Int64
	stageChunk         atomic.Int64
	stageCommit        atomic.Int64
	stageAbort         atomic.Int64
	ordinaryAdd        atomic.Int64
	ordinaryUpdate     atomic.Int64
	limit413           atomic.Int64
	droppedCommitReply atomic.Int64
	stripStageCap      atomic.Bool
	dropNextCommitResp atomic.Bool
	overrideLimit      atomic.Int64
	mu                 sync.Mutex
	ordinaryUpdateByID map[int]int
}

func (c *stageProxyCounters) recordOrdinaryUpdate(path string) {
	c.ordinaryUpdate.Add(1)
	if id, err := strconv.Atoi(strings.TrimPrefix(path, "/panel/api/inbounds/update/")); err == nil && id > 0 {
		c.mu.Lock()
		if c.ordinaryUpdateByID == nil {
			c.ordinaryUpdateByID = make(map[int]int)
		}
		c.ordinaryUpdateByID[id]++
		c.mu.Unlock()
	}
}

func (c *stageProxyCounters) ordinaryUpdateCount(id int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ordinaryUpdateByID[id]
}

func startStagedProxy(t *testing.T, targetURL string, initialLimit int64) (*httptest.Server, *stageProxyCounters) {
	t.Helper()
	u, err := url.Parse(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	c := &stageProxyCounters{}
	c.overrideLimit.Store(initialLimit)
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == http.StatusRequestEntityTooLarge {
			c.limit413.Add(1)
		}
		if lim := c.overrideLimit.Load(); lim > 0 {
			resp.Header.Set(wirecodec.ConfigLimitHeader, strconv.FormatInt(lim, 10))
		}
		if c.stripStageCap.Load() {
			if rawCaps := resp.Header.Get(wirecodec.CapsHeader); rawCaps != "" {
				var kept []string
				for capToken := range strings.SplitSeq(rawCaps, ",") {
					if capToken != "" && capToken != wirecodec.CapInboundConfigStage {
						kept = append(kept, capToken)
					}
				}
				resp.Header.Set(wirecodec.CapsHeader, strings.Join(kept, ","))
			}
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/panel/api/inbounds/stage/begin":
			c.stageBegin.Add(1)
		case r.URL.Path == "/panel/api/inbounds/stage/chunk":
			c.stageChunk.Add(1)
		case r.URL.Path == "/panel/api/inbounds/stage/commit":
			c.stageCommit.Add(1)
			if c.dropNextCommitResp.CompareAndSwap(true, false) {
				// Forward commit to node so SQL commits, then drop reply before master receives it.
				rec := httptest.NewRecorder()
				proxy.ServeHTTP(rec, r)
				c.droppedCommitReply.Add(1)
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		case r.URL.Path == "/panel/api/inbounds/stage/abort":
			c.stageAbort.Add(1)
		case r.URL.Path == "/panel/api/inbounds/add":
			c.ordinaryAdd.Add(1)
		case strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/update/"):
			c.recordOrdinaryUpdate(r.URL.Path)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func buildStagedVLESSClients(count int, notePrefix string) []map[string]any {
	clients := make([]map[string]any, count)
	for i := range count {
		clients[i] = map[string]any{
			"id":         fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			"email":      fmt.Sprintf("staged-%06d@example.test", i+1),
			"enable":     i%11 != 0,
			"flow":       "xtls-rprx-vision",
			"limitIp":    (i % 5) + 1,
			"totalGB":    int64(107_374_182_400) + int64(i)*1_048_576,
			"expiryTime": int64(1_893_456_000_000) + int64(i)*1000,
			"subId":      fmt.Sprintf("sub-s-%06d", i+1),
			"tgId":       int64(9_007_199_254_000_000) + int64(i),
			"comment":    fmt.Sprintf("%s-%04d", notePrefix, i%128),
			"reset":      30,
		}
	}
	return clients
}

func buildStagedInboundPayload(remark string, port int, nodeID *int, clients []map[string]any) map[string]any {
	settings, _ := json.Marshal(map[string]any{
		"clients":             clients,
		"decryption":          "none",
		"fallbacks":           []any{},
		"customSettingsField": "preserve-opaque-7457",
	})
	body := map[string]any{
		"remark":         remark,
		"enable":         true,
		"listen":         "127.0.0.1",
		"port":           port,
		"protocol":       "vless",
		"settings":       string(settings),
		"streamSettings": `{"network":"tcp","security":"none"}`,
		"sniffing":       `{"enabled":true,"destOverride":["http","tls"]}`,
	}
	if nodeID != nil {
		body["nodeId"] = *nodeID
	}
	return body
}

var stagedClientParityFields = []string{"id", "email", "enable", "flow", "subId", "comment", "tgId", "totalGB", "expiryTime", "limitIp", "reset"}

func stagedClientValueKey(client map[string]any, field string) string {
	value, ok := client[field]
	if !ok {
		return "absent"
	}
	switch typed := value.(type) {
	case nil:
		return "null"
	case string:
		return "s:" + typed
	case bool:
		return "b:" + strconv.FormatBool(typed)
	case json.Number:
		return "n:" + typed.String()
	case int:
		return "n:" + strconv.Itoa(typed)
	case int64:
		return "n:" + strconv.FormatInt(typed, 10)
	case float64:
		return "n:" + strconv.FormatInt(int64(typed), 10)
	default:
		return fmt.Sprintf("%T:%v", typed, typed)
	}
}

func decodeStagedInboundClients(t *testing.T, label string, ib inboundView) map[string]map[string]any {
	t.Helper()
	raw := ib.Settings
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = json.RawMessage(encoded)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var settings struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := decoder.Decode(&settings); err != nil {
		t.Fatalf("%s: decode inbound settings: %v", label, err)
	}
	clients := make(map[string]map[string]any, len(settings.Clients))
	for _, client := range settings.Clients {
		email, _ := client["email"].(string)
		if email == "" {
			t.Fatalf("%s: client has no email: %v", label, client)
		}
		if _, duplicate := clients[email]; duplicate {
			t.Fatalf("%s: duplicate client email %q", label, email)
		}
		clients[email] = client
	}
	return clients
}

func assertStagedClientParity(t *testing.T, label string, nodeIb inboundView, want []map[string]any) map[string]map[string]any {
	t.Helper()
	got := decodeStagedInboundClients(t, label, nodeIb)
	wantByEmail := make(map[string]map[string]any, len(want))
	for _, expected := range want {
		email, _ := expected["email"].(string)
		if email == "" {
			t.Fatalf("%s: expected client has no email: %v", label, expected)
		}
		if _, duplicate := wantByEmail[email]; duplicate {
			t.Fatalf("%s: duplicate expected client email %q", label, email)
		}
		wantByEmail[email] = expected
		actual, ok := got[email]
		if !ok {
			t.Fatalf("%s: missing client %q on node", label, email)
		}
		for _, field := range stagedClientParityFields {
			wantKey := stagedClientValueKey(expected, field)
			gotKey := stagedClientValueKey(actual, field)
			if wantKey != gotKey {
				t.Fatalf("%s: client %q field %q = %s, want %s (got=%v want=%v)",
					label, email, field, gotKey, wantKey, actual[field], expected[field])
			}
		}
	}
	if len(got) != len(wantByEmail) {
		var extra []string
		for email := range got {
			if _, ok := wantByEmail[email]; !ok {
				extra = append(extra, email)
			}
		}
		slices.Sort(extra)
		t.Fatalf("%s: node has %d clients, want %d; extra=%v", label, len(got), len(wantByEmail), extra)
	}
	return got
}

func assertStagedEnableMix(t *testing.T, label string, clients map[string]map[string]any, wantEnabled, wantDisabled int) {
	t.Helper()
	enabled, disabled := 0, 0
	for email, client := range clients {
		enable, ok := client["enable"].(bool)
		if !ok {
			t.Fatalf("%s: client %q enable = %v", label, email, client["enable"])
		}
		if enable {
			enabled++
		} else {
			disabled++
		}
	}
	if enabled != wantEnabled || disabled != wantDisabled {
		t.Fatalf("%s: enabled=%d disabled=%d, want enabled=%d disabled=%d", label, enabled, disabled, wantEnabled, wantDisabled)
	}
}

func assertStagedOpaqueSettings(t *testing.T, label string, ib inboundView) {
	t.Helper()
	var settings map[string]any
	if err := json.Unmarshal(ib.Settings, &settings); err != nil {
		t.Fatalf("%s: decode inbound settings: %v", label, err)
	}
	if settings["customSettingsField"] != "preserve-opaque-7457" {
		t.Fatalf("%s: unknown top-level settings field = %v, want preserve-opaque-7457", label, settings["customSettingsField"])
	}
}

func assertStagedNodeTraffic(t *testing.T, node *panel, email string, wantUp, wantDown int64) {
	t.Helper()
	db, closeDB := node.openDB(true)
	defer closeDB()
	var up, down int64
	if err := db.Raw("SELECT up, down FROM client_traffics WHERE email = ?", email).Row().Scan(&up, &down); err != nil {
		t.Fatalf("read node traffic %s: %v", email, err)
	}
	if up != wantUp || down != wantDown {
		t.Fatalf("node traffic %s = up:%d down:%d, want up:%d down:%d", email, up, down, wantUp, wantDown)
	}
}

func panelLogSize(p *panel) int64 {
	info, err := os.Stat(filepath.Join(p.dir, "log", "3xui.log"))
	if err != nil {
		return 0
	}
	return info.Size()
}

func panelLogSince(t *testing.T, p *panel, offset int64) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(p.dir, "log", "3xui.log"))
	if err != nil {
		return ""
	}
	if offset < 0 || offset > int64(len(raw)) {
		return string(raw)
	}
	return string(raw[offset:])
}

func enableFixtureStagedInbound(p *panel) {
	p.t.Helper()
	db, closeDB := p.openDB(false)
	defer closeDB()
	var setting model.Setting
	if err := db.Where(model.Setting{Key: "nodeStagedInboundEnable"}).Assign(model.Setting{Value: "true"}).FirstOrCreate(&setting).Error; err != nil {
		p.t.Fatal(err)
	}
}

func TestNodeE2E_StagedInboundAddUpdateReconcileAndParity(t *testing.T) {
	bin := panelBinary(t)
	master := newPanel(t, bin, "stage-master")
	node := newPanel(t, bin, "stage-node")
	enableFixtureStagedInbound(master)
	enableFixtureStagedInbound(node)
	token := node.mintToken("stage-link", "node-sync")
	node.start()
	master.start()

	// Lower advertised envelope ceiling to 32 KiB so a representative 300-member inbound exercises real multi-chunk staging in CI.
	proxySrv, wire := startStagedProxy(t, node.url(), 32<<10)
	proxyAddr := proxySrv.Listener.Addr().(*net.TCPAddr)

	nodeAddObj := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "stage-peer", "scheme": "http", "address": "127.0.0.1", "port": proxyAddr.Port,
		"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
	})
	var createdNode struct {
		Id int `json:"id"`
	}
	if err := json.Unmarshal(nodeAddObj, &createdNode); err != nil || createdNode.Id <= 0 {
		t.Fatalf("decode added node: err=%v body=%s", err, nodeAddObj)
	}

	// Wait for initial heartbeat/catalog capability discovery before pushing.
	eventually(t, settleTimeout, "node comes online on master", func() (bool, string) {
		raw := master.call(http.MethodGet, "/panel/api/nodes/list", nil)
		return strings.Contains(string(raw), `"status":"online"`), string(raw)
	})

	// 1. Staged ADD with 300 rich memberships (disabled mix, large integers, unknown JSON field).
	port := freePort(t)
	addClients := buildStagedVLESSClients(300, "initial")
	addObj := master.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload("staged-v1", port, &createdNode.Id, addClients))
	var createdIb inboundView
	if err := json.Unmarshal(addObj, &createdIb); err != nil || createdIb.Id <= 0 {
		t.Fatalf("decode added inbound: err=%v body=%s", err, addObj)
	}

	eventually(t, settleTimeout, "node receives staged ADD with exact 300 memberships", func() (bool, string) {
		ib, ok := node.inboundOnPort(port)
		if !ok {
			return false, "inbound not yet on node"
		}
		return ib.Remark == "staged-v1" && len(ib.emails()) == 300,
			fmt.Sprintf("remark=%q emails=%d begin=%d chunk=%d commit=%d", ib.Remark, len(ib.emails()), wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load())
	})
	if wire.stageBegin.Load() == 0 || wire.stageChunk.Load() < 2 || wire.stageCommit.Load() == 0 || wire.ordinaryAdd.Load() != 0 || wire.ordinaryUpdate.Load() != 0 {
		t.Fatalf("ADD did not use multi-chunk staging: begin=%d chunk=%d commit=%d ordinaryAdd=%d ordinaryUpdate=%d",
			wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load(), wire.ordinaryAdd.Load(), wire.ordinaryUpdate.Load())
	}

	nodeIb, ok := node.inboundOnPort(port)
	if !ok {
		t.Fatal("staged inbound disappeared from node")
	}
	assertStagedOpaqueSettings(t, "staged ADD", nodeIb)
	addNodeClients := assertStagedClientParity(t, "staged ADD", nodeIb, addClients)
	assertStagedEnableMix(t, "staged ADD", addNodeClients, 272, 28)

	// 2. Seed nonzero traffic on the node, add 2 new clients via /clients/add + update remark via /inbounds/update/:id;
	// verify staged UPDATE delivers all 302 memberships and preserves existing nonzero traffic counters.
	nodeDB, closeNodeDB := node.openDB(false)
	if err := nodeDB.Exec("UPDATE client_traffics SET up = 7777, down = 8888 WHERE email = ?", "staged-000001@example.test").Error; err != nil {
		closeNodeDB()
		t.Fatal(err)
	}
	closeNodeDB()

	for i := 301; i <= 302; i++ {
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": map[string]any{
				"id":      fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
				"email":   fmt.Sprintf("staged-%06d@example.test", i),
				"enable":  true,
				"flow":    "xtls-rprx-vision",
				"comment": "added-via-api",
			},
			"inboundIds": []int{createdIb.Id},
		})
	}
	beginsBeforeUpdate := wire.stageBegin.Load()
	chunksBeforeUpdate := wire.stageChunk.Load()
	commitsBeforeUpdate := wire.stageCommit.Load()
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", createdIb.Id), buildStagedInboundPayload("staged-v2", port, &createdNode.Id, addClients))

	masterIb, ok := master.inboundOnPort(port)
	if !ok || masterIb.Remark != "staged-v2" {
		t.Fatalf("master update not stored: ok=%t remark=%q", ok, masterIb.Remark)
	}
	assertStagedOpaqueSettings(t, "master after UPDATE", masterIb)
	masterClients := decodeStagedInboundClients(t, "master after UPDATE", masterIb)
	if len(masterClients) != 302 {
		t.Fatalf("master has %d clients after UPDATE, want 302", len(masterClients))
	}
	wantUpdateClients := append([]map[string]any{}, addClients...)
	for _, suffix := range []int{301, 302} {
		email := fmt.Sprintf("staged-%06d@example.test", suffix)
		added := masterClients[email]
		if added == nil {
			t.Fatalf("master missing added client %q after UPDATE", email)
		}
		if added["id"] != fmt.Sprintf("00000000-0000-4000-8000-%012d", suffix) ||
			added["email"] != email || added["enable"] != true || added["comment"] != "added-via-api" {
			t.Fatalf("added client %q fields mismatch after UPDATE: %v", email, added)
		}
		if subID, _ := added["subId"].(string); subID == "" {
			t.Fatalf("added client %q has empty subId after UPDATE: %v", email, added)
		}
		wantUpdateClients = append(wantUpdateClients, added)
	}

	eventually(t, settleTimeout, "node receives staged UPDATE with exact 302 memberships", func() (bool, string) {
		ib, ok := node.inboundOnPort(port)
		if !ok {
			return false, "inbound missing"
		}
		return ib.Remark == "staged-v2" && len(ib.emails()) == 302 && wire.stageCommit.Load() > commitsBeforeUpdate,
			fmt.Sprintf("remark=%q emails=%d commits=%d", ib.Remark, len(ib.emails()), wire.stageCommit.Load())
	})
	if wire.ordinaryAdd.Load() != 0 || wire.ordinaryUpdate.Load() != 0 {
		t.Fatalf("staged UPDATE used ordinary endpoints: add=%d update=%d", wire.ordinaryAdd.Load(), wire.ordinaryUpdate.Load())
	}
	if wire.stageBegin.Load() <= beginsBeforeUpdate || wire.stageChunk.Load() <= chunksBeforeUpdate || wire.stageCommit.Load() <= commitsBeforeUpdate {
		t.Fatalf("staged UPDATE did not advance proxy counters: begin=%d->%d chunk=%d->%d commit=%d->%d",
			beginsBeforeUpdate, wire.stageBegin.Load(), chunksBeforeUpdate, wire.stageChunk.Load(), commitsBeforeUpdate, wire.stageCommit.Load())
	}
	nodeIbAfterUpdate, ok := node.inboundOnPort(port)
	if !ok {
		t.Fatal("staged UPDATE inbound missing from node")
	}
	assertStagedOpaqueSettings(t, "staged UPDATE", nodeIbAfterUpdate)
	updateNodeClients := assertStagedClientParity(t, "staged UPDATE", nodeIbAfterUpdate, wantUpdateClients)
	assertStagedEnableMix(t, "staged UPDATE", updateNodeClients, 274, 28)
	assertStagedNodeTraffic(t, node, "staged-000001@example.test", 7777, 8888)

	// 3. Downgrade peer (strip inbound-config-stage-v1): oversized update must be rejected cleanly with prior revision intact.
	wire.stripStageCap.Store(true)
	// Trigger a catalog/status refresh via normal small inbound so master learns the downgraded caps.
	stageBeginsBeforeSmall := wire.stageBegin.Load()
	stageCommitsBeforeSmall := wire.stageCommit.Load()
	smallPort := freePort(t)
	master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("small-normal", smallPort, &createdNode.Id, vlessClient("small@example.test")))
	eventually(t, settleTimeout, "small inbound uses ordinary push without staging", func() (bool, string) {
		ib, ok := node.inboundOnPort(smallPort)
		return ok && slices.Contains(ib.emails(), "small@example.test"), fmt.Sprintf("found=%t", ok)
	})
	if wire.ordinaryAdd.Load() == 0 {
		t.Fatal("small inbound did not use ordinary add endpoint")
	}
	if wire.stageBegin.Load() != stageBeginsBeforeSmall || wire.stageCommit.Load() != stageCommitsBeforeSmall {
		t.Fatalf("small inbound unexpectedly used staging: begin=%d->%d commit=%d->%d",
			stageBeginsBeforeSmall, wire.stageBegin.Load(), stageCommitsBeforeSmall, wire.stageCommit.Load())
	}

	beginsBeforeDowngrade := wire.stageBegin.Load()
	commitsBeforeDowngrade := wire.stageCommit.Load()
	logOffset := panelLogSize(master)
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", createdIb.Id), buildStagedInboundPayload("staged-downgraded", port, &createdNode.Id, addClients))
	rejectionInbound := fmt.Sprintf("reconcile inbound %d:", createdIb.Id)
	eventually(t, settleTimeout, "downgraded peer reconciles oversized UPDATE as CONFIG_TOO_LARGE", func() (bool, string) {
		fresh := panelLogSince(t, master, logOffset)
		if strings.Contains(fresh, rejectionInbound) && strings.Contains(fresh, "CONFIG_TOO_LARGE:") {
			return true, ""
		}
		return false, "no CONFIG_TOO_LARGE reconcile rejection logged yet"
	})
	if wire.stageBegin.Load() != beginsBeforeDowngrade || wire.stageCommit.Load() != commitsBeforeDowngrade {
		t.Fatalf("downgraded peer attempted staging: begin=%d->%d commit=%d->%d",
			beginsBeforeDowngrade, wire.stageBegin.Load(), commitsBeforeDowngrade, wire.stageCommit.Load())
	}
	if wire.ordinaryUpdate.Load() != 0 {
		t.Fatalf("downgraded oversized UPDATE reached ordinary endpoint %d times", wire.ordinaryUpdate.Load())
	}
	afterDowngrade, ok := node.inboundOnPort(port)
	if !ok {
		t.Fatal("staged inbound disappeared from node after downgraded rejection")
	}
	if afterDowngrade.Remark != "staged-v2" {
		t.Fatalf("downgraded rejection altered prior applied inbound remark: %q", afterDowngrade.Remark)
	}
	assertStagedOpaqueSettings(t, "downgraded rejection", afterDowngrade)
	assertStagedClientParity(t, "downgraded rejection", afterDowngrade, wantUpdateClients)
	assertStagedNodeTraffic(t, node, "staged-000001@example.test", 7777, 8888)

	// 4. Imported oversized VLESS (#7764) -> alias rename on node -> master restart ->
	//    oversized pending edit with lost Commit reply -> staged UPDATE original remote ID -> clean sync.
	wire.stripStageCap.Store(false)
	masterDB, closeMasterDB := master.openDB(false)
	if err := masterDB.Exec("UPDATE nodes SET inbound_sync_mode = 'all' WHERE id = ?", createdNode.Id).Error; err != nil {
		closeMasterDB()
		t.Fatal(err)
	}
	closeMasterDB()

	aliasPort := freePort(t)
	aliasClients := buildStagedVLESSClients(300, "alias-initial")
	for i, c := range aliasClients {
		c["id"] = fmt.Sprintf("00000000-0000-4000-a000-%012d", i+1)
		c["email"] = fmt.Sprintf("alias-staged-%06d@example.test", i+1)
		c["subId"] = fmt.Sprintf("sub-alias-%06d", i+1)
	}
	node.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload("alias-imported-v1", aliasPort, nil, aliasClients))
	var originalNodeAlias inboundView
	eventually(t, settleTimeout, "node created alias VLESS inbound", func() (bool, string) {
		ib, ok := node.inboundOnPort(aliasPort)
		if ok {
			originalNodeAlias = ib
		}
		return ok && len(ib.emails()) == 300, fmt.Sprintf("found=%t emails=%d", ok, len(ib.emails()))
	})

	// Seed nonzero traffic on the node and wait for master to import the inbound cleanly with a durable baseline.
	nodeDB, closeNodeDB = node.openDB(false)
	if err := nodeDB.Exec("UPDATE client_traffics SET up = 3333, down = 4444 WHERE email = ?", aliasClients[0]["email"]).Error; err != nil {
		closeNodeDB()
		t.Fatal(err)
	}
	closeNodeDB()

	// Restore stage-v2 on master so master clears configDirty from step 3 and imports the node inbound cleanly.
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", createdIb.Id), buildStagedInboundPayload("staged-v2", port, &createdNode.Id, addClients))
	var importedMasterAlias inboundView
	var initialDeliveredFP string
	eventually(t, settleTimeout, "master imports oversized node inbound with durable delivered baseline and clean dirty state", func() (bool, string) {
		ib, ok := master.inboundOnPort(aliasPort)
		if !ok || len(ib.emails()) != 300 {
			return false, fmt.Sprintf("imported=%t emails=%d", ok, len(ib.emails()))
		}
		var state struct {
			ConfigDirty bool `json:"configDirty"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/nodes/get/%d", createdNode.Id), nil), &state); err != nil {
			return false, err.Error()
		}
		db, closeDB := master.openDB(true)
		defer closeDB()
		var fp string
		_ = db.Raw("SELECT node_delivered_fp FROM inbounds WHERE id = ?", ib.Id).Row().Scan(&fp)
		if state.ConfigDirty || fp == "" {
			return false, fmt.Sprintf("dirty=%t fp=%q", state.ConfigDirty, fp)
		}
		importedMasterAlias = ib
		initialDeliveredFP = fp
		return true, ""
	})

	// Rename the inbound tag on the node directly, then restart master so all volatile alias caches are wiped.
	const nodeAliasTag = "node-side-staged-alias"
	var nodeAliasRow map[string]any
	if err := json.Unmarshal(node.call(http.MethodGet, fmt.Sprintf("/panel/api/inbounds/get/%d", originalNodeAlias.Id), nil), &nodeAliasRow); err != nil {
		t.Fatal(err)
	}
	nodeAliasRow["tag"] = nodeAliasTag
	node.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", originalNodeAlias.Id), nodeAliasRow)
	if renamed, ok := node.inboundOnPort(aliasPort); !ok || renamed.Tag != nodeAliasTag {
		t.Fatalf("node alias rename failed: ok=%t tag=%q", ok, renamed.Tag)
	}

	master.stop()
	master.start()
	eventually(t, settleTimeout, "restarted master reconnects to node", func() (bool, string) {
		raw := master.call(http.MethodGet, "/panel/api/nodes/list", nil)
		return strings.Contains(string(raw), `"status":"online"`), string(raw)
	})

	// Edit the imported oversized inbound on restarted master and drop the first staged Commit reply to prove lost-reply recovery.
	var masterAliasRow map[string]any
	if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/inbounds/get/%d", importedMasterAlias.Id), nil), &masterAliasRow); err != nil {
		t.Fatal(err)
	}
	masterAliasRow["remark"] = "alias-staged-after-restart"
	aliasCommitsBefore := wire.stageCommit.Load()
	aliasOrdUpdBefore := wire.ordinaryUpdateCount(originalNodeAlias.Id)
	wire.dropNextCommitResp.Store(true)
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", importedMasterAlias.Id), masterAliasRow)

	eventually(t, settleTimeout, "restarted master stages aliased UPDATE to original remote ID and recovers lost commit reply", func() (bool, string) {
		if wire.droppedCommitReply.Load() == 0 {
			return false, "lost commit reply not yet triggered"
		}
		ib, ok := node.inboundOnPort(aliasPort)
		if !ok || ib.Remark != "alias-staged-after-restart" || len(ib.emails()) != 300 {
			return false, fmt.Sprintf("found=%t remark=%q emails=%d commits=%d", ok, ib.Remark, len(ib.emails()), wire.stageCommit.Load())
		}
		var state struct {
			ConfigDirty bool `json:"configDirty"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/nodes/get/%d", createdNode.Id), nil), &state); err != nil {
			return false, err.Error()
		}
		return !state.ConfigDirty, fmt.Sprintf("dirty=%t", state.ConfigDirty)
	})
	if wire.stageCommit.Load() <= aliasCommitsBefore || wire.ordinaryUpdateCount(originalNodeAlias.Id) != aliasOrdUpdBefore {
		t.Fatalf("alias oversized edit did not stage cleanly: commits=%d->%d aliasOrdUpd=%d->%d",
			aliasCommitsBefore, wire.stageCommit.Load(), aliasOrdUpdBefore, wire.ordinaryUpdateCount(originalNodeAlias.Id))
	}

	// Follow up with a client addition + second staged UPDATE to prove cleared alias state converges cleanly.
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": map[string]any{
			"id":      "00000000-0000-4000-8000-000000009999",
			"email":   "alias-staged-000301@example.test",
			"enable":  true,
			"flow":    "xtls-rprx-vision",
			"comment": "alias-after-restart",
		},
		"inboundIds": []int{importedMasterAlias.Id},
	})
	if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/inbounds/get/%d", importedMasterAlias.Id), nil), &masterAliasRow); err != nil {
		t.Fatal(err)
	}
	masterAliasRow["remark"] = "alias-staged-after-restart-v2"
	commitsBeforeSecondAlias := wire.stageCommit.Load()
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", importedMasterAlias.Id), masterAliasRow)

	eventually(t, settleTimeout, "second staged UPDATE after alias convergence delivers 301 clients cleanly", func() (bool, string) {
		ib, ok := node.inboundOnPort(aliasPort)
		if !ok || ib.Remark != "alias-staged-after-restart-v2" || len(ib.emails()) != 301 || wire.stageCommit.Load() <= commitsBeforeSecondAlias {
			return false, fmt.Sprintf("found=%t remark=%q emails=%d commits=%d", ok, ib.Remark, len(ib.emails()), wire.stageCommit.Load())
		}
		var state struct {
			ConfigDirty bool `json:"configDirty"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, fmt.Sprintf("/panel/api/nodes/get/%d", createdNode.Id), nil), &state); err != nil {
			return false, err.Error()
		}
		return !state.ConfigDirty, fmt.Sprintf("dirty=%t", state.ConfigDirty)
	})
	if wire.ordinaryUpdateCount(originalNodeAlias.Id) != aliasOrdUpdBefore {
		t.Fatalf("second alias staged UPDATE hit ordinary update: %d -> %d", aliasOrdUpdBefore, wire.ordinaryUpdateCount(originalNodeAlias.Id))
	}

	// Verify original remote ID was updated in place (zero duplicate inbound), parity, traffic, and updated durable baseline.
	nodeAliasAfter, ok := node.inboundOnPort(aliasPort)
	if !ok {
		t.Fatal("aliased inbound disappeared from node after staged UPDATE")
	}
	if nodeAliasAfter.Id != originalNodeAlias.Id {
		t.Fatalf("aliased staged UPDATE replaced remote inbound ID %d with %d", originalNodeAlias.Id, nodeAliasAfter.Id)
	}
	var nodeAllInbounds []inboundView
	if err := json.Unmarshal(node.call(http.MethodGet, "/panel/api/inbounds/list", nil), &nodeAllInbounds); err != nil {
		t.Fatal(err)
	}
	aliasPortCount := 0
	for _, ib := range nodeAllInbounds {
		if ib.Port == aliasPort {
			aliasPortCount++
		}
	}
	if aliasPortCount != 1 {
		t.Fatalf("node has %d inbounds on alias port %d, want 1", aliasPortCount, aliasPort)
	}
	masterAliasAfter, ok := master.inboundOnPort(aliasPort)
	if !ok {
		t.Fatal("aliased inbound missing on master")
	}
	masterAliasClients := decodeStagedInboundClients(t, "master after alias staged UPDATE", masterAliasAfter)
	aliasAdded := masterAliasClients["alias-staged-000301@example.test"]
	if aliasAdded == nil {
		t.Fatal("master missing added 301st alias client")
	}
	aliasWantClients := append(append([]map[string]any{}, aliasClients...), aliasAdded)
	assertStagedOpaqueSettings(t, "aliased staged UPDATE", nodeAliasAfter)
	assertStagedClientParity(t, "aliased staged UPDATE", nodeAliasAfter, aliasWantClients)
	assertStagedNodeTraffic(t, node, aliasClients[0]["email"].(string), 3333, 4444)

	masterDB, closeMasterDB = master.openDB(true)
	var afterDeliveredFP string
	_ = masterDB.Raw("SELECT node_delivered_fp FROM inbounds WHERE id = ?", importedMasterAlias.Id).Row().Scan(&afterDeliveredFP)
	closeMasterDB()
	if afterDeliveredFP == "" || afterDeliveredFP == initialDeliveredFP {
		t.Fatalf("durable node_delivered_fp did not advance after aliased staged UPDATE: %q -> %q", initialDeliveredFP, afterDeliveredFP)
	}

	// Prove a subsequent clean sync imports a new node inbound without reverting the staged alias update.
	markerPort := freePort(t)
	node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("alias-sync-marker", markerPort, nil, vlessClient("marker@example.test")))
	eventually(t, settleTimeout, "clean sync imports marker after aliased staged UPDATE", func() (bool, string) {
		_, found := master.inboundOnPort(markerPort)
		return found, "marker inbound not imported"
	})
	for _, p := range []*panel{master, node} {
		ib, ok := p.inboundOnPort(aliasPort)
		if !ok || ib.Remark != "alias-staged-after-restart-v2" || len(ib.emails()) != 301 {
			t.Fatalf("subsequent clean sync altered aliased inbound on %s: ok=%t remark=%q emails=%d", p.name, ok, ib.Remark, len(ib.emails()))
		}
	}

	// Verify zero residual staged spool files on the node.
	spoolEntries, err := os.ReadDir(filepath.Join(node.dir, "db", ".x-ui-inbound-stage"))
	if err != nil {
		t.Fatalf("read node stage spool: %v", err)
	}
	for _, entry := range spoolEntries {
		if entry.Name() != ".lock" || entry.IsDir() {
			t.Fatalf("unexpected residual stage spool entry: %s", entry.Name())
		}
	}
}
