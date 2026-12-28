package service

import (
	"context"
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

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"

	"gorm.io/gorm"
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
	t.Run("batches_distinct_generations_with_generation_fence", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_batch_gen")
		const nodeID = 77
		const total = sqlInChunk + 5

		// Verify single-row tuple path works cleanly before multi-chunk batching.
		single := model.NodePendingDepletion{NodeID: nodeID, Email: "single@example.test", Generation: "gen-single"}
		if err := db.Create(&single).Error; err != nil {
			t.Fatal(err)
		}
		if err := updateDepletionPage(db, []model.NodePendingDepletion{single}, 111, false); err != nil {
			t.Fatalf("single-row update: %v", err)
		}
		if err := updateDepletionPage(db, []model.NodePendingDepletion{single}, 0, true); err != nil {
			t.Fatalf("single-row delete: %v", err)
		}

		rows := make([]model.NodePendingDepletion, total)
		for i := range rows {
			rows[i] = model.NodePendingDepletion{
				NodeID:     nodeID,
				Email:      fmt.Sprintf("batched-%04d@example.test", i),
				Generation: fmt.Sprintf("gen-%04d", i),
			}
		}
		if err := db.CreateInBatches(&rows, 100).Error; err != nil {
			t.Fatal(err)
		}
		// Advance one row's generation to simulate a concurrent re-queue fence.
		const fencedIdx = 17
		if err := db.Model(&model.NodePendingDepletion{}).
			Where("node_id = ? AND email = ?", nodeID, rows[fencedIdx].Email).
			Update("generation", "gen-requeued").Error; err != nil {
			t.Fatal(err)
		}

		var updates, deletes atomic.Int32
		const updHook, delHook = "test:count_dep_updates", "test:count_dep_deletes"
		if err := db.Callback().Update().After("gorm:update").Register(updHook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "node_pending_depletions" {
				updates.Add(1)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Callback().Delete().After("gorm:delete").Register(delHook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "node_pending_depletions" {
				deletes.Add(1)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = db.Callback().Update().Remove(updHook)
			_ = db.Callback().Delete().Remove(delHook)
		})

		const anchor = int64(987654321)
		if err := updateDepletionPage(db, rows, anchor, false); err != nil {
			t.Fatalf("batch update: %v", err)
		}
		if got := updates.Load(); got != 2 {
			t.Fatalf("update statements = %d, want 2 across %d distinct generations", got, total)
		}
		var fenced model.NodePendingDepletion
		if err := db.Where("node_id = ? AND email = ?", nodeID, rows[fencedIdx].Email).First(&fenced).Error; err != nil {
			t.Fatal(err)
		}
		if fenced.LastAttemptAt != 0 {
			t.Fatalf("fenced row last_attempt_at = %d, want 0", fenced.LastAttemptAt)
		}
		var bumped int64
		if err := db.Model(&model.NodePendingDepletion{}).
			Where("node_id = ? AND last_attempt_at = ?", nodeID, anchor).Count(&bumped).Error; err != nil {
			t.Fatal(err)
		}
		if bumped != total-1 {
			t.Fatalf("bumped rows = %d, want %d", bumped, total-1)
		}

		if err := updateDepletionPage(db, rows, 0, true); err != nil {
			t.Fatalf("batch delete: %v", err)
		}
		if got := deletes.Load(); got != 2 {
			t.Fatalf("delete statements = %d, want 2 across %d distinct generations", got, total)
		}
		var remaining []model.NodePendingDepletion
		if err := db.Where("node_id = ?", nodeID).Find(&remaining).Error; err != nil {
			t.Fatal(err)
		}
		if len(remaining) != 1 || remaining[0].Email != rows[fencedIdx].Email || remaining[0].Generation != "gen-requeued" {
			t.Fatalf("remaining rows = %+v, want only fenced row", remaining)
		}
	})

	t.Run("skips_disabled_node_writes_and_dispatch_starvation", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_disabled_skip")
		const disabledEmail = "disabled-node-client@example.test"
		const activeEmail = "active-node-client@example.test"

		var activeCutoffs, disabledCutoffs atomic.Int32
		newReceiver := func(guid string, counter *atomic.Int32) int {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				if r.URL.Path == "/panel/api/server/dropDepletedSessions" {
					counter.Add(1)
				}
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
			}))
			t.Cleanup(srv.Close)
			return srv.Listener.Addr().(*net.TCPAddr).Port
		}

		disabledPort := newReceiver("disabled-guid-0", &disabledCutoffs)
		activePort := newReceiver("active-guid", &activeCutoffs)

		// Seed 128 disabled nodes with older due rows ahead of the enabled node.
		var firstDisabledID int
		for i := range 128 {
			n := &model.Node{
				Name: fmt.Sprintf("disabled-%03d", i), Scheme: "http", Address: "127.0.0.1",
				Port: disabledPort, ApiToken: "tok", Enable: true, AllowPrivateAddress: true,
				Guid: fmt.Sprintf("disabled-guid-%d", i),
			}
			if err := db.Create(n).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(n).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				firstDisabledID = n.Id
				ib := &model.Inbound{
					UserId: 1, NodeID: &n.Id, Tag: "disabled-ib", Enable: true, Port: 41001,
					Protocol: model.VLESS, Settings: `{"clients":[]}`, StreamSettings: `{"network":"tcp"}`,
				}
				if err := db.Create(ib).Error; err != nil {
					t.Fatal(err)
				}
				cl := &model.ClientRecord{Email: disabledEmail, Enable: false, CreatedAt: 100}
				if err := db.Create(cl).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Model(cl).Update("enable", false).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientInbound{ClientId: cl.Id, InboundId: ib.Id}).Error; err != nil {
					t.Fatal(err)
				}
				if err := queueRemoteDepletion(db, map[int][]string{n.Id: {disabledEmail}}); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := db.Create(&model.NodePendingDepletion{
				NodeID: n.Id, Email: fmt.Sprintf("d-%d@example.test", i), Generation: "g", LastAttemptAt: 0,
			}).Error; err != nil {
				t.Fatal(err)
			}
		}

		activeNode, _ := seedModernDepletionFixture(t, db, activePort, "active-guid", false, activeEmail)
		const deletedNodeID = 999999
		if err := db.Create(&model.NodePendingDepletion{
			NodeID: deletedNodeID, Email: "orphan@example.test", Generation: "g-orphan", LastAttemptAt: 1,
		}).Error; err != nil {
			t.Fatal(err)
		}

		var disabledUpdates atomic.Int32
		const hook = "test:disabled_dep_updates"
		if err := db.Callback().Update().After("gorm:update").Register(hook, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "node_pending_depletions" {
				for _, v := range tx.Statement.Vars {
					if id, ok := v.(int); ok && id == firstDisabledID {
						disabledUpdates.Add(1)
					}
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(hook) })

		// Direct delivery on disabled node performs zero writes.
		if err := deliverRemoteDepletion(t.Context(), db, firstDisabledID, time.Now().UnixMilli()); err != nil {
			t.Fatalf("deliver on disabled node: %v", err)
		}
		if disabledUpdates.Load() != 0 || disabledCutoffs.Load() != 0 {
			t.Fatalf("disabled node wrote updates=%d cutoffs=%d, want 0", disabledUpdates.Load(), disabledCutoffs.Load())
		}

		// Dispatch must bypass all 128 disabled nodes, deliver activeNode, and reap deletedNodeID.
		dispatchRemoteDepletion()
		waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := WaitRemoteDepletionDispatch(waitCtx); err != nil {
			t.Fatalf("wait dispatch: %v", err)
		}
		if disabledUpdates.Load() != 0 || disabledCutoffs.Load() != 0 {
			t.Fatalf("dispatch touched disabled node: updates=%d cutoffs=%d", disabledUpdates.Load(), disabledCutoffs.Load())
		}
		if activeCutoffs.Load() != 1 {
			t.Fatalf("active node cutoffs = %d, want 1 (starved by disabled nodes)", activeCutoffs.Load())
		}
		var activeLeft, orphanLeft, disabledLeft int64
		_ = db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", activeNode.Id).Count(&activeLeft).Error
		_ = db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", deletedNodeID).Count(&orphanLeft).Error
		_ = db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", firstDisabledID).Count(&disabledLeft).Error
		if activeLeft != 0 || orphanLeft != 0 || disabledLeft != 1 {
			t.Fatalf("pending counts active=%d orphan=%d disabled=%d, want 0, 0, 1", activeLeft, orphanLeft, disabledLeft)
		}

		// Re-enabling the disabled node immediately delivers its retained cutoff.
		if err := db.Model(&model.Node{}).Where("id = ?", firstDisabledID).Update("enable", true).Error; err != nil {
			t.Fatal(err)
		}
		if err := deliverRemoteDepletion(t.Context(), db, firstDisabledID, time.Now().UnixMilli()); err != nil {
			t.Fatalf("deliver after re-enable: %v", err)
		}
		if disabledCutoffs.Load() != 1 {
			t.Fatalf("re-enabled node cutoffs = %d, want 1", disabledCutoffs.Load())
		}
		_ = db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", firstDisabledID).Count(&disabledLeft).Error
		if disabledLeft != 0 {
			t.Fatalf("re-enabled node pending = %d, want 0", disabledLeft)
		}
	})

	t.Run("timeout_applies_busy_cooldown", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_timeout_cooldown")
		const email = "timeout-client@example.test"
		const guid = "timeout-guid"

		release := make(chan struct{})
		var cutoffs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			if r.URL.Path == "/panel/api/server/dropDepletedSessions" {
				if cutoffs.Add(1) == 1 {
					select {
					case <-release:
					case <-r.Context().Done():
					}
					return
				}
			}
			fmt.Fprint(w, `{"success":true,"obj":[]}`)
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})
		port := srv.Listener.Addr().(*net.TCPAddr).Port
		node, _ := seedModernDepletionFixture(t, db, port, guid, false, email)

		shortCtx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		err := deliverRemoteDepletion(shortCtx, db, node.Id, time.Now().UnixMilli())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first delivery err = %v, want context.DeadlineExceeded", err)
		}
		t0 := time.Now()
		dueAt5s := t0.Add(depletionRetryInterval + 50*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt5s); err != nil {
			t.Fatalf("retry at +5s: %v", err)
		}
		if cutoffs.Load() != 1 {
			t.Fatalf("timed-out depletion retried early at +5s (cutoffs=%d, want 1)", cutoffs.Load())
		}
		dueAt15s := t0.Add(depletionBusyRetryInterval + 100*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt15s); err != nil {
			t.Fatalf("retry at +15s: %v", err)
		}
		if cutoffs.Load() != 2 {
			t.Fatalf("total cutoffs = %d, want 2", cutoffs.Load())
		}
		var pending int64
		if err := db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", node.Id).Count(&pending).Error; err != nil || pending != 0 {
			t.Fatalf("pending = %d (err=%v), want 0", pending, err)
		}
	})

	t.Run("drops_legacy_due_index_and_allows_postgres_hot_updates", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_hot_updates")
		if db.Migrator().HasIndex(&model.NodePendingDepletion{}, "idx_depletion_due") {
			t.Fatal("fresh schema unexpectedly created idx_depletion_due")
		}
		// Seed legacy idx_depletion_due and verify InitDB drops it on upgrade.
		if err := db.Exec("CREATE INDEX idx_depletion_due ON node_pending_depletions (last_attempt_at, node_id)").Error; err != nil {
			t.Fatal(err)
		}
		if !db.Migrator().HasIndex(&model.NodePendingDepletion{}, "idx_depletion_due") {
			t.Fatal("failed to seed legacy idx_depletion_due")
		}
		reopenPath := filepath.Join(t.TempDir(), "reopen.db")
		if db.Name() == database.DialectSQLite {
			reopenPath = filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")
		}
		if err := database.CloseDB(); err != nil {
			t.Fatal(err)
		}
		if err := database.InitDB(reopenPath); err != nil {
			t.Fatalf("reopen InitDB: %v", err)
		}
		db = database.GetDB()
		if db.Migrator().HasIndex(&model.NodePendingDepletion{}, "idx_depletion_due") {
			t.Fatal("InitDB did not drop legacy idx_depletion_due")
		}
		if db.Name() != database.DialectPostgres {
			return
		}
		// Verify last_attempt_at bumps take PostgreSQL HOT updates (no indexed column changes).
		const nodeID = 88
		rows := make([]model.NodePendingDepletion, 20)
		for i := range rows {
			rows[i] = model.NodePendingDepletion{
				NodeID:     nodeID,
				Email:      fmt.Sprintf("hot-%02d@example.test", i),
				Generation: fmt.Sprintf("gen-%02d", i),
			}
		}
		if err := db.Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		// PostgreSQL flushes pending stats from the current backend only.
		err := db.WithContext(t.Context()).Connection(func(conn *gorm.DB) error {
			const hotCount = "SELECT pg_stat_get_tuples_hot_updated(pg_catalog.to_regclass('node_pending_depletions'))"
			var beforeHot int64
			if err := conn.Raw(hotCount).Scan(&beforeHot).Error; err != nil {
				return err
			}
			for i := range 3 {
				if err := updateDepletionPage(conn, rows, int64(1000+i), false); err != nil {
					return fmt.Errorf("bump %d: %w", i, err)
				}
			}
			if err := conn.Exec("SELECT pg_stat_force_next_flush()").Error; err != nil {
				return err
			}
			var afterHot int64
			if err := conn.Raw(hotCount).Scan(&afterHot).Error; err != nil {
				return err
			}
			if delta := afterHot - beforeHot; delta < int64(len(rows)) {
				return fmt.Errorf("PostgreSQL HOT updates delta = %d, want >= %d", delta, len(rows))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
