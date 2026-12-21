//go:build node_load_bench

package nodee2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// TestPairedProductionMixedCreate runs the #7410 topology against real receivers.
func TestPairedProductionMixedCreate(t *testing.T) {
	baseline := os.Getenv("XUI_NODE_E2E_PRE_UPGRADE_BINARY")
	if baseline == "" || os.Getenv("XUI_NODE_E2E_POSTGRES_DSN") == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Fatal("set the baseline panel, disposable PostgreSQL DSN, and Xray binary")
	}
	launchers := mixedReceiverLaunchers(t)
	variants := []struct{ name, binary string }{{"main", baseline}, {"candidate", panelBinary(t)}}
	shape := []int{11, 1, 10, 1}
	for pair := range 2 {
		for offset := range variants {
			v := variants[(pair+offset)%len(variants)]
			t.Run(fmt.Sprintf("pair-%d/%s", pair+1, v.name), func(t *testing.T) {
				f := newMixedLoadFixture(t, v.binary, shape, 4612, 89_104_599, launchers)
				for _, blocked := range []bool{false, true} {
					generation := f.prepareRestart(t, blocked)
					for _, phase := range []string{"cold", "warm"} {
						started := time.Now()
						r := f.runPhase(t, fmt.Sprintf("%t-%s", blocked, phase), 4, 4, 12, 10*time.Second)
						t.Logf("blocked=%t phase=%s elapsed=%s create_ms=%s update_ms=%s delete_ms=%s",
							blocked, phase, time.Since(started).Round(time.Millisecond), loadPercentiles(r.create),
							loadPercentiles(r.update), loadPercentiles(r.delete))
					}
					if blocked {
						f.finishDelete(t, generation)
					}
				}
			})
		}
	}
}

