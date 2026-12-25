package job

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/op/go-logging"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// A node's IP-limit job only reads rows for its own clients, so pushing the
// whole table made every node store and echo back the entire fleet's IPs.
func TestNodeTrafficSyncPushesOnlyHostedClientIps(t *testing.T) {
	xuilogger.InitLogger(logging.ERROR)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })

	var mu sync.Mutex
	pushed := map[string][]string{}
	now := time.Now().Unix()
	for i, email := range []string{"a@node", "b@node"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "inbounds/list"):
				settings := fmt.Sprintf(`{"clients":[{"email":%q,"id":"0000000%d-0000-4000-8000-000000000000","enable":true}],"decryption":"none"}`, email, i)
				ib, _ := json.Marshal([]map[string]any{{
					"id": 1, "tag": fmt.Sprintf("in-%d", 20000+i), "port": 20000 + i, "protocol": "vless", "enable": true,
					"settings": settings, "streamSettings": `{"network":"tcp"}`, "sniffing": `{}`,
					"clientStats": []map[string]any{{"email": email, "enable": true}},
				}})
				_, _ = w.Write([]byte(`{"success":true,"obj":` + string(ib) + `}`))
				return
			case strings.HasSuffix(r.URL.Path, "server/clientIps") && r.Method == http.MethodPost:
				var rows []model.InboundClientIps
				_ = json.NewDecoder(r.Body).Decode(&rows)
				mu.Lock()
				for _, row := range rows {
					pushed[email] = append(pushed[email], row.ClientEmail)
				}
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		t.Cleanup(srv.Close)
		host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
		portNum, _ := strconv.Atoi(port)
		if err := database.GetDB().Create(&model.Node{
			Name: email, Scheme: "http", Address: host, Port: portNum, BasePath: "/", ApiToken: "tok",
			Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "verify",
		}).Error; err != nil {
			t.Fatalf("create node: %v", err)
		}
		if err := database.GetDB().Create(&model.InboundClientIps{
			ClientEmail: email, Ips: fmt.Sprintf(`[{"ip":"10.0.0.%d","timestamp":%d}]`, i+1, now),
		}).Error; err != nil {
			t.Fatalf("seed client ips: %v", err)
		}
	}

	job := NewNodeTrafficSyncJob()
	job.Run()
	job.workers.Wait()
	job.Close()

	for _, email := range []string{"a@node", "b@node"} {
		if got := pushed[email]; !slices.Equal(got, []string{email}) {
			t.Errorf("node hosting %s received IP rows for %v, want only [%s]", email, got, email)
		}
	}
}

