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
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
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

// readPIDPeakRSSKB returns Linux /proc/<pid>/status VmHWM in KiB when available.
func readPIDPeakRSSKB(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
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

// readProcessPeakRSSKB returns Linux /proc/<pid>/status VmHWM in KiB when available.
func readProcessPeakRSSKB(p *panel) int64 {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return readPIDPeakRSSKB(p.cmd.Process.Pid)
}

// readPIDCPUTimeSec returns Linux /proc/<pid>/stat utime+stime in seconds (100 Hz ticks).
func readPIDCPUTimeSec(pid int) float64 {
	if pid <= 0 {
		return 0
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	idx := strings.LastIndexByte(string(raw), ')')
	if idx < 0 || idx+2 >= len(raw) {
		return 0
	}
	fields := strings.Fields(string(raw[idx+2:]))
	if len(fields) < 13 {
		return 0
	}
	utime, _ := strconv.ParseFloat(fields[11], 64)
	stime, _ := strconv.ParseFloat(fields[12], 64)
	return (utime + stime) / 100.0
}

// findChildXrayPID locates the direct child xray process spawned by a panel on Linux.
func findChildXrayPID(p *panel) int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	parentStr := strconv.Itoa(p.cmd.Process.Pid)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			continue
		}
		var name, ppid string
		for line := range strings.SplitSeq(string(status), "\n") {
			if after, ok := strings.CutPrefix(line, "Name:"); ok {
				name = strings.TrimSpace(after)
			} else if after, ok := strings.CutPrefix(line, "PPid:"); ok {
				ppid = strings.TrimSpace(after)
			}
		}
		if ppid == parentStr && strings.Contains(strings.ToLower(name), "xray") {
			return pid
		}
	}
	return 0
}

func fileSizeBytes(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func markMasterNodeDirty(t *testing.T, master *panel, nodeID int) {
	t.Helper()
	db, closeDB := master.openDB(false)
	defer closeDB()
	if err := db.Exec("UPDATE nodes SET config_dirty = true, config_dirty_at = ? WHERE id = ?", time.Now().UnixMilli(), nodeID).Error; err != nil {
		t.Fatal(err)
	}
}

func marshalScaleSettings(t *testing.T, clients []map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"clients":             clients,
		"decryption":          "none",
		"fallbacks":           []any{},
		"customSettingsField": "preserve-opaque-7457",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func isMasterNodeDirty(master *panel, nodeID int) bool {
	db, closeDB := master.openDB(true)
	defer closeDB()
	var dirty bool
	_ = db.Raw("SELECT config_dirty FROM nodes WHERE id = ?", nodeID).Row().Scan(&dirty)
	return dirty
}

func assertVLESSRejected(t *testing.T, label string, port int, credential string, target *httptest.Server) {
	t.Helper()
	if _, err := measureVLESSPayload(port, credential, target); err == nil {
		t.Fatalf("%s: unauthorized VLESS client %s unexpectedly succeeded", label, credential)
	}
}

// TestNodeE2E_StagedInboundScaleBenchmark runs opt-in real paired scale tests (7,349 / 10k / 20k / 54k).
func seedScaleInboundSettings(p *panel, id int, settings string) {
	p.t.Helper()
	db, closeDB := p.openDB(false)
	defer closeDB()
	err := db.Session(&gorm.Session{Logger: logger.Discard}).Connection(func(conn *gorm.DB) error {
		// Match the panel's SQLite lock wait for direct fixture writes of multi-MiB settings.
		if conn.Dialector.Name() == "sqlite" {
			if err := conn.Exec("PRAGMA busy_timeout=10000").Error; err != nil {
				return err
			}
		}
		return conn.Exec("UPDATE inbounds SET settings = ? WHERE id = ?", settings, id).Error
	})
	if err != nil {
		p.t.Fatalf("seed scale inbound settings: %v", err)
	}
}

func readCgroupMemoryStats(pid int) string {
	if pid <= 0 {
		return "none"
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "n/a"
	}
	cg := ""
	for line := range strings.SplitSeq(string(raw), "\n") {
		if parts := strings.SplitN(strings.TrimSpace(line), ":", 3); len(parts) == 3 && parts[2] != "" {
			cg = parts[2]
			break
		}
	}
	if cg == "" {
		return "n/a"
	}
	dir := filepath.Join("/sys/fs/cgroup", cg)
	readVal := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "n/a"
		}
		return strings.TrimSpace(string(b))
	}
	oom := "0"
	oomKill := "0"
	for line := range strings.SplitSeq(readVal("memory.events"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			switch fields[0] {
			case "oom":
				oom = fields[1]
			case "oom_kill":
				oomKill = fields[1]
			}
		}
	}
	return fmt.Sprintf("max=%s peak=%s swap_max=%s cpu_max=%q oom=%s oom_kill=%s",
		readVal("memory.max"), readVal("memory.peak"), readVal("memory.swap.max"), readVal("cpu.max"), oom, oomKill)
}

