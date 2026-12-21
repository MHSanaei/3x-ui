package nodee2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

type stageProxyCounters struct {
	stageBegin     atomic.Int64
	stageChunk     atomic.Int64
	stageCommit    atomic.Int64
	stageAbort     atomic.Int64
	ordinaryAdd    atomic.Int64
	ordinaryUpdate atomic.Int64
	limit413       atomic.Int64
	stripStageCap  atomic.Bool
	overrideLimit  atomic.Int64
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
		case r.URL.Path == "/panel/api/inbounds/stage/abort":
			c.stageAbort.Add(1)
		case r.URL.Path == "/panel/api/inbounds/add":
			c.ordinaryAdd.Add(1)
		case strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/update/"):
			c.ordinaryUpdate.Add(1)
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

func TestNodeE2E_StagedInboundAddUpdateReconcileAndParity(t *testing.T) {
	bin := panelBinary(t)
	master := newPanel(t, bin, "stage-master")
	node := newPanel(t, bin, "stage-node")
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
	if wire.stageBegin.Load() == 0 || wire.stageChunk.Load() < 2 || wire.stageCommit.Load() == 0 || wire.ordinaryAdd.Load() != 0 {
		t.Fatalf("ADD did not use multi-chunk staging: begin=%d chunk=%d commit=%d ordinaryAdd=%d",
			wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load(), wire.ordinaryAdd.Load())
	}

	// Verify exact field parity on sample enabled, disabled, first, and last memberships plus unknown top-level settings field.
	nodeIb, ok := node.inboundOnPort(port)
	if !ok {
		t.Fatal("staged inbound disappeared from node")
	}
	var nodeSettings map[string]any
	if err := json.Unmarshal([]byte(nodeIb.Settings), &nodeSettings); err != nil || nodeSettings["customSettingsField"] != "preserve-opaque-7457" {
		t.Fatalf("unknown top-level settings field lost: err=%v val=%v", err, nodeSettings["customSettingsField"])
	}
	for _, idx := range []int{0, 10, 11, 299} {
		want := addClients[idx]
		got := nodeIb.client(want["email"].(string))
		if got == nil {
			t.Fatalf("missing client %s on node", want["email"])
		}
		if got["id"] != want["id"] || got["enable"] != want["enable"] || got["flow"] != want["flow"] ||
			got["subId"] != want["subId"] || got["comment"] != want["comment"] ||
			int64(got["tgId"].(float64)) != want["tgId"].(int64) ||
			int64(got["totalGB"].(float64)) != want["totalGB"].(int64) ||
			int64(got["expiryTime"].(float64)) != want["expiryTime"].(int64) {
			t.Fatalf("client %s parity mismatch: got=%v want=%v", want["email"], got, want)
		}
	}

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
	commitsBefore := wire.stageCommit.Load()
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", createdIb.Id), buildStagedInboundPayload("staged-v2", port, &createdNode.Id, addClients))

	eventually(t, settleTimeout, "node receives staged UPDATE with exact 302 memberships", func() (bool, string) {
		ib, ok := node.inboundOnPort(port)
		if !ok {
			return false, "inbound missing"
		}
		return ib.Remark == "staged-v2" && len(ib.emails()) == 302 && wire.stageCommit.Load() > commitsBefore,
			fmt.Sprintf("remark=%q emails=%d commits=%d", ib.Remark, len(ib.emails()), wire.stageCommit.Load())
	})
	if wire.ordinaryUpdate.Load() != 0 {
		t.Fatalf("oversized UPDATE unexpectedly used ordinary endpoint %d times", wire.ordinaryUpdate.Load())
	}
	// Verify nonzero traffic counters survived the staged UPDATE intact.
	nodeDBRo, closeNodeDBRo := node.openDB(true)
	var up, down int64
	if err := nodeDBRo.Raw("SELECT up, down FROM client_traffics WHERE email = ?", "staged-000001@example.test").Row().Scan(&up, &down); err != nil || up != 7777 || down != 8888 {
		closeNodeDBRo()
		t.Fatalf("traffic counters altered by staged UPDATE: up=%d down=%d err=%v", up, down, err)
	}
	closeNodeDBRo()

	// 3. Downgrade peer (strip inbound-config-stage-v1): oversized update must be rejected cleanly with prior revision intact.
	wire.stripStageCap.Store(true)
	// Trigger a catalog/status refresh via normal small inbound so master learns the downgraded caps.
	smallPort := freePort(t)
	master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("small-normal", smallPort, &createdNode.Id, vlessClient("small@example.test")))
	eventually(t, settleTimeout, "small inbound uses ordinary push without staging", func() (bool, string) {
		ib, ok := node.inboundOnPort(smallPort)
		return ok && slices.Contains(ib.emails(), "small@example.test"), fmt.Sprintf("found=%t", ok)
	})
	if wire.ordinaryAdd.Load() == 0 {
		t.Fatal("small inbound did not use ordinary add endpoint")
	}

	beginsBeforeDowngrade := wire.stageBegin.Load()
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/update/%d", createdIb.Id), buildStagedInboundPayload("staged-downgraded", port, &createdNode.Id, addClients))
	time.Sleep(2 * time.Second)
	if wire.stageBegin.Load() != beginsBeforeDowngrade {
		t.Fatalf("downgraded peer attempted staging: begin before=%d after=%d", beginsBeforeDowngrade, wire.stageBegin.Load())
	}
	afterDowngrade, ok := node.inboundOnPort(port)
	if !ok || afterDowngrade.Remark != "staged-v2" || len(afterDowngrade.emails()) != 302 {
		t.Fatalf("downgraded rejection altered prior applied inbound: ok=%t remark=%q emails=%d", ok, afterDowngrade.Remark, len(afterDowngrade.emails()))
	}
}