func mixedReceiverLaunchers(t *testing.T) [][]string {
	t.Helper()
	root := os.Getenv("XUI_NODE_E2E_RECEIVER_CGROUP_ROOT")
	if root == "" {
		t.Fatal("set XUI_NODE_E2E_RECEIVER_CGROUP_ROOT to a delegated cgroup v2 directory")
	}
	wrapper := filepath.Join(t.TempDir(), "fixture-receiver")
	const script = `#!/bin/sh
set -eu
group="$1"
shift
printf '%s\n' "$$" > "$group/cgroup.procs"
exec "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	launchers := make([][]string, 0, 3)
	for i := range 3 {
		group := filepath.Join(root, fmt.Sprintf("receiver-%d", i+1))
		for _, limit := range []string{"cpu.max", "memory.max"} {
			data, err := os.ReadFile(filepath.Join(group, limit))
			fields := strings.Fields(string(data))
			if err != nil || len(fields) == 0 {
				t.Fatalf("read %s for %s: %v", limit, group, err)
			}
			value, err := strconv.ParseUint(fields[0], 10, 64)
			if err != nil || value == 0 {
				t.Fatalf("%s for %s must be constrained, got %q", limit, group, fields[0])
			}
			t.Logf("%s %s=%s", filepath.Base(group), limit, strings.TrimSpace(string(data)))
		}
		launchers = append(launchers, []string{wrapper, group})
	}
	return launchers
}

// TestPairedDisposableNodeLoad creates a fresh disposable PostgreSQL database per panel.
// Running with node_load_bench keeps the paired, minutes-long measurement separate from CI.
func TestPairedDisposableNodeLoad(t *testing.T) {
	baseline := os.Getenv("XUI_NODE_E2E_PRE_UPGRADE_BINARY")
	if baseline == "" || os.Getenv("XUI_NODE_E2E_POSTGRES_DSN") == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Fatal("set the baseline panel, disposable PostgreSQL DSN, and Xray binary")
	}
	fixturePortOffset.Store(2000)
	variants := []struct{ name, binary string }{
		{"main", baseline},
		{"candidate", panelBinary(t)},
	}
	pooled := make(map[string][]loadMeasurement)
	for pair := range 2 {
		for offset := range variants {
			kind := variants[(pair+offset)%len(variants)]
			t.Run(fmt.Sprintf("pair-%d/%s", pair+1, kind.name), func(t *testing.T) {
				pooled[kind.name] = append(pooled[kind.name], runPairedLoad(t, kind.binary)...)
			})
		}
	}
	for _, kind := range variants {
		for _, pending := range []bool{false, true} {
			for _, phase := range []string{"cold", "warm"} {
				var foreground, wait, hold, merge, turn, rpc []int
				for _, row := range pooled[kind.name] {
					if row.pending == pending && row.phase == phase {
						foreground = append(foreground, row.foreground...)
						wait = append(wait, row.wait...)
						hold = append(hold, row.hold...)
						merge = append(merge, row.merge...)
						turn = append(turn, row.turn...)
						rpc = append(rpc, row.rpc...)
					}
				}
				t.Logf("pooled=%s pending=%v phase=%s foreground_ms=%s writer_wait_ms=%s writer_hold_ms=%s merge_writer_ms=%s node_turn_ms=%s node_rpc_ms=%s",
					kind.name, pending, phase, loadPercentiles(foreground), loadPercentiles(wait), loadPercentiles(hold), loadPercentiles(merge), loadPercentiles(turn), loadPercentiles(rpc))
			}
		}
	}
}

type (
	loadSample      struct{ node, ms, size int }
	loadMeasurement struct {
		pending                                  bool
		phase                                    string
		foreground, wait, hold, merge, turn, rpc []int
	}
)

func runPairedLoad(t *testing.T, binary string) []loadMeasurement {
	m := newPanel(t, binary, "load-master")
	var mu sync.Mutex
	var samples []loadSample
	var pending atomic.Bool
	var refused atomic.Int32
	var measurements []loadMeasurement
	var peers [4]*panel
	m.start()
	for i, count := range []int{10_902, 500, 500, 507} {
		p := newPanel(t, binary, fmt.Sprintf("load-%d", i))
		peers[i] = p
		tags := seedLoadPanel(p, i, count)
		token := p.mintToken("load-peer", "node-sync")
		p.start()
		target, _ := url.Parse(p.url())
		proxy := httputil.NewSingleHostReverseProxy(target)
		proxy.ModifyResponse = func(res *http.Response) error {
			path := res.Request.URL.Path
			if path != "/panel/api/inbounds/list" && path != "/panel/api/inbounds/trafficSnapshot" {
				return nil
			}
			body, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil {
				return err
			}
			res.Body = io.NopCloser(bytes.NewReader(body))
			if res.StatusCode == http.StatusOK {
				start, _ := strconv.ParseInt(res.Request.Header.Get("X-Fixture-Start"), 10, 64)
				mu.Lock()
				samples = append(samples, loadSample{i, int(time.Since(time.Unix(0, start)).Milliseconds()), len(body)})
				mu.Unlock()
			}
			return nil
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if i == 0 && pending.Load() && (strings.HasSuffix(r.URL.Path, "/clients/del/load-deleted") || (r.Method == http.MethodDelete && r.URL.Query().Get("email") == "load-deleted")) {
				refused.Add(1)
				http.Error(w, "fixture: pending delete unavailable", http.StatusServiceUnavailable)
				return
			}
			r.Header.Set("X-Fixture-Start", strconv.FormatInt(time.Now().UnixNano(), 10))
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		addr, _ := url.Parse(server.URL)
		port, _ := strconv.Atoi(addr.Port())
		m.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
			"name": fmt.Sprintf("load-%d", i), "scheme": "http", "address": "127.0.0.1", "port": port,
			"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
			"inboundSyncMode": "selected", "inboundTags": tags,
		})
	}
	var count int64
	eventually(t, 2*settleTimeout, "production-shaped scope is adopted", func() (bool, string) {
		db, closeDB := m.openDB(true)
		defer closeDB()
		err := db.Model(&model.ClientRecord{}).Count(&count).Error
		return err == nil && count == 7000, fmt.Sprintf("clients=%d err=%v", count, err)
	})
	t.Logf("shape: master=%d nodes=4 affected=17/10902/53498", count)
	for _, blocked := range []bool{false, true} {
		pending.Store(blocked)
		m.stop()
		if blocked {
			db, closeDB := m.openDB(false)
			if err := db.Exec(`INSERT INTO node_pending_client_deletes (node_id,email,client_id,generation,last_attempt_at)
				SELECT id,'load-deleted',0,'benchmark',0 FROM nodes WHERE name='load-0'`).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("UPDATE nodes SET config_dirty=true WHERE name='load-0'").Error; err != nil {
				t.Fatal(err)
			}
			closeDB()
		}
		mu.Lock()
		samples = nil
		mu.Unlock()
		coldStarted := time.Now()
		coldTargets := addFixtureCounterDeltas(t, peers[:2])
		m.start()
		for _, stage := range []string{"cold", "warm"} {
			start, want := coldStarted, coldTargets
			if stage == "warm" {
				start, want = time.Now(), addFixtureCounterDeltas(t, peers[:2])
			}
			recoveryDB, closeRecovery := m.openDB(true)
			t.Cleanup(closeRecovery)
			var recovered [2]int
			checkAccounting := func() {
				for i, target := range want {
					if recovered[i] != 0 {
						continue
					}
					var up int64
					if err := recoveryDB.Raw(`SELECT COALESCE((SELECT up FROM node_client_traffics
						WHERE node_id = (SELECT id FROM nodes WHERE name = ?) AND email = ?), 0)`,
						fmt.Sprintf("load-%d", i), fmt.Sprintf("load-%d-00001", i)).Row().Scan(&up); err != nil {
						t.Fatal(err)
					}
					if up == target {
						recovered[i] = max(1, int(time.Since(start).Milliseconds()))
					}
				}
			}
			mu.Lock()
			before := len(samples)
			mu.Unlock()
			logPath := filepath.Join(m.dir, "log", "3xui.log")
			logsBefore, _ := os.ReadFile(logPath)
			var foreground []int
			for j := range 64 {
				startRequest := time.Now()
				env, err := m.try(http.MethodPost, "/panel/api/clients/update/load-0-00001", map[string]string{"comment": fmt.Sprintf("load-%t-%s-%d", blocked, stage, j)})
				if err != nil {
					t.Fatalf("foreground write: %v", err)
				}
				if !env.Success {
					t.Fatalf("foreground write rejected: %s", env.Msg)
				}
				foreground = append(foreground, int(time.Since(startRequest).Milliseconds()))
				checkAccounting()
				time.Sleep(80 * time.Millisecond)
			}
			eventually(t, 2*settleTimeout, "all real peers progress and both observed counters merge", func() (bool, string) {
				checkAccounting()
				mu.Lock()
				defer mu.Unlock()
				var all [4]bool
				for _, s := range samples[before:] {
					all[s.node] = true
				}
				return all == [4]bool{true, true, true, true} && recovered[0] > 0 && recovered[1] > 0 && (!blocked || refused.Load() > 0),
					fmt.Sprintf("peers=%v accounted_ms=%v refused=%d", all, recovered, refused.Load())
			})
			if blocked {
				var dirty bool
				var generation string
				err := recoveryDB.Raw(`SELECT config_dirty, COALESCE((SELECT generation FROM node_pending_client_deletes
					WHERE node_id = nodes.id AND email = 'load-deleted'), '') FROM nodes WHERE name = 'load-0'`).Row().Scan(&dirty, &generation)
				if err != nil || !dirty || generation != "benchmark" {
					t.Fatalf("benchmark delete is no longer pending: dirty=%v generation=%q err=%v", dirty, generation, err)
				}
			}
			closeRecovery()
			mu.Lock()
			observed := slices.Clone(samples[before:])
			mu.Unlock()
			var durations []int
			var byNode [4]int
			bytesSeen := 0
			for _, s := range observed {
				byNode[s.node]++
				bytesSeen += s.size
				if s.node == 0 {
					durations = append(durations, s.ms)
				}
			}
			logs, _ := os.ReadFile(logPath)
			var wait, hold, merge, turn, rpc []int
			logs = bytes.TrimPrefix(logs, logsBefore)
			writes := regexp.MustCompile(`client node save: node_id=\d+ writer_wait_ms=(\d+) tx_ms=(\d+) success=true`)
			for _, match := range writes.FindAllSubmatch(logs, -1) {
				a, _ := strconv.Atoi(string(match[1]))
				b, _ := strconv.Atoi(string(match[2]))
				wait, hold = append(wait, a), append(hold, b)
			}
			for _, match := range regexp.MustCompile(`node traffic writer: node_id=\d+ queue_wait_ms=\d+ writer_ms=(\d+) success=true`).FindAllSubmatch(logs, -1) {
				ms, _ := strconv.Atoi(string(match[1]))
				merge = append(merge, ms)
			}
			for _, match := range regexp.MustCompile(`client node apply: node_id=\d+ queue_wait_ms=(\d+) rpc_ms=(\d+) complete=true downstream_pending=false`).FindAllSubmatch(logs, -1) {
				a, _ := strconv.Atoi(string(match[1]))
				b, _ := strconv.Atoi(string(match[2]))
				turn, rpc = append(turn, a), append(rpc, b)
			}
			t.Logf("pending=%v phase=%s refused=%d accounted_ms=%v snapshot_bytes=%d snapshots=%v affected_ms=%s foreground_ms=%s writer_wait_ms=%s writer_hold_ms=%s merge_writer_ms=%s node_turn_ms=%s node_rpc_ms=%s",
				blocked, stage, refused.Load(), recovered, bytesSeen, byNode, loadPercentiles(durations), loadPercentiles(foreground), loadPercentiles(wait), loadPercentiles(hold), loadPercentiles(merge), loadPercentiles(turn), loadPercentiles(rpc))
			measurements = append(measurements, loadMeasurement{blocked, stage, foreground, wait, hold, merge, turn, rpc})
		}
	}
	return measurements
}

func addFixtureCounterDeltas(t *testing.T, peers []*panel) [2]int64 {
	t.Helper()
	var targets [2]int64
	for i, p := range peers {
		db, closeDB := p.openDB(false)
		err := db.Raw("UPDATE client_traffics SET up = up + 16 WHERE email = ? RETURNING up", fmt.Sprintf("load-%d-00001", i)).Row().Scan(&targets[i])
		closeDB()
		if err != nil {
			t.Fatal(err)
		}
	}
	return targets
}

func seedLoadPanel(p *panel, node, count int) []string {
	p.t.Helper()
	db, closeDB := p.openDB(false)
	defer closeDB()
	var userID int
	if err := db.Table("users").Where("username = ?", "e2e").Pluck("id", &userID).Error; err != nil || userID <= 0 {
		p.t.Fatalf("fixture user: id=%d err=%v", userID, err)
	}
	clients := make([]model.Client, count)
	records := make([]*model.ClientRecord, count)
	for i := range clients {
		email := fmt.Sprintf("load-%d-%05d", node, i)
		clients[i] = model.Client{Email: email, ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(email)).String(), SubID: email, Enable: true, CreatedAt: 1700000000000}
		records[i] = clients[i].ToRecord()
	}
	if err := db.CreateInBatches(records, 100).Error; err != nil {
		p.t.Fatal(err)
	}
	var tags []string
	home := make([]int, count)
	inbounds := 1
	if node == 0 {
		inbounds = 17
	}
	for i := range inbounds {
		countHere, offset := count, 0
		if node == 0 {
			countHere, offset = 3147, i*2346
			if i == 16 {
				countHere--
			}
		}
		members := make([]model.Client, countHere)
		for j := range members {
			members[j] = clients[(offset+j)%count]
		}
		settings, err := json.Marshal(map[string]any{"clients": members, "decryption": "none"})
		if err != nil {
			p.t.Fatal(err)
		}
		ib := model.Inbound{
			UserId: userID, Protocol: model.VLESS, Tag: fmt.Sprintf("load-%d-in-%d", node, i), Port: freePort(p.t), Enable: true,
			Settings: string(settings), StreamSettings: tcpStream, Sniffing: "{}", Remark: "load",
		}
		if err := db.Create(&ib).Error; err != nil {
			p.t.Fatal(err)
		}
		links := make([]model.ClientInbound, countHere)
		for j := range links {
			index := (offset + j) % count
			links[j] = model.ClientInbound{ClientId: records[index].Id, InboundId: ib.Id}
			if home[index] == 0 {
				home[index] = ib.Id
			}
		}
		if err := db.CreateInBatches(links, 350).Error; err != nil {
			p.t.Fatal(err)
		}
		if i < 2 {
			tags = append(tags, ib.Tag)
		}
	}
	traffic := make([]xray.ClientTraffic, count)
	for i := range traffic {
		traffic[i] = xray.ClientTraffic{InboundId: home[i], Email: clients[i].Email, Enable: true, Up: int64(100 + i), Down: int64(1000 + i)}
	}
	if err := db.CreateInBatches(traffic, 250).Error; err != nil {
		p.t.Fatal(err)
	}
	return tags
}

func loadPercentiles(values []int) string {
	if len(values) == 0 {
		return "unavailable"
	}
	slices.Sort(values)
	return fmt.Sprintf("n%d/%d/%d/%d", len(values), values[(50*len(values)+99)/100-1], values[(95*len(values)+99)/100-1], values[(99*len(values)+99)/100-1])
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