func parseScaleCountsEnv(t *testing.T) []int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("XUI_STAGED_SCALE_COUNTS"))
	if raw == "" {
		return []int{7349, 10000, 20000, 54000}
	}
	var counts []int
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil || v <= 0 {
			t.Fatalf("invalid XUI_STAGED_SCALE_COUNTS entry %q", part)
		}
		counts = append(counts, v)
	}
	if len(counts) == 0 {
		t.Fatal("XUI_STAGED_SCALE_COUNTS produced no counts")
	}
	return counts
}

func TestNodeE2E_StagedInboundScaleBenchmark(t *testing.T) {
	if os.Getenv("XUI_STAGED_SCALE_BENCH") != "1" {
		t.Skip("set XUI_STAGED_SCALE_BENCH=1 to run full 7.3k/10k/20k/54k real master/node staged scale suite")
	}
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Fatal("XUI_NODE_E2E_XRAY_BINARY must be set so real Xray authentication and PID stability are enforced")
	}
	bin := panelBinary(t)
	counts := parseScaleCountsEnv(t)
	nodePrefix := strings.Fields(os.Getenv("XUI_STAGED_NODE_RUN_PREFIX"))
	masterPrefix := strings.Fields(os.Getenv("XUI_STAGED_MASTER_RUN_PREFIX"))
	for _, n := range counts {
		t.Run(fmt.Sprintf("members=%d", n), func(t *testing.T) {
			master := newPanel(t, bin, fmt.Sprintf("scale-m-%d", n))
			node := newPanel(t, bin, fmt.Sprintf("scale-n-%d", n))
			master.runPrefix = masterPrefix
			node.runPrefix = nodePrefix
			enableFixtureStagedInbound(master)
			enableFixtureStagedInbound(node)
			master.requestTimeout = 120 * time.Second
			node.requestTimeout = 120 * time.Second
			target := newPayloadTarget(t)
			node.allowFixturePayload(target.Listener.Addr().(*net.TCPAddr).Port)
			token := node.mintToken("scale-link", "node-sync")
			node.start()
			master.start()

			// Default real 8 MiB ceiling: 7.3k/10k/20k protobuf fit single RPC, 54k triggers real >8 MiB staging.
			proxySrv, wire := startStagedProxy(t, node.url(), 0)
			proxyAddr := proxySrv.Listener.Addr().(*net.TCPAddr)

			// For >15k (above the 10 MiB HTTP form cap), create the node disabled first so we can
			// seed the full 54k inbound on master DB and exercise a real staged ADD when enabled.
			initialEnable := n <= 15000
			nodeAddObj := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
				"name": "scale-peer", "scheme": "http", "address": "127.0.0.1", "port": proxyAddr.Port,
				"basePath": "/", "apiToken": token, "enable": initialEnable, "allowPrivateAddress": true,
			})
			var createdNode struct {
				Id int `json:"id"`
			}
			if err := json.Unmarshal(nodeAddObj, &createdNode); err != nil || createdNode.Id <= 0 {
				t.Fatalf("decode added node: err=%v", err)
			}
			if initialEnable {
				eventually(t, settleTimeout, "node online", func() (bool, string) {
					raw := master.call(http.MethodGet, "/panel/api/nodes/list", nil)
					return strings.Contains(string(raw), `"status":"online"`), ""
				})
			}

			port := freePort(t)
			clients := buildStagedVLESSClients(n, "scale-add")
			rawAddSettings := marshalScaleSettings(t, clients)
			rawProtoBytes := proto.Size(panelruntime.InboundConfigPushToProto(&model.Inbound{
				Tag: fmt.Sprintf("inbound-127.0.0.1:%d", port), Remark: fmt.Sprintf("scale-%d", n),
				Enable: true, Listen: "127.0.0.1", Port: port, Protocol: model.VLESS,
				Settings: rawAddSettings, StreamSettings: `{"network":"tcp","security":"none"}`,
				Sniffing: `{"enabled":true,"destOverride":["http","tls"]}`,
			}, 0))
			var addStarted time.Time
			var masterIbID int
			if n <= 15000 {
				addStarted = time.Now()
				addObj := master.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload(fmt.Sprintf("scale-%d", n), port, &createdNode.Id, clients))
				var created inboundView
				if err := json.Unmarshal(addObj, &created); err != nil || created.Id <= 0 {
					t.Fatalf("decode created inbound: err=%v", err)
				}
				masterIbID = created.Id
			} else {
				seedObj := master.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload(fmt.Sprintf("scale-%d", n), port, &createdNode.Id, clients[:1]))
				var seedIb inboundView
				if err := json.Unmarshal(seedObj, &seedIb); err != nil || seedIb.Id <= 0 {
					t.Fatalf("decode seed inbound: err=%v", err)
				}
				masterIbID = seedIb.Id
				seedScaleInboundSettings(master, seedIb.Id, rawAddSettings)
				// Enable the node now so master reconciles the 54k inbound via real staged ADD.
				db, closeDB := master.openDB(false)
				if err := db.Exec("UPDATE nodes SET enable = true, config_dirty = true, config_dirty_at = ? WHERE id = ?", time.Now().UnixMilli(), createdNode.Id).Error; err != nil {
					closeDB()
					t.Fatal(err)
				}
				closeDB()
				addStarted = time.Now()
			}
			// Wait for actual confirmed convergence (config_dirty cleared on master) before timing or PID checks.
			eventually(t, 120*time.Second, fmt.Sprintf("node converges ADD %d memberships and clears dirty", n), func() (bool, string) {
				if isMasterNodeDirty(master, createdNode.Id) {
					return false, fmt.Sprintf("dirty=true begin=%d chunk=%d commit=%d", wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load())
				}
				ib, ok := node.inboundOnPort(port)
				if !ok {
					return false, fmt.Sprintf("inbound absent begin=%d chunk=%d commit=%d", wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load())
				}
				return len(ib.emails()) == n, fmt.Sprintf("emails=%d begin=%d chunk=%d commit=%d ordAdd=%d ordUpd=%d",
					len(ib.emails()), wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load(), wire.ordinaryAdd.Load(), wire.ordinaryUpdate.Load())
			})
			addElapsed := time.Since(addStarted).Round(time.Millisecond)
			nodeIb, _ := node.inboundOnPort(port)
			assertStagedOpaqueSettings(t, fmt.Sprintf("scale ADD %d", n), nodeIb)
			assertStagedClientParity(t, fmt.Sprintf("scale ADD %d", n), nodeIb, clients)
			// Verify real VLESS auth (index 1 enabled, index 0 disabled) and capture live Xray PID.
			eventually(t, 30*time.Second, fmt.Sprintf("real VLESS client authenticates after ADD %d", n), func() (bool, string) {
				if _, err := measureVLESSPayload(port, clients[1]["id"].(string), target); err != nil {
					return false, err.Error()
				}
				return true, ""
			})
			assertVLESSRejected(t, fmt.Sprintf("scale ADD %d disabled client", n), port, clients[0]["id"].(string), target)
			xrayPIDAfterAdd := findChildXrayPID(node)
			if xrayPIDAfterAdd <= 0 {
				t.Fatal("node xray child PID not found after ADD")
			}
			if n >= 54000 && (wire.stageBegin.Load() == 0 || wire.stageChunk.Load() < 5 || wire.stageCommit.Load() == 0 || wire.ordinaryAdd.Load() != 0) {
				t.Fatalf("54k ADD did not stage over real 8 MiB ceiling: begin=%d chunk=%d commit=%d ordAdd=%d",
					wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load(), wire.ordinaryAdd.Load())
			}

			// Seed nonzero traffic on the node, then exercise a real membership-only delta UPDATE and verify full parity + traffic preservation.
			nodeDB, closeNodeDB := node.openDB(false)
			if err := nodeDB.Exec("UPDATE client_traffics SET up = 7777, down = 8888 WHERE email = ?", clients[0]["email"]).Error; err != nil {
				closeNodeDB()
				t.Fatal(err)
			}
			if err := nodeDB.Exec("UPDATE client_traffics SET up = 9999, down = 11111 WHERE email = ?", clients[n-1]["email"]).Error; err != nil {
				closeNodeDB()
				t.Fatal(err)
			}
			closeNodeDB()

			// Build delta: drop 100 middle clients (500..599, including enabled index 501), modify 50 comments, append 200 new clients.
			updatedClients := make([]map[string]any, 0, n+100)
			for i, c := range clients {
				if i >= 500 && i < 600 {
					continue
				}
				clone := make(map[string]any, len(c))
				for k, v := range c {
					clone[k] = v
				}
				if i >= 100 && i < 150 {
					clone["comment"] = fmt.Sprintf("delta-mod-%04d", i)
				}
				updatedClients = append(updatedClients, clone)
			}
			for j := range 200 {
				idx := n + j + 1
				updatedClients = append(updatedClients, map[string]any{
					"id":         fmt.Sprintf("00000000-0000-4000-9000-%012d", idx),
					"email":      fmt.Sprintf("staged-%06d@example.test", idx),
					"enable":     true,
					"flow":       "xtls-rprx-vision",
					"limitIp":    2,
					"totalGB":    int64(107_374_182_400),
					"expiryTime": int64(1_893_456_000_000),
					"subId":      fmt.Sprintf("sub-s-%06d", idx),
					"tgId":       int64(9_007_199_254_000_000) + int64(idx),
					"comment":    fmt.Sprintf("delta-add-%04d", j),
					"reset":      30,
				})
			}
			commitsBeforeUpdate := wire.stageCommit.Load()
			ordUpdBeforeUpdate := wire.ordinaryUpdate.Load()
			seedScaleInboundSettings(master, masterIbID, marshalScaleSettings(t, updatedClients))
			markMasterNodeDirty(t, master, createdNode.Id)
			updStarted := time.Now()
			eventually(t, 120*time.Second, fmt.Sprintf("node converges UPDATE %d memberships and clears dirty", len(updatedClients)), func() (bool, string) {
				if isMasterNodeDirty(master, createdNode.Id) {
					return false, fmt.Sprintf("dirty=true commits=%d ordUpd=%d", wire.stageCommit.Load(), wire.ordinaryUpdate.Load())
				}
				ib, ok := node.inboundOnPort(port)
				if !ok {
					return false, "inbound missing"
				}
				return len(ib.emails()) == len(updatedClients), fmt.Sprintf("emails=%d want=%d commits=%d ordUpd=%d",
					len(ib.emails()), len(updatedClients), wire.stageCommit.Load(), wire.ordinaryUpdate.Load())
			})
			updElapsed := time.Since(updStarted).Round(time.Millisecond)
			nodeIbUpd, _ := node.inboundOnPort(port)
			assertStagedOpaqueSettings(t, fmt.Sprintf("scale UPDATE %d", n), nodeIbUpd)
			assertStagedClientParity(t, fmt.Sprintf("scale UPDATE %d", n), nodeIbUpd, updatedClients)
			assertStagedNodeTraffic(t, node, clients[0]["email"].(string), 7777, 8888)
			assertStagedNodeTraffic(t, node, clients[n-1]["email"].(string), 9999, 11111)
			// Enforce nonzero stable Xray PID and verify retained/added/removed/disabled auth.
			xrayPIDAfterUpdate := findChildXrayPID(node)
			if xrayPIDAfterUpdate != xrayPIDAfterAdd {
				t.Fatalf("membership-only UPDATE restarted xray: pid %d -> %d", xrayPIDAfterAdd, xrayPIDAfterUpdate)
			}
			probeVLESSPayload(t, port, clients[1]["id"].(string), target)
			probeVLESSPayload(t, port, updatedClients[len(updatedClients)-1]["id"].(string), target)
			assertVLESSRejected(t, fmt.Sprintf("scale UPDATE %d removed client", n), port, clients[501]["id"].(string), target)
			assertVLESSRejected(t, fmt.Sprintf("scale UPDATE %d disabled client", n), port, clients[0]["id"].(string), target)
			if n >= 54000 && (wire.stageCommit.Load() <= commitsBeforeUpdate || wire.ordinaryUpdate.Load() != ordUpdBeforeUpdate) {
				t.Fatalf("54k UPDATE did not stage: commits=%d->%d ordUpd=%d->%d",
					commitsBeforeUpdate, wire.stageCommit.Load(), ordUpdBeforeUpdate, wire.ordinaryUpdate.Load())
			}

			var recoveryElapsed time.Duration
			if n >= 54000 {
				// Inject one lost /stage/commit reply after node commits; verify recovery + full parity + auth + unchanged PID.
				const recUUID = "00000000-0000-4000-9999-000000000001"
				recoveredClients := append(updatedClients, map[string]any{
					"id":         recUUID,
					"email":      "staged-recovery-final@example.test",
					"enable":     true,
					"flow":       "xtls-rprx-vision",
					"limitIp":    1,
					"totalGB":    int64(107_374_182_400),
					"expiryTime": int64(1_893_456_000_000),
					"subId":      "sub-s-recovery",
					"tgId":       int64(9_007_199_254_700_000),
					"comment":    "lost-reply-recovery",
					"reset":      30,
				})
				wire.dropNextCommitResp.Store(true)
				seedScaleInboundSettings(master, masterIbID, marshalScaleSettings(t, recoveredClients))
				markMasterNodeDirty(t, master, createdNode.Id)
				recStarted := time.Now()
				eventually(t, 120*time.Second, "lost-reply staged commit recovers and converges", func() (bool, string) {
					if wire.droppedCommitReply.Load() == 0 {
						return false, fmt.Sprintf("dropped=%d", wire.droppedCommitReply.Load())
					}
					if isMasterNodeDirty(master, createdNode.Id) {
						return false, fmt.Sprintf("dirty=true begin=%d chunk=%d commit=%d", wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load())
					}
					ib, ok := node.inboundOnPort(port)
					if !ok {
						return false, "inbound missing"
					}
					if len(ib.emails()) != len(recoveredClients) {
						return false, fmt.Sprintf("emails=%d want=%d", len(ib.emails()), len(recoveredClients))
					}
					return true, ""
				})
				recoveryElapsed = time.Since(recStarted).Round(time.Millisecond)
				nodeIbRec, _ := node.inboundOnPort(port)
				assertStagedClientParity(t, "scale 54k lost-reply recovery", nodeIbRec, recoveredClients)
				assertStagedNodeTraffic(t, node, clients[0]["email"].(string), 7777, 8888)
				if xrayPIDAfterRec := findChildXrayPID(node); xrayPIDAfterRec != xrayPIDAfterAdd {
					t.Fatalf("lost-reply recovery restarted xray: pid %d -> %d", xrayPIDAfterAdd, xrayPIDAfterRec)
				}
				probeVLESSPayload(t, port, recUUID, target)

				// Unchanged dirty trigger must not re-upload staged chunks or restart xray.
				chunksBeforeNoop := wire.stageChunk.Load()
				markMasterNodeDirty(t, master, createdNode.Id)
				eventually(t, 30*time.Second, "unchanged reconcile clears dirty without re-uploading", func() (bool, string) {
					dirty := isMasterNodeDirty(master, createdNode.Id)
					return !dirty, fmt.Sprintf("dirty=%t", dirty)
				})
				if wire.stageChunk.Load() != chunksBeforeNoop {
					t.Fatalf("unchanged reconcile re-uploaded chunks: %d -> %d", chunksBeforeNoop, wire.stageChunk.Load())
				}
				if xrayPIDAfterNoop := findChildXrayPID(node); xrayPIDAfterNoop != xrayPIDAfterAdd {
					t.Fatalf("unchanged reconcile restarted xray: pid %d -> %d", xrayPIDAfterAdd, xrayPIDAfterNoop)
				}
			}

			spool := filepath.Join(node.dir, "db", ".x-ui-inbound-stage")
			entries, err := os.ReadDir(spool)
			if err != nil && (n >= 54000 || !os.IsNotExist(err)) {
				t.Fatalf("read node spool: %v", err)
			}
			for _, entry := range entries {
				if entry.Name() != ".lock" || entry.IsDir() {
					t.Fatalf("unexpected residual stage spool entry: %s", entry.Name())
				}
			}
			if n >= 54000 && (len(entries) == 0 || wire.stageChunk.Load() == 0) {
				t.Fatal("54k case did not exercise the node spool")
			}

			xrayPID := findChildXrayPID(node)
			t.Logf("scale members=%d raw_proto_bytes=%d add_elapsed=%s upd_elapsed=%s recovery_elapsed=%s master_peak_rss_kib=%d node_peak_rss_kib=%d xray_peak_rss_kib=%d master_cpu_s=%.2f node_cpu_s=%.2f xray_cpu_s=%.2f node_db_kib=%d xray_pid=%d->%d ordAdd=%d ordUpd=%d stageBegin=%d stageChunk=%d stageCommit=%d stageAbort=%d droppedCommit=%d master_cg=[%s] node_cg=[%s]",
				n, rawProtoBytes, addElapsed, updElapsed, recoveryElapsed,
				readProcessPeakRSSKB(master), readProcessPeakRSSKB(node), readPIDPeakRSSKB(xrayPID),
				readPIDCPUTimeSec(master.cmd.Process.Pid), readPIDCPUTimeSec(node.cmd.Process.Pid), readPIDCPUTimeSec(xrayPID),
				fileSizeBytes(filepath.Join(node.dir, "db", "x-ui.db"))/1024,
				xrayPIDAfterAdd, xrayPIDAfterUpdate,
				wire.ordinaryAdd.Load(), wire.ordinaryUpdate.Load(),
				wire.stageBegin.Load(), wire.stageChunk.Load(), wire.stageCommit.Load(), wire.stageAbort.Load(), wire.droppedCommitReply.Load(),
				readCgroupMemoryStats(master.cmd.Process.Pid), readCgroupMemoryStats(node.cmd.Process.Pid))
		})
	}
}

