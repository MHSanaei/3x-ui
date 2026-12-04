//go:build node_load_bench

package nodee2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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

// TestPairedDisposableNodeLoad creates a fresh disposable PostgreSQL database per panel.
// Running with node_load_bench keeps the paired, minutes-long measurement separate from CI.
func TestPairedDisposableNodeLoad(t *testing.T) {
	baseline := os.Getenv("XUI_NODE_E2E_PRE_UPGRADE_BINARY")
	if baseline == "" || os.Getenv("XUI_NODE_E2E_POSTGRES_DSN") == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Fatal("set the baseline panel, disposable PostgreSQL DSN, and Xray binary")
	}
	fixturePortOffset.Store(2000)
	for _, kind := range []struct{ name, binary string }{
		{"main", baseline},
		{"candidate", panelBinary(t)},
	} {
		t.Run(kind.name, func(t *testing.T) { runPairedLoad(t, kind.binary) })
	}
}

type loadSample struct{ node, ms, size int }

func runPairedLoad(t *testing.T, binary string) {
	m := newPanel(t, binary, "load-master")
	var mu sync.Mutex
	var samples []loadSample
	var pending atomic.Bool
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
			for j := range 32 {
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
				time.Sleep(250 * time.Millisecond)
			}
			eventually(t, 2*settleTimeout, "all real peers progress and both observed counters merge", func() (bool, string) {
				checkAccounting()
				mu.Lock()
				defer mu.Unlock()
				var all [4]bool
				for _, s := range samples[before:] {
					all[s.node] = true
				}
				return all == [4]bool{true, true, true, true} && recovered[0] > 0 && recovered[1] > 0, fmt.Sprintf("peers=%v accounted_ms=%v", all, recovered)
			})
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
			var wait, hold, merge []int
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
			t.Logf("pending=%v phase=%s accounted_ms=%v snapshot_bytes=%d snapshots=%v affected_ms=%s foreground_ms=%s writer_wait_ms=%s writer_hold_ms=%s merge_writer_ms=%s",
				blocked, stage, recovered, bytesSeen, byNode, loadPercentiles(durations), loadPercentiles(foreground), loadPercentiles(wait), loadPercentiles(hold), loadPercentiles(merge))
		}
	}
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
		ib := model.Inbound{UserId: userID, Protocol: model.VLESS, Tag: fmt.Sprintf("load-%d-in-%d", node, i), Port: freePort(p.t), Enable: true,
			Settings: string(settings), StreamSettings: tcpStream, Sniffing: "{}", Remark: "load"}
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