// readProcessPeakRSSKB returns Linux /proc/<pid>/status VmHWM in KiB when available.
func readProcessPeakRSSKB(p *panel) int64 {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", p.cmd.Process.Pid))
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if after, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			fields := strings.Fields(after)
			if len(fields) > 0 {
				v, _ := strconv.ParseInt(fields[0], 10, 64)
				return v
			}
		}
	}
	return 0
}

// TestNodeE2E_StagedInboundScaleBenchmark runs opt-in real paired scale tests (7,349 / 10k / 20k / 54k).
func TestNodeE2E_StagedInboundScaleBenchmark(t *testing.T) {
	if os.Getenv("XUI_STAGED_SCALE_BENCH") != "1" {
		t.Skip("set XUI_STAGED_SCALE_BENCH=1 to run full 7.3k/10k/20k/54k real master/node staged scale suite")
	}
	bin := panelBinary(t)
	counts := []int{7349, 10000, 20000, 54000}
	for _, n := range counts {
		t.Run(fmt.Sprintf("members=%d", n), func(t *testing.T) {
			master := newPanel(t, bin, fmt.Sprintf("scale-m-%d", n))
			node := newPanel(t, bin, fmt.Sprintf("scale-n-%d", n))
			master.requestTimeout = 120 * time.Second
			node.requestTimeout = 120 * time.Second
			token := node.mintToken("scale-link", "node-sync")
			node.start()
			master.start()

			// Default real 8 MiB ceiling: 7.3k/10k/20k protobuf fit single RPC, 54k triggers real >8 MiB staging.
			proxySrv, wire := startStagedProxy(t, node.url(), 0)
			proxyAddr := proxySrv.Listener.Addr().(*net.TCPAddr)

			nodeAddObj := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
				"name": "scale-peer", "scheme": "http", "address": "127.0.0.1", "port": proxyAddr.Port,
				"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
			})
			var createdNode struct {
				Id int `json:"id"`
			}
			if err := json.Unmarshal(nodeAddObj, &createdNode); err != nil || createdNode.Id <= 0 {
				t.Fatalf("decode added node: err=%v", err)
			}
			eventually(t, settleTimeout, "node online", func() (bool, string) {
				raw := master.call(http.MethodGet, "/panel/api/nodes/list", nil)
				return strings.Contains(string(raw), `"status":"online"`), ""
			})

			port := freePort(t)
			clients := buildStagedVLESSClients(n, "scale")
			var started time.Time
			if n <= 15000 {
				started = time.Now()
				master.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload(fmt.Sprintf("scale-%d", n), port, &createdNode.Id, clients))
			} else {
				// Seed an initial inbound via API, then store the accumulated settings on master (bypassing the 10 MiB browser form cap) and trigger scheduled reconcile.
				seedObj := master.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload(fmt.Sprintf("scale-%d", n), port, &createdNode.Id, clients[:1]))
				var seedIb inboundView
				if err := json.Unmarshal(seedObj, &seedIb); err != nil || seedIb.Id <= 0 {
					t.Fatalf("decode seed inbound: err=%v", err)
				}
				eventually(t, settleTimeout, "seed inbound reaches node", func() (bool, string) {
					_, ok := node.inboundOnPort(port)
					return ok, "seed inbound pending"
				})
				rawSettings, err := json.Marshal(map[string]any{
					"clients":             clients,
					"decryption":          "none",
					"fallbacks":           []any{},
					"customSettingsField": "preserve-opaque-7457",
				})
				if err != nil {
					t.Fatal(err)
				}
				setFixtureInboundSettings(master, seedIb.Id, string(rawSettings))
				db, closeDB := master.openDB(false)
				nowMS := time.Now().UnixMilli()
				if err := db.Exec("UPDATE nodes SET config_dirty = true, config_dirty_at = ? WHERE id = ?", nowMS, createdNode.Id).Error; err != nil {
					closeDB()
					t.Fatal(err)
				}
				closeDB()
				started = time.Now()
			}
			eventually(t, 120*time.Second, fmt.Sprintf("node converges %d memberships", n), func() (bool, string) {
				ib, ok := node.inboundOnPort(port)
				if !ok {
					return false, "inbound not yet on node"
				}
				return len(ib.emails()) == n, fmt.Sprintf("emails=%d begin=%d chunk=%d commit=%d ordAdd=%d ordUpd=%d",
					len(ib.emails()), wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load(), wire.ordinaryAdd.Load(), wire.ordinaryUpdate.Load())
			})
			elapsed := time.Since(started).Round(time.Millisecond)
			nodeIb, _ := node.inboundOnPort(port)
			var nodeSettings map[string]any
			if err := json.Unmarshal([]byte(nodeIb.Settings), &nodeSettings); err != nil || nodeSettings["customSettingsField"] != "preserve-opaque-7457" {
				t.Fatalf("scale unknown settings field lost: err=%v val=%v", err, nodeSettings["customSettingsField"])
			}
			for _, idx := range []int{0, n / 2, n - 1} {
				want := clients[idx]
				got := nodeIb.client(want["email"].(string))
				if got == nil || got["id"] != want["id"] || got["enable"] != want["enable"] ||
					got["comment"] != want["comment"] || int64(got["tgId"].(float64)) != want["tgId"].(int64) {
					t.Fatalf("scale parity mismatch at idx=%d: got=%v want=%v", idx, got, want)
				}
			}
			t.Logf("scale members=%d elapsed=%s master_peak_rss_kib=%d node_peak_rss_kib=%d ordinaryAdd=%d ordinaryUpd=%d stageBegin=%d stageChunk=%d stageCommit=%d",
				n, elapsed, readProcessPeakRSSKB(master), readProcessPeakRSSKB(node),
				wire.ordinaryAdd.Load(), wire.ordinaryUpdate.Load(),
				wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load())
			if n >= 54000 && (wire.stageBegin.Load() == 0 || wire.stageChunk.Load() < 5 || wire.stageCommit.Load() == 0) {
				t.Fatalf("54k fixture did not stage over real 8 MiB ceiling: begin=%d chunk=%d commit=%d",
					wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load())
			}
		})
	}
}