func TestNodeTrafficSyncMergesFourOverlappingIPReports(t *testing.T) {
	loggerInitOnce.Do(func() { xuilogger.InitLogger(logging.ERROR) })
	isolateIPPollDatabase(t)
	dbPath := filepath.Join(t.TempDir(), "x-ui.db")
	dbtest.InitDB(t, dbPath)
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	db := database.GetDB()

	const email = "shared-ip@example.test"
	const common = "198.51.100.1"
	const size = 4
	const clientID = "00000001-0000-4000-8000-000000000000"
	const subscriptionID = "shared-fixture"
	settings := fmt.Sprintf(`{"clients":[{"email":%q,"id":%q,"subId":%q,"enable":true}],"decryption":"none"}`, email, clientID, subscriptionID)
	now := time.Now().Unix()
	arrived := make(chan int, size)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	for i := range size {
		guid := fmt.Sprintf("edge-%d", i)
		port := 29500 + i
		tag := fmt.Sprintf("in-%d", port)
		entries := []model.ClientIpEntry{
			{IP: fmt.Sprintf("192.0.2.%d", i+1), Timestamp: now - int64(i)},
			{IP: common, Timestamp: now - int64(i)},
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var obj any = []any{}
			switch {
			case strings.HasSuffix(r.URL.Path, "/inbounds/list"):
				obj = []*model.Inbound{{Id: i + 1, Tag: tag, Port: port, Protocol: model.VLESS, Enable: true, Settings: settings}}
			case strings.HasSuffix(r.URL.Path, "/server/clientIps") && r.Method == http.MethodGet:
				encoded, _ := json.Marshal(entries)
				obj = []model.InboundClientIps{{ClientEmail: email, Ips: string(encoded)}}
			case strings.HasSuffix(r.URL.Path, "/clients/clientIpsByGuid"):
				arrived <- i
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				obj = map[string]map[string][]model.ClientIpEntry{guid: {email: entries}, "unowned": {email: entries}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
		}))
		t.Cleanup(server.Close)
		host, rawPort, _ := strings.Cut(strings.TrimPrefix(server.URL, "http://"), ":")
		httpPort, err := strconv.Atoi(rawPort)
		if err != nil {
			t.Fatal(err)
		}
		node := &model.Node{
			Name: guid, Guid: guid, Scheme: "http", Address: host, Port: httpPort,
			BasePath: "/", ApiToken: "tok", Enable: true, Status: "online", AllowPrivateAddress: true,
		}
		if err := db.Create(node).Error; err != nil {
			t.Fatal(err)
		}
		// A node is not allowed to claim a client attached only to another node.
		// Establish the shared membership on the hub before any node reports it.
		inbound := &model.Inbound{
			NodeID: &node.Id, UserId: 1, Port: port, Tag: tag, Protocol: model.VLESS, Enable: true, Settings: settings,
		}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.ClientService{}).SyncInbound(db, inbound.Id, []model.Client{
			{Email: email, ID: clientID, SubID: subscriptionID, Enable: true},
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.Model(&model.ClientInbound{}).Where("incarnation <> ''").UpdateColumn("incarnation", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(dbPath); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	job := NewNodeTrafficSyncJob()
	t.Cleanup(func() { unblock(); job.Close() })
	job.Run()
	deadline := time.After(5 * time.Second)
	for range size {
		select {
		case <-arrived:
		case <-deadline:
			t.Fatal("four independent polls did not reach the attribution endpoint together")
		}
	}
	unblock()
	job.workers.Wait()

	var flat model.InboundClientIps
	if err := db.Where("client_email = ?", email).First(&flat).Error; err != nil {
		t.Fatal(err)
	}
	var flatEntries []model.ClientIpEntry
	if err := json.Unmarshal([]byte(flat.Ips), &flatEntries); err != nil {
		t.Fatal(err)
	}
	wantFlat := map[string]int64{common: now}
	for i := range size {
		wantFlat[fmt.Sprintf("192.0.2.%d", i+1)] = now - int64(i)
	}
	for _, entry := range flatEntries {
		if want, ok := wantFlat[entry.IP]; !ok || want != entry.Timestamp {
			t.Fatalf("unexpected flat IP entry %+v (all entries %v, remaining expected %v)", entry, flatEntries, wantFlat)
		}
		delete(wantFlat, entry.IP)
	}
	if len(wantFlat) != 0 {
		t.Fatalf("flat IP union missing %v", wantFlat)
	}
	tree, err := (&service.InboundService{}).GetClientIpsByGuid()
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != size {
		t.Fatalf("expected %d scoped GUIDs, got %+v", size, tree)
	}
	for i := range size {
		entries := tree[fmt.Sprintf("edge-%d", i)][email]
		want := fmt.Sprintf("192.0.2.%d", i+1)
		if len(entries) != 2 || !slices.Contains(entries, model.ClientIpEntry{IP: want, Timestamp: now - int64(i)}) {
			t.Fatalf("wrong attribution for edge %d: %+v", i, entries)
		}
	}
	scanner := NewCheckClientIpJob()
	inbounds, err := scanner.loadInboundsByEmails([]string{email})
	if err != nil {
		t.Fatal(err)
	}
	inbound := inbounds[email]
	if inbound == nil {
		t.Fatalf("no linked inbound for %s", email)
	}
	single := []model.ClientIpEntry{{IP: common, Timestamp: now}}
	bans, kept := scanner.updateInboundClientIps(db, &flat, inbound, email, size, 0, single, true, true)
	oldest := model.ClientIpEntry{IP: "192.0.2.4", Timestamp: now - 3}
	if kept != size || !slices.Equal(bans, []model.ClientIpEntry{oldest}) {
		t.Fatalf("recent remote IPs after membership upgrade: kept=%d, bans=%v", kept, bans)
	}

	for i := range flatEntries {
		flatEntries[i].Timestamp -= 240
	}
	history, err := model.MarshalClientIpEntries(flatEntries)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&flat).UpdateColumn("ips", history).Error; err != nil {
		t.Fatal(err)
	}
	flat.Ips = history
	bans, kept = scanner.updateInboundClientIps(db, &flat, inbound, email, 1, 0, single, true, true)
	if len(bans) != 0 || kept != 1 {
		t.Fatalf("persisted peer history counted as live: kept=%d, bans=%v", kept, bans)
	}
}

func TestClientIpSyncPostgresScheduler(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires PostgreSQL")
	}
	t.Run("overlapping reports", TestNodeTrafficSyncMergesFourOverlappingIPReports)
	t.Run("obsolete reports", TestNodeTrafficSyncDropsObsoleteIPReport)
}

func TestNodeTrafficSyncDropsObsoleteIPReport(t *testing.T) {
	loggerInitOnce.Do(func() { xuilogger.InitLogger(logging.ERROR) })
	for _, stage := range []string{"disable during flat fetch", "disable during attribution fetch", "delete after attribution read"} {
		t.Run(stage, func(t *testing.T) {
			isolateIPPollDatabase(t)
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			service.StartTrafficWriter()
			t.Cleanup(service.StopTrafficWriter)
			runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
			t.Cleanup(func() { runtime.SetManager(nil) })
			db := database.GetDB()

			const email = "late-ip@example.test"
			const tag = "in-29444"
			const guid = "ip-reporter"
			seen, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			now := time.Now().Unix()
			entry := model.ClientIpEntry{IP: "192.0.2.40", Timestamp: now}
			settings := fmt.Sprintf(`{"clients":[{"email":%q,"id":"00000001-0000-4000-8000-000000000000","enable":true}],"decryption":"none"}`, email)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var obj any = []any{}
				switch {
				case strings.HasSuffix(r.URL.Path, "/inbounds/list"):
					obj = []*model.Inbound{{Id: 1, Tag: tag, Port: 29444, Protocol: model.VLESS, Enable: true, Settings: settings}}
				case strings.HasSuffix(r.URL.Path, "/server/clientIps") && r.Method == http.MethodGet && stage == "disable during flat fetch":
					close(seen)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					obj = []model.InboundClientIps{{ClientEmail: email, Ips: fmt.Sprintf(`[{"ip":%q,"timestamp":%d}]`, entry.IP, now)}}
				case strings.HasSuffix(r.URL.Path, "/clients/clientIpsByGuid"):
					if stage == "disable during attribution fetch" {
						close(seen)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					obj = map[string]map[string][]model.ClientIpEntry{guid: {email: {entry}}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
			}))
			t.Cleanup(server.Close)
			host, port, _ := strings.Cut(strings.TrimPrefix(server.URL, "http://"), ":")
			portNum, err := strconv.Atoi(port)
			if err != nil {
				t.Fatal(err)
			}
			node := &model.Node{
				Name: guid, Guid: guid, Scheme: "http", Address: host, Port: portNum,
				BasePath: "/", ApiToken: "tok", Enable: true, Status: "online", AllowPrivateAddress: true,
			}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}

			const hook = "test:park-obsolete-attribution"
			if stage == "delete after attribution read" {
				park := sync.OnceFunc(func() { close(seen); <-release })
				if err := db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Table == "node_client_ips" {
						park()
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })
			}
			job := NewNodeTrafficSyncJob()
			t.Cleanup(func() { unblock(); job.Close() })
			job.Run()
			select {
			case <-seen:
			case <-time.After(3 * time.Second):
				t.Fatal("IP sync did not reach the requested barrier")
			}

			svc := &service.NodeService{}
			if stage == "delete after attribution read" {
				if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Update("node_id", nil).Error; err != nil {
					t.Fatal(err)
				}
				if err := svc.Delete(node.Id); err != nil {
					t.Fatal(err)
				}
			} else if err := svc.SetEnable(node.Id, false); err != nil {
				t.Fatal(err)
			}
			unblock()
			job.workers.Wait()
			var attribution, flat int64
			if err := db.Model(&model.NodeClientIp{}).Where("email = ?", email).Count(&attribution).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.InboundClientIps{}).Where("client_email = ?", email).Count(&flat).Error; err != nil {
				t.Fatal(err)
			}
			if attribution != 0 || flat != 0 {
				t.Fatalf("obsolete poll persisted attribution=%d flat=%d", attribution, flat)
			}
		})
	}
}

func isolateIPPollDatabase(t *testing.T) {
	t.Helper()
	if os.Getenv("XUI_DB_TYPE") != "postgres" {
		return
	}
	cleanup, err := testpg.IsolatePackage("job_ip_poll")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
}
