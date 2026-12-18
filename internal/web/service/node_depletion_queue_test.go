package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func TestRemoteDepletionRetainsUnacknowledgedCutoff(t *testing.T) {
	for _, scenario := range []string{"pre-admission", "lost acknowledgement", "metadata edit", "token rotation", "renewal", "recreated email", "rebound node", "legacy refused", "legacy lost acknowledgement", "legacy HTTP failure", "legacy unauthorized", "legacy forbidden", "legacy dirty config"} {
		t.Run(scenario, func(t *testing.T) {
			if os.Getenv("XUI_DB_TYPE") == database.DialectPostgres {
				cleanup, err := testpg.IsolatePackage("depletion_delivery")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(cleanup)
				setupScaleDB(t)
			} else {
				setupConflictDB(t)
			}
			useTestRuntimeManager(t)
			db := database.GetDB()
			const email = "depleted@example.test"
			var requests, cutoffs atomic.Int32
			var upgraded atomic.Bool
			legacy := strings.HasPrefix(scenario, "legacy ")
			var receiver *httptest.Server
			receiver = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !legacy || upgraded.Load() {
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				}
				if r.URL.Path == "/panel/api/inbounds/catalog" {
					if scenario == "legacy refused" && !upgraded.Load() {
						w.Header().Set("Connection", "close")
						_ = receiver.Listener.Close()
					}
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
					return
				}
				hit := requests.Add(1)
				if legacy && !upgraded.Load() {
					if r.URL.Path != "/panel/api/server/restartXrayService" {
						t.Errorf("legacy cutoff used %s", r.URL.Path)
					}
					if scenario == "legacy unauthorized" || scenario == "legacy forbidden" {
						if hit == 1 {
							code := http.StatusUnauthorized
							if scenario == "legacy forbidden" {
								code = http.StatusForbidden
							}
							http.Error(w, "rejected before handler", code)
							return
						}
						cutoffs.Add(1)
						fmt.Fprint(w, `{"success":true}`)
						return
					}
					if scenario == "legacy dirty config" {
						cutoffs.Add(1)
						fmt.Fprint(w, `{"success":true}`)
						return
					}
					if scenario == "legacy HTTP failure" {
						http.Error(w, "legacy upstream failure", http.StatusServiceUnavailable)
						return
					}
					cutoffs.Add(1)
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				if r.URL.Path != "/panel/api/server/dropDepletedSessions" {
					t.Errorf("cutoff used %s", r.URL.Path)
				}
				var body struct {
					Guid   string
					Emails []string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
					body.Guid != "original" || len(body.Emails) != 1 || body.Emails[0] != email {
					t.Errorf("unexpected cutoff: %+v, %v", body, err)
				}
				if legacy {
					fmt.Fprint(w, `{"success":true}`)
					return
				}
				if hit == 1 && scenario != "lost acknowledgement" {
					http.Error(w, "request did not reach receiver", http.StatusServiceUnavailable)
					return
				}
				cutoffs.CompareAndSwap(0, 1)
				if hit == 1 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				fmt.Fprint(w, `{"success":true}`)
			}))
			receiver.Start()
			t.Cleanup(receiver.Close)
			port := receiver.Listener.Addr().(*net.TCPAddr).Port
			node := model.Node{
				Name: "depletion-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
				Enable: true, AllowPrivateAddress: true, Guid: "original", ApiToken: "test",
			}
			if err := db.Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			client := model.Client{Email: email, ID: "00000000-0000-4000-8000-000000000011"}
			inbound := nodeInbound(t, node.Id, freeLoopbackPort(t), []model.Client{client})
			if err := db.Transaction(func(tx *gorm.DB) error {
				return queueRemoteDepletion(tx, map[int][]string{node.Id: {email}})
			}); err != nil {
				t.Fatal(err)
			}

			deliver := func() error {
				return deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
			}
			assertPending := func(want int64) {
				t.Helper()
				var count int64
				if err := db.Model(&model.NodePendingDepletion{}).Count(&count).Error; err != nil || count != want {
					t.Fatalf("pending=%d want=%d: %v", count, want, err)
				}
			}
			if scenario == "legacy dirty config" {
				if err := db.Model(&node).Update("config_dirty", true).Error; err != nil {
					t.Fatal(err)
				}
				if err := deliver(); err != nil {
					t.Fatal(err)
				}
				assertPending(1)
				if requests.Load() != 0 {
					t.Fatalf("restart raced unapplied configuration: %d requests", requests.Load())
				}
				if err := db.Model(&node).Update("config_dirty", false).Error; err != nil {
					t.Fatal(err)
				}
				if err := deliver(); err != nil {
					t.Fatal(err)
				}
				assertPending(0)
				if got := cutoffs.Load(); got != 1 {
					t.Fatalf("reconciled config caused %d cutoffs, want 1", got)
				}
				return
			}
			if err := deliver(); err == nil {
				t.Fatal("first delivery acknowledged an injected failure")
			}
			assertPending(1)
			switch scenario {
			case "metadata edit":
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).
					Updates(map[string]any{"comment": "kept while disabled", "updated_at": time.Now().Add(time.Second).UnixMilli()}).Error; err != nil {
					t.Fatal(err)
				}
			case "token rotation":
				if err := db.Model(&node).Update("api_token", "rotated-test-token").Error; err != nil {
					t.Fatal(err)
				}
			case "legacy lost acknowledgement", "legacy HTTP failure":
				if err := database.CloseDB(); err != nil {
					t.Fatal(err)
				}
				if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = database.CloseDB() })
				db = database.GetDB()
				useTestRuntimeManager(t)
				if err := deliver(); !errors.Is(err, errLegacyDepletionUncertain) {
					t.Fatalf("legacy retry returned %v, want unresolved cutoff", err)
				}
				assertPending(1)
				if requests.Load() != 1 {
					t.Fatalf("legacy restart repeated after reopening: %d requests", requests.Load())
				}
				upgraded.Store(true)
			case "legacy refused":
				if requests.Load() != 0 {
					t.Fatalf("refused request reached receiver: %d requests", requests.Load())
				}
				var pending model.NodePendingDepletion
				if err := db.First(&pending).Error; err != nil || pending.LegacyAttemptID != "" {
					t.Fatalf("refused request should be eligible for retry: %+v (%v)", pending, err)
				}
				return
			case "renewal":
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", true).Error; err != nil {
					t.Fatal(err)
				}
			case "recreated email":
				if err := db.Where("email = ?", email).Delete(&model.ClientRecord{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
					t.Fatal(err)
				}
			case "rebound node":
				if err := db.Model(&node).Update("guid", "replacement").Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := deliver(); err != nil {
				t.Fatal(err)
			}
			assertPending(0)
			switch scenario {
			case "pre-admission", "lost acknowledgement", "metadata edit", "token rotation", "legacy lost acknowledgement", "legacy unauthorized", "legacy forbidden":
				if requests.Load() != 2 || cutoffs.Load() != 1 {
					t.Fatalf("requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			case "legacy HTTP failure":
				if requests.Load() != 2 || cutoffs.Load() != 0 {
					t.Fatalf("unexpected legacy replay: requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			default:
				if requests.Load() != 1 || cutoffs.Load() != 0 {
					t.Fatalf("stale or legacy cutoff replayed: requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			}
		})
	}
}

func TestDepletionPageBatchesGenerationsAndSkipsDisabledNodes(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") == database.DialectPostgres {
		cleanup, err := testpg.IsolatePackage("depletion_page_batch")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		setupScaleDB(t)
	} else {
		setupConflictDB(t)
	}
	useTestRuntimeManager(t)
	db := database.GetDB()

	var updates, deletes atomic.Int32
	const updateHook = "test:count_depletion_page_updates"
	const deleteHook = "test:count_depletion_page_deletes"
	_ = db.Callback().Update().Before("gorm:update").Register(updateHook, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "node_pending_depletions" {
			updates.Add(1)
		}
	})
	_ = db.Callback().Delete().Before("gorm:delete").Register(deleteHook, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "node_pending_depletions" {
			deletes.Add(1)
		}
	})
	t.Cleanup(func() {
		_ = db.Callback().Update().Remove(updateHook)
		_ = db.Callback().Delete().Remove(deleteHook)
	})

	t.Run("batches_distinct_generations_with_generation_fence", func(t *testing.T) {
		const total = sqlInChunk + 5
		const wantChunks = (total + sqlInChunk - 1) / sqlInChunk

		rows := make([]model.NodePendingDepletion, total)
		for i := range total {
			rows[i] = model.NodePendingDepletion{
				NodeID:     41,
				Email:      fmt.Sprintf("tick-%04d@example.test", i),
				Generation: fmt.Sprintf("gen-%04d", i),
			}
		}
		if err := db.CreateInBatches(&rows, 100).Error; err != nil {
			t.Fatal(err)
		}
		// Simulate row 0 being re-queued under a newer generation before settlement runs.
		if err := db.Model(&model.NodePendingDepletion{}).
			Where("node_id = ? AND email = ?", 41, rows[0].Email).
			Update("generation", "gen-replaced").Error; err != nil {
			t.Fatal(err)
		}

		updates.Store(0)
		const anchor int64 = 123456
		if err := updateDepletionPage(db, rows, anchor, false); err != nil {
			t.Fatalf("updateDepletionPage update: %v", err)
		}
		if got := int(updates.Load()); got != wantChunks {
			t.Fatalf("update statements = %d, want %d across %d distinct generations", got, wantChunks, total)
		}

		var fenced model.NodePendingDepletion
		if err := db.Where("node_id = ? AND email = ?", 41, rows[0].Email).First(&fenced).Error; err != nil {
			t.Fatal(err)
		}
		if fenced.Generation != "gen-replaced" || fenced.LastAttemptAt != 0 {
			t.Fatalf("fenced row mutated: %+v", fenced)
		}
		var bumped int64
		if err := db.Model(&model.NodePendingDepletion{}).
			Where("node_id = ? AND last_attempt_at = ?", 41, anchor).
			Count(&bumped).Error; err != nil || bumped != total-1 {
			t.Fatalf("bumped rows = %d (err=%v), want %d", bumped, err, total-1)
		}

		deletes.Store(0)
		if err := updateDepletionPage(db, rows, 0, true); err != nil {
			t.Fatalf("updateDepletionPage delete: %v", err)
		}
		if got := int(deletes.Load()); got != wantChunks {
			t.Fatalf("delete statements = %d, want %d across %d distinct generations", got, wantChunks, total)
		}
		var remaining []model.NodePendingDepletion
		if err := db.Where("node_id = ?", 41).Find(&remaining).Error; err != nil {
			t.Fatal(err)
		}
		if len(remaining) != 1 || remaining[0].Email != rows[0].Email || remaining[0].Generation != "gen-replaced" {
			t.Fatalf("remaining rows = %+v, want only fenced row", remaining)
		}
		if err := db.Where("node_id = ?", 41).Delete(&model.NodePendingDepletion{}).Error; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("skips_disabled_node_writes_until_reenabled", func(t *testing.T) {
		var cutoffs atomic.Int32
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
			case "/panel/api/server/dropDepletedSessions":
				cutoffs.Add(1)
				fmt.Fprint(w, `{"success":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(receiver.Close)

		port := receiver.Listener.Addr().(*net.TCPAddr).Port
		disabled := model.Node{
			Name: "disabled-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
			Enable: true, AllowPrivateAddress: true, Guid: "disabled-guid", ApiToken: "test",
		}
		if err := db.Create(&disabled).Error; err != nil {
			t.Fatal(err)
		}
		const disabledEmail = "disabled-node@example.test"
		_ = nodeInbound(t, disabled.Id, freeLoopbackPort(t), []model.Client{
			{Email: disabledEmail, Enable: false, ID: "00000000-0000-4000-8000-000000000601"},
		})
		if err := db.Model(&model.ClientRecord{}).Where("email = ?", disabledEmail).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			return queueRemoteDepletion(tx, map[int][]string{disabled.Id: {disabledEmail}})
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&disabled).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}

		parkedNodes := make([]model.Node, 127)
		for i := range parkedNodes {
			parkedNodes[i] = model.Node{
				Name: fmt.Sprintf("parked-peer-%03d", i), Scheme: "http", Address: "127.0.0.1", Port: port,
				Enable: true, AllowPrivateAddress: true, Guid: fmt.Sprintf("parked-guid-%03d", i), ApiToken: "test",
			}
		}
		if err := db.CreateInBatches(&parkedNodes, 127).Error; err != nil {
			t.Fatal(err)
		}
		parkedIDs := make([]int, len(parkedNodes))
		parkedRows := make([]model.NodePendingDepletion, len(parkedNodes))
		for i, n := range parkedNodes {
			parkedIDs[i] = n.Id
			parkedRows[i] = model.NodePendingDepletion{
				NodeID: n.Id, Email: fmt.Sprintf("parked-%03d@example.test", i), Generation: fmt.Sprintf("gen-parked-%03d", i),
			}
		}
		if err := db.Model(&model.Node{}).Where("id IN ?", parkedIDs).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.CreateInBatches(&parkedRows, 127).Error; err != nil {
			t.Fatal(err)
		}

		active := model.Node{
			Name: "active-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
			Enable: true, AllowPrivateAddress: true, Guid: "active-guid", ApiToken: "test",
		}
		if err := db.Create(&active).Error; err != nil {
			t.Fatal(err)
		}
		const activeEmail = "active-node@example.test"
		_ = nodeInbound(t, active.Id, freeLoopbackPort(t), []model.Client{
			{Email: activeEmail, Enable: false, ID: "00000000-0000-4000-8000-000000000602"},
		})
		if err := db.Model(&model.ClientRecord{}).Where("email = ?", activeEmail).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			return queueRemoteDepletion(tx, map[int][]string{active.Id: {activeEmail}})
		}); err != nil {
			t.Fatal(err)
		}
		const deletedNodeID = 99991
		if err := db.Create(&model.NodePendingDepletion{
			NodeID: deletedNodeID, Email: "orphan-node@example.test", Generation: "gen-orphan",
		}).Error; err != nil {
			t.Fatal(err)
		}

		updates.Store(0)
		if err := deliverRemoteDepletion(t.Context(), db, disabled.Id, time.Now().Add(time.Second).UnixMilli()); err != nil {
			t.Fatalf("disabled node delivery: %v", err)
		}
		if got := updates.Load(); got != 0 {
			t.Fatalf("disabled node delivery executed %d UPDATE statements, want 0", got)
		}

		updates.Store(0)
		dispatchRemoteDepletion()
		if err := WaitRemoteDepletionDispatch(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := updates.Load(); got != 1 {
			t.Fatalf("dispatch executed %d UPDATE statements, want 1 (active node only)", got)
		}
		if got := cutoffs.Load(); got != 1 {
			t.Fatalf("cutoffs = %d, want 1 for active node", got)
		}
		var orphanRemaining int64
		if err := db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", deletedNodeID).Count(&orphanRemaining).Error; err != nil || orphanRemaining != 0 {
			t.Fatalf("deleted node orphan remaining = %d (err=%v), want 0", orphanRemaining, err)
		}

		var disabledRow model.NodePendingDepletion
		if err := db.Where("node_id = ?", disabled.Id).First(&disabledRow).Error; err != nil {
			t.Fatalf("disabled node row missing: %v", err)
		}
		if disabledRow.LastAttemptAt != 0 {
			t.Fatalf("disabled node row last_attempt_at = %d, want 0", disabledRow.LastAttemptAt)
		}
		var activeRemaining int64
		if err := db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", active.Id).Count(&activeRemaining).Error; err != nil || activeRemaining != 0 {
			t.Fatalf("active node remaining = %d (err=%v), want 0", activeRemaining, err)
		}

		if err := db.Model(&disabled).Update("enable", true).Error; err != nil {
			t.Fatal(err)
		}
		dispatchRemoteDepletion()
		if err := WaitRemoteDepletionDispatch(t.Context()); err != nil {
			t.Fatal(err)
		}
		var disabledRemaining int64
		if err := db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", disabled.Id).Count(&disabledRemaining).Error; err != nil || disabledRemaining != 0 {
			t.Fatalf("re-enabled node remaining = %d (err=%v), want 0", disabledRemaining, err)
		}
		if got := cutoffs.Load(); got != 2 {
			t.Fatalf("cutoffs after re-enable = %d, want 2", got)
		}
	})
}