func TestNodeE2E_StagedInboundSlowLinkCancelAndSupersession(t *testing.T) {
	if os.Getenv("XUI_STAGED_SCALE_BENCH") != "1" {
		t.Skip("set XUI_STAGED_SCALE_BENCH=1 to run bounded slow-link, cancel, and supersession qualification")
	}
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Fatal("XUI_NODE_E2E_XRAY_BINARY must be set")
	}
	bin := panelBinary(t)
	master := newPanel(t, bin, "slow-m")
	node := newPanel(t, bin, "slow-n")
	enableFixtureStagedInbound(master)
	enableFixtureStagedInbound(node)
	master.requestTimeout = 120 * time.Second
	node.requestTimeout = 120 * time.Second
	target := newPayloadTarget(t)
	node.allowFixturePayload(target.Listener.Addr().(*net.TCPAddr).Port)
	token := node.mintToken("slow-link", "node-sync")
	node.start()
	master.start()

	u, err := url.Parse(node.url())
	if err != nil {
		t.Fatal(err)
	}
	baseProxy := httputil.NewSingleHostReverseProxy(u)
	var (
		chunkDelayMs atomic.Int64
		pauseOnChunk atomic.Int64
		chunkPaused  chan struct{}
		chunkRelease chan struct{}
		pauseMu      sync.Mutex
		beginCalls   atomic.Int64
		chunkCalls   atomic.Int64
		commitCalls  atomic.Int64
		abortCalls   atomic.Int64
		pingCalls    atomic.Int64
		chunkSeen    atomic.Int64
	)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/panel/api/inbounds/stage/begin":
			beginCalls.Add(1)
		case "/panel/api/inbounds/stage/chunk":
			n := chunkCalls.Add(1)
			if targetIdx := pauseOnChunk.Load(); targetIdx > 0 && chunkSeen.Add(1) == targetIdx {
				pauseMu.Lock()
				paused, release := chunkPaused, chunkRelease
				pauseMu.Unlock()
				if paused != nil {
					close(paused)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
			}
			if d := chunkDelayMs.Load(); d > 0 {
				timer := time.NewTimer(time.Duration(d) * time.Millisecond)
				select {
				case <-timer.C:
				case <-r.Context().Done():
					timer.Stop()
					return
				}
			}
			_ = n
		case "/panel/api/inbounds/stage/commit":
			commitCalls.Add(1)
		case "/panel/api/inbounds/stage/abort":
			abortCalls.Add(1)
		default:
			if strings.Contains(r.URL.Path, "status") || strings.Contains(r.URL.Path, "ping") || strings.Contains(r.URL.Path, "list") || strings.Contains(r.URL.Path, "snapshot") {
				pingCalls.Add(1)
			}
		}
		baseProxy.ServeHTTP(w, r)
	}))
	t.Cleanup(proxySrv.Close)
	proxyAddr := proxySrv.Listener.Addr().(*net.TCPAddr)

	// Seed 54k inbound on master before enabling node so ADD runs over the real 8 MiB ceiling.
	nodeAddObj := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "slow-peer", "scheme": "http", "address": "127.0.0.1", "port": proxyAddr.Port,
		"basePath": "/", "apiToken": token, "enable": false, "allowPrivateAddress": true,
	})
	var createdNode struct {
		Id int `json:"id"`
	}
	if err := json.Unmarshal(nodeAddObj, &createdNode); err != nil || createdNode.Id <= 0 {
		t.Fatalf("decode node: %v", err)
	}
	port := freePort(t)
	clients := buildStagedVLESSClients(54000, "slow-init")
	seedObj := master.call(http.MethodPost, "/panel/api/inbounds/add", buildStagedInboundPayload("slow-v1", port, &createdNode.Id, clients[:1]))
	var seedIb inboundView
	if err := json.Unmarshal(seedObj, &seedIb); err != nil || seedIb.Id <= 0 {
		t.Fatalf("decode inbound: %v", err)
	}
	seedScaleInboundSettings(master, seedIb.Id, marshalScaleSettings(t, clients))
	db, closeDB := master.openDB(false)
	if err := db.Exec("UPDATE nodes SET enable = true, config_dirty = true, config_dirty_at = ? WHERE id = ?", time.Now().UnixMilli(), createdNode.Id).Error; err != nil {
		closeDB()
		t.Fatal(err)
	}
	closeDB()

	// Phase 1: Bounded slow-link ADD (250 ms/chunk extra wire latency across 13.91 MiB).
	chunkDelayMs.Store(250)
	slowAddStart := time.Now()
	eventually(t, 150*time.Second, "bounded slow-link 54k ADD converges", func() (bool, string) {
		if isMasterNodeDirty(master, createdNode.Id) {
			return false, fmt.Sprintf("dirty=true begin=%d chunk=%d commit=%d abort=%d", beginCalls.Load(), chunkCalls.Load(), commitCalls.Load(), abortCalls.Load())
		}
		ib, ok := node.inboundOnPort(port)
		return ok && len(ib.emails()) == 54000, fmt.Sprintf("found=%t", ok)
	})
	slowAddElapsed := time.Since(slowAddStart).Round(time.Millisecond)
	xrayPID := findChildXrayPID(node)
	if xrayPID <= 0 {
		t.Fatal("xray child PID missing after slow-link ADD")
	}
	probeVLESSPayload(t, port, clients[1]["id"].(string), target)

	// Phase 2: Over-budget slow link (8 s/chunk -> exceeds 25s RPC window), verify bounded timeout + abort + presence liveness, then clean recovery.
	clientsV2 := append([]map[string]any{}, clients...)
	v2Row := make(map[string]any, len(clients[10]))
	for k, v := range clients[10] {
		v2Row[k] = v
	}
	v2Row["comment"] = "over-budget-slow"
	clientsV2[10] = v2Row

	abortsBeforeSlowFail := abortCalls.Load()
	pingsBeforeSlowFail := pingCalls.Load()
	chunkDelayMs.Store(8000)
	seedScaleInboundSettings(master, seedIb.Id, marshalScaleSettings(t, clientsV2))
	markMasterNodeDirty(t, master, createdNode.Id)
	eventually(t, 60*time.Second, "over-budget slow link times out cleanly and calls abort without starving presence", func() (bool, string) {
		raw := master.call(http.MethodGet, "/panel/api/nodes/list", nil)
		online := strings.Contains(string(raw), `"status":"online"`)
		return abortCalls.Load() > abortsBeforeSlowFail && online && pingCalls.Load() > pingsBeforeSlowFail,
			fmt.Sprintf("aborts=%d->%d online=%t pings=%d->%d", abortsBeforeSlowFail, abortCalls.Load(), online, pingsBeforeSlowFail, pingCalls.Load())
	})
	// Restore link speed and verify convergence to v2 without residual spool or core restart.
	chunkDelayMs.Store(200)
	slowRecoverStart := time.Now()
	eventually(t, 120*time.Second, "recovered slow link converges v2", func() (bool, string) {
		return !isMasterNodeDirty(master, createdNode.Id), fmt.Sprintf("dirty=true begin=%d chunk=%d commit=%d abort=%d", beginCalls.Load(), chunkCalls.Load(), commitCalls.Load(), abortCalls.Load())
	})
	slowRecoverElapsed := time.Since(slowRecoverStart).Round(time.Millisecond)
	if pidNow := findChildXrayPID(node); pidNow != xrayPID {
		t.Fatalf("slow-link recovery restarted xray: %d -> %d", xrayPID, pidNow)
	}

	// Phase 3: Mid-upload supersession (pause chunk 2, disable node to trigger recheck abort, re-enable with newer v3 revision).
	clientsV3 := append([]map[string]any{}, clientsV2...)
	v3Row := make(map[string]any, len(clients[20]))
	for k, v := range clients[20] {
		v3Row[k] = v
	}
	v3Row["comment"] = "superseded-v3"
	clientsV3[20] = v3Row

	pauseMu.Lock()
	chunkPaused = make(chan struct{})
	chunkRelease = make(chan struct{})
	pauseMu.Unlock()
	chunkSeen.Store(0)
	chunkDelayMs.Store(0)
	pauseOnChunk.Store(2)

	abortsBeforeCancel := abortCalls.Load()
	seedScaleInboundSettings(master, seedIb.Id, marshalScaleSettings(t, clientsV3))
	markMasterNodeDirty(t, master, createdNode.Id)
	select {
	case <-chunkPaused:
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for staged upload to reach chunk 2")
	}
	// Disable node on master while chunk 2 is paused, then release so checkTransferEpoch aborts cleanly.
	db, closeDB = master.openDB(false)
	if err := db.Exec("UPDATE nodes SET enable = false WHERE id = ?", createdNode.Id).Error; err != nil {
		closeDB()
		t.Fatal(err)
	}
	closeDB()
	pauseOnChunk.Store(0)
	close(chunkRelease)
	eventually(t, 30*time.Second, "disabled node aborts in-flight staged upload", func() (bool, string) {
		return abortCalls.Load() > abortsBeforeCancel, fmt.Sprintf("aborts=%d->%d", abortsBeforeCancel, abortCalls.Load())
	})

	// Re-enable node with final v4 revision and confirm clean convergence + zero residual spool + stable PID.
	clientsV4 := append([]map[string]any{}, clientsV3...)
	v4Row := make(map[string]any, len(clients[30]))
	for k, v := range clients[30] {
		v4Row[k] = v
	}
	v4Row["comment"] = "final-v4"
	clientsV4[30] = v4Row
	seedScaleInboundSettings(master, seedIb.Id, marshalScaleSettings(t, clientsV4))
	db, closeDB = master.openDB(false)
	if err := db.Exec("UPDATE nodes SET enable = true, config_dirty = true, config_dirty_at = ? WHERE id = ?", time.Now().UnixMilli(), createdNode.Id).Error; err != nil {
		closeDB()
		t.Fatal(err)
	}
	closeDB()
	supersedeStart := time.Now()
	eventually(t, 120*time.Second, "re-enabled node converges superseded v4 cleanly", func() (bool, string) {
		return !isMasterNodeDirty(master, createdNode.Id), fmt.Sprintf("dirty=true begin=%d chunk=%d commit=%d abort=%d", beginCalls.Load(), chunkCalls.Load(), commitCalls.Load(), abortCalls.Load())
	})
	supersedeElapsed := time.Since(supersedeStart).Round(time.Millisecond)
	nodeIbFinal, ok := node.inboundOnPort(port)
	if !ok {
		t.Fatal("final inbound missing on node")
	}
	finalClients := decodeStagedInboundClients(t, "final-v4", nodeIbFinal)
	if finalClients[clients[30]["email"].(string)]["comment"] != "final-v4" {
		t.Fatalf("final v4 comment = %v, want final-v4", finalClients[clients[30]["email"].(string)]["comment"])
	}
	if pidNow := findChildXrayPID(node); pidNow != xrayPID {
		t.Fatalf("supersession recovery restarted xray: %d -> %d", xrayPID, pidNow)
	}
	probeVLESSPayload(t, port, clients[1]["id"].(string), target)
	spoolEntries, err := os.ReadDir(filepath.Join(node.dir, "db", ".x-ui-inbound-stage"))
	if err != nil {
		t.Fatalf("read spool: %v", err)
	}
	for _, entry := range spoolEntries {
		if entry.Name() != ".lock" || entry.IsDir() {
			t.Fatalf("unexpected residual spool entry: %s", entry.Name())
		}
	}
	t.Logf("slow_cancel_supersede slow_add=%s slow_recover=%s supersede_v4=%s begin=%d chunk=%d commit=%d abort=%d pings=%d xray_pid=%d master_peak_rss_kib=%d node_peak_rss_kib=%d xray_peak_rss_kib=%d",
		slowAddElapsed, slowRecoverElapsed, supersedeElapsed,
		beginCalls.Load(), chunkCalls.Load(), commitCalls.Load(), abortCalls.Load(), pingCalls.Load(), xrayPID,
		readProcessPeakRSSKB(master), readProcessPeakRSSKB(node), readPIDPeakRSSKB(xrayPID))
}
