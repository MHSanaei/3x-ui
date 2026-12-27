package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type heartbeatAccountingTestKey struct{}

func waitForHeartbeatCommitOrBlock(t *testing.T, ctx context.Context, db *gorm.DB, mergePID int, hbDone <-chan error) (committedFirst bool, hbPID int, hbErr error) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-hbDone:
			return true, 0, err
		case <-ctx.Done():
			t.Fatalf("heartbeat neither committed nor blocked on merge pid %d: %v", mergePID, ctx.Err())
			return false, 0, ctx.Err()
		case <-ticker.C:
			var waiter int
			err := db.WithContext(ctx).Raw(
				`SELECT pid FROM pg_stat_activity WHERE pid <> ? AND ? = ANY(pg_blocking_pids(pid)) ORDER BY pid LIMIT 1`,
				mergePID, mergePID,
			).Scan(&waiter).Error
			if err != nil {
				t.Fatal(err)
			}
			if waiter != 0 {
				return false, waiter, nil
			}
		}
	}
}

func TestNodeAccountingHeartbeatConflictPostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL repeatable-read row locks")
	}

	cases := []struct {
		name      string
		dirty     bool
		warmCache bool
		revision  string
		exhaust   bool
	}{
		{name: "structural_single", dirty: false, warmCache: false, revision: "rev-struct-2", exhaust: false},
		{name: "structural_exhaust", dirty: false, warmCache: false, revision: "rev-struct-2", exhaust: true},
		{name: "warm_cache_single", dirty: false, warmCache: true, revision: "rev-warm-1", exhaust: false},
		{name: "warm_cache_exhaust", dirty: false, warmCache: true, revision: "rev-warm-1", exhaust: true},
		{name: "clean_legacy", dirty: false, warmCache: false, revision: "", exhaust: false},
		{name: "fenced_compact", dirty: true, warmCache: false, revision: "rev-fenced-1", exhaust: false},
		{name: "fenced_legacy", dirty: true, warmCache: false, revision: "", exhaust: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-conflict.db"))
			startSerializedWriter(t)
			process := useOnlineTestProcess(t)

			// Seed an independent healthy peer to verify row locking stays per-node.
			healthyPeer := &model.Node{
				Id: 2, Name: "healthy-peer", Guid: "healthy-peer-guid", Enable: true,
				Status: "online", UptimeSecs: 200, InboundsAdoptedAt: 1,
			}
			seedNodeRow(t, db, healthyPeer)
			healthySampled, err := (&NodeService{}).GetById(healthyPeer.Id)
			if err != nil {
				t.Fatal(err)
			}

			if err := db.Model(node).Updates(map[string]any{
				"uptime_secs":    uint64(100),
				"last_heartbeat": time.Now().Unix() - 5,
			}).Error; err != nil {
				t.Fatal(err)
			}
			sampled, err := (&NodeService{}).GetById(node.Id)
			if err != nil {
				t.Fatal(err)
			}

			svc := &InboundService{}
			fence := &NodeConfigFence{}

			seedRev := tc.revision
			if tc.name == "structural_single" || tc.name == "structural_exhaust" {
				seedRev = "rev-struct-1"
			}
			seedRuns := 1
			if tc.warmCache {
				seedRuns = 2
			}
			for range seedRuns {
				if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, seedRev, 100, 100), nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.warmCache && svc.snapshotMerges[sampled.Id] == nil {
				t.Fatal("expected warm structural merge cache before test")
			}

			if tc.dirty {
				if err := db.Model(&model.Node{}).Where("id = ?", sampled.Id).Updates(map[string]any{
					"config_dirty":    true,
					"config_dirty_at": int64(42),
				}).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err = (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
			}

			snap := scheduledSharedSnapshot(inbounds, tc.revision, 150, 150)
			if !tc.dirty && !tc.warmCache && tc.revision != "" {
				snap.Inbounds[0].Remark = "structural-updated-remark"
				snap.Inbounds[0].Settings = `{"clients":[{"email":"scheduled@fixture","id":"11111111-1111-4111-8111-111111111111","enable":true},{"email":"added-during-merge@fixture","id":"22222222-2222-4222-8222-222222222222","enable":true}]}`
				snap.Inbounds[0].ClientStats = append(snap.Inbounds[0].ClientStats, xray.ClientTraffic{
					Email: "added-during-merge@fixture", Up: 25, Down: 35, Enable: true, Total: 500,
				})
			}

			stamp, err := fence.Capture(t.Context(), sampled)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			mergeCtx, diag := snapshotdiag.New(context.WithValue(ctx, heartbeatAccountingTestKey{}, true))

			var fullInboundReads atomic.Int32
			const warmCheckHook = "test:heartbeat_warm_cache_check"
			if err := db.Callback().Query().After("gorm:query").Register(warmCheckHook, func(tx *gorm.DB) {
				if tx.Statement.Context.Value(heartbeatAccountingTestKey{}) == nil {
					return
				}
				if tx.Statement.Table == "inbounds" && strings.Contains(tx.Statement.SQL.String(), "settings") {
					fullInboundReads.Add(1)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(warmCheckHook) })

			type attemptBarrier struct {
				pid     int
				release func()
			}
			reached := make(chan attemptBarrier, 4)
			var mu sync.Mutex
			var releases []func()
			releaseAll := func() {
				mu.Lock()
				list := append([]func(){}, releases...)
				mu.Unlock()
				for _, fn := range list {
					fn()
				}
			}

			attempts := 0
			const hookName = "test:heartbeat_accounting_barrier"
			if err := db.Callback().Create().Before("gorm:create").Register(hookName, func(tx *gorm.DB) {
				if tx.Statement.Table != "node_client_traffics" || tx.Statement.Context.Value(heartbeatAccountingTestKey{}) == nil {
					return
				}
				mu.Lock()
				attempts++
				cur := attempts
				shouldPause := cur == 1 || tc.exhaust
				if !shouldPause {
					mu.Unlock()
					return
				}
				rel := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(rel) })
				releases = append(releases, unblock)
				mu.Unlock()

				ev := nodeIPTestBackend(tx)
				if ev.Err != nil {
					tx.AddError(ev.Err)
					return
				}
				reached <- attemptBarrier{pid: ev.PID, release: unblock}
				select {
				case <-rel:
				case <-ctx.Done():
					tx.AddError(ctx.Err())
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Create().Remove(hookName) })

			published := 0
			mergeDone := make(chan error, 1)
			mergeExited := false
			go func() {
				_, mergeErr := svc.MergeScheduledNodeTraffic(mergeCtx, sampled, snap, svc.BeginNodeOnlinePoll(sampled.Id),
					time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) {
						published++
					})
				mergeDone <- mergeErr
			}()
			defer func() {
				releaseAll()
				if !mergeExited {
					<-mergeDone
				}
			}()

			var hbWorkers sync.WaitGroup
			var hbErrors []error
			var hbMu sync.Mutex
			defer hbWorkers.Wait()

			hbStep := uint64(0)
			var committedBeforeRelease, blockedOnMerge int
			var mergeErr error
			for {
				select {
				case mergeErr = <-mergeDone:
					mergeExited = true
					goto finished
				case b := <-reached:
					hbStep++
					uptime := sampled.UptimeSecs + hbStep*5
					hbDone := make(chan error, 1)
					hbWorkers.Add(1)
					go func(step uint64, up uint64) {
						defer hbWorkers.Done()
						err := (&NodeService{}).UpdateHeartbeat(sampled.Id, HeartbeatPatch{
							Status:        "online",
							Guid:          sampled.Guid,
							LastHeartbeat: time.Now().Unix() + int64(step),
							LatencyMs:     12 + int(step),
							CpuPct:        25.5 + float64(step),
							MemPct:        40.0 + float64(step),
							UptimeSecs:    up,
							Telemetry:     &model.NodeTelemetry{},
						})
						hbDone <- err
					}(hbStep, uptime)

					committedFirst, waiterPID, hbErr := waitForHeartbeatCommitOrBlock(t, ctx, db, b.pid, hbDone)
					if committedFirst {
						committedBeforeRelease++
						hbMu.Lock()
						hbErrors = append(hbErrors, hbErr)
						hbMu.Unlock()
					} else {
						blockedOnMerge++
						t.Logf("[%s] attempt %d: heartbeat backend pid=%d blocked on merge pid=%d", tc.name, hbStep, waiterPID, b.pid)
						hbWorkers.Add(1)
						go func() {
							defer hbWorkers.Done()
							err := <-hbDone
							hbMu.Lock()
							hbErrors = append(hbErrors, err)
							hbMu.Unlock()
						}()
					}

					// An independent peer's heartbeat must commit immediately while peer 1 holds its lock.
					indCtx, cancelInd := context.WithTimeout(ctx, 2*time.Second)
					updated, indErr := (&NodeService{}).UpdateHeartbeatForEnrollment(indCtx, healthySampled, HeartbeatPatch{
						Status:        "online",
						Guid:          healthySampled.Guid,
						LastHeartbeat: time.Now().Unix() + int64(hbStep),
						LatencyMs:     7,
						UptimeSecs:    healthySampled.UptimeSecs + hbStep*5,
					})
					cancelInd()
					if indErr != nil || !updated {
						b.release()
						t.Fatalf("independent peer heartbeat blocked or failed: updated=%t err=%v", updated, indErr)
					}

					b.release()
				case <-ctx.Done():
					t.Fatalf("timed out waiting for merge: %v", ctx.Err())
				}
			}
		finished:
			hbWorkers.Wait()
			for i, err := range hbErrors {
				if err != nil {
					t.Fatalf("heartbeat %d failed: %v", i+1, err)
				}
			}
			if mergeErr != nil {
				t.Fatalf("merge failed: conflicts=%d retries=%d attempts=%d err=%v",
					diag.AccountingConflicts, diag.AccountingRetries, attempts, mergeErr)
			}
			if diag.AccountingConflicts != 0 || diag.AccountingRetries != 0 || attempts != 1 {
				t.Fatalf("unexpected conflict/retry amplification: attempts=%d conflicts=%d retries=%d",
					attempts, diag.AccountingConflicts, diag.AccountingRetries)
			}
			if tc.name != "clean_legacy" && (blockedOnMerge != 1 || committedBeforeRelease != 0) {
				t.Fatalf("expected early row lock to block same-node heartbeat: blocked=%d committed_early=%d",
					blockedOnMerge, committedBeforeRelease)
			}
			if tc.warmCache && fullInboundReads.Load() != 0 {
				t.Fatalf("warm_cache path fell back to full inbound read: count=%d", fullInboundReads.Load())
			}

			gotTraffic := readTraffic(t, db, scheduledSharedEmail)
			var gotBaseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", sampled.Id, scheduledSharedEmail).Take(&gotBaseline).Error; err != nil {
				t.Fatal(err)
			}
			if gotTraffic.Up != 150 || gotTraffic.Down != 150 || gotBaseline.Up != 150 || gotBaseline.Down != 150 {
				t.Fatalf("inexact accounting: traffic=(%d,%d) baseline=(%d,%d)",
					gotTraffic.Up, gotTraffic.Down, gotBaseline.Up, gotBaseline.Down)
			}
			if !tc.dirty && !tc.warmCache && tc.revision != "" {
				var addedCount int64
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", "added-during-merge@fixture").Count(&addedCount).Error; err != nil || addedCount != 1 {
					t.Fatalf("structural client missing: count=%d err=%v", addedCount, err)
				}
				var ib0 model.Inbound
				if err := db.Take(&ib0, inbounds[0].Id).Error; err != nil || ib0.Remark != "structural-updated-remark" {
					t.Fatalf("structural inbound remark=%q err=%v", ib0.Remark, err)
				}
			}
			if published != 1 {
				t.Fatalf("expected 1 metric publication, got %d", published)
			}
			if obs := process.GetNodeOnlineObservations(time.Now())[sampled.Id]; obs.Status != "fresh" {
				t.Fatalf("expected fresh online observation, got %+v", obs)
			}
			var updatedNode model.Node
			if err := db.Take(&updatedNode, sampled.Id).Error; err != nil {
				t.Fatal(err)
			}
			if updatedNode.UptimeSecs != sampled.UptimeSecs+5 || updatedNode.LatencyMs != 13 {
				t.Fatalf("heartbeat telemetry lost: uptime=%d latency=%d", updatedNode.UptimeSecs, updatedNode.LatencyMs)
			}
			var updatedHealthy model.Node
			if err := db.Take(&updatedHealthy, healthyPeer.Id).Error; err != nil {
				t.Fatal(err)
			}
			if updatedHealthy.UptimeSecs != healthySampled.UptimeSecs+5 {
				t.Fatalf("independent peer heartbeat not persisted: %+v", updatedHealthy)
			}

			// Replay of unchanged snapshot must not double-count.
			if err := runScheduledAccounting(t, svc, fence, &updatedNode, snap, nil); err != nil {
				t.Fatal(err)
			}
			afterReplay := readTraffic(t, db, scheduledSharedEmail)
			if afterReplay.Up != 150 || afterReplay.Down != 150 {
				t.Fatalf("replay double-counted usage: %+v", afterReplay)
			}
		})
	}
}

func TestNodeAccountingEarlyWindowConflictAndAuthorityPostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL repeatable-read row locks")
	}

	t.Run("early_window_40001_structural_cheap_retry_and_fenced_fresh_poll", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			dirty    bool
			revision string
		}{
			{name: "structural", dirty: false, revision: "early-struct-1"},
			{name: "fenced_compact", dirty: true, revision: "early-fenced-1"},
			{name: "fenced_legacy", dirty: true, revision: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "early-window.db"))
				startSerializedWriter(t)
				if err := db.Model(node).Update("uptime_secs", uint64(100)).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err := (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
				svc, fence := &InboundService{}, &NodeConfigFence{}
				if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, tc.revision, 100, 100), nil); err != nil {
					t.Fatal(err)
				}
				if tc.dirty {
					if err := db.Model(node).Updates(map[string]any{"config_dirty": true, "config_dirty_at": int64(5)}).Error; err != nil {
						t.Fatal(err)
					}
					sampled, err = (&NodeService{}).GetById(node.Id)
					if err != nil {
						t.Fatal(err)
					}
				}
				stamp, err := fence.Capture(t.Context(), sampled)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
				if err != nil {
					t.Fatal(err)
				}

				// Inject a heartbeat between LockPostgresWriter (RR snapshot) and early loadLockedNodeScope.
				var injected atomic.Bool
				var baselineReadsBeforeFirstConflict atomic.Int32
				const cbQuery = "test:early_window_before_node_lock"
				if err := db.Callback().Query().Before("gorm:query").Register(cbQuery, func(tx *gorm.DB) {
					if tx.Statement.Context.Value(heartbeatAccountingTestKey{}) == nil {
						return
					}
					if tx.Statement.Table == "node_client_traffics" && !injected.Load() {
						baselineReadsBeforeFirstConflict.Add(1)
					}
					_, locking := tx.Statement.Clauses["FOR"]
					if tx.Statement.Table == "nodes" && locking && injected.CompareAndSwap(false, true) {
						if hbErr := (&NodeService{}).UpdateHeartbeat(sampled.Id, HeartbeatPatch{
							Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(),
							LatencyMs: 9, UptimeSecs: sampled.UptimeSecs + 5,
						}); hbErr != nil {
							tx.AddError(hbErr)
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Callback().Query().Remove(cbQuery) })

				snap := scheduledSharedSnapshot(inbounds, tc.revision, 140, 140)
				ctx, diag := snapshotdiag.New(context.WithValue(t.Context(), heartbeatAccountingTestKey{}, true))
				published := 0
				_, mergeErr := svc.MergeScheduledNodeTraffic(ctx, sampled, snap, svc.BeginNodeOnlinePoll(sampled.Id),
					time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ })
				if !injected.Load() {
					t.Fatal("did not intercept early FOR NO KEY UPDATE node lock")
				}
				if baselineReadsBeforeFirstConflict.Load() != 0 {
					t.Fatalf("reconciliation queried baselines before early node lock: %d", baselineReadsBeforeFirstConflict.Load())
				}
				if !tc.dirty {
					if mergeErr != nil || diag.AccountingConflicts != 1 || diag.AccountingRetries != 1 || published != 1 {
						t.Fatalf("structural early conflict did not recover in 1 cheap retry: conflicts=%d retries=%d published=%d err=%v",
							diag.AccountingConflicts, diag.AccountingRetries, published, mergeErr)
					}
					assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 140, 140, "structural early retry")
				} else {
					var pgErr *pgconn.PgError
					if !errors.As(mergeErr, &pgErr) || pgErr.Code != "40001" {
						t.Fatalf("expected raw 40001 on fenced early conflict, got %v", mergeErr)
					}
					if diag.AccountingConflicts != 0 || diag.AccountingRetries != 0 || published != 0 {
						t.Fatalf("fenced path must not retry or publish on early 40001: conflicts=%d retries=%d published=%d",
							diag.AccountingConflicts, diag.AccountingRetries, published)
					}
					assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "fenced early rollback")
					// Fresh acquisition after rollback applies exact usage once.
					freshNode, err := (&NodeService{}).GetById(node.Id)
					if err != nil {
						t.Fatal(err)
					}
					if err := runScheduledAccounting(t, svc, fence, freshNode, snap, func(*runtime.TrafficSnapshot) { published++ }); err != nil {
						t.Fatalf("fresh fenced acquisition failed: %v", err)
					}
					if published != 1 {
						t.Fatalf("expected 1 publication on fresh fenced poll, got %d", published)
					}
					assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 140, 140, "fenced fresh recovery")
				}
			})
		}
	})

	t.Run("authority_lost_between_capture_and_admission_uses_fenced_without_adoption", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "authority-lost.db"))
		startSerializedWriter(t)
		svc, fence := &InboundService{}, &NodeConfigFence{}
		if err := runScheduledAccounting(t, svc, fence, node, scheduledSharedSnapshot(inbounds, "rev-1", 100, 100), nil); err != nil {
			t.Fatal(err)
		}
		stamp, err := fence.Capture(t.Context(), node)
		if err != nil {
			t.Fatal(err)
		}
		move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		// Node becomes dirty after Capture before merge admission.
		if err := (&NodeService{}).MarkNodeDirty(node.Id); err != nil {
			t.Fatal(err)
		}
		snap := scheduledSharedSnapshot(inbounds, "rev-2", 160, 160)
		snap.Inbounds = append(snap.Inbounds, &model.Inbound{
			Id: 999, Tag: "unauthorized-new-inbound", Port: 19999, Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true,
		})
		ctx, diag := snapshotdiag.New(t.Context())
		if _, err := svc.MergeScheduledNodeTraffic(ctx, node, snap, svc.BeginNodeOnlinePoll(node.Id),
			time.Now(), move, stamp, true, nil); err != nil {
			t.Fatalf("expected verified usage-only fallback, got %v", err)
		}
		if !diag.AccountingFenced {
			t.Fatalf("expected fenced accounting when authority was lost at admission: %+v", diag)
		}
		assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 160, 160, "fenced usage after dirty")
		var count int64
		if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Count(&count).Error; err != nil || count != 2 {
			t.Fatalf("unauthorized inbound adopted after authority loss: count=%d err=%v", count, err)
		}
	})

	t.Run("legitimate_scope_and_authority_rejections", func(t *testing.T) {
		scenarios := []struct {
			name    string
			dirty   bool
			mutate  func(t *testing.T, db *gorm.DB, svc *InboundService, node *model.Node, inbounds []*model.Inbound)
			wantErr error
		}{
			{
				name: "changed_guid_structural",
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("guid", "replaced-guid").Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name:  "changed_guid_fenced",
				dirty: true,
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("guid", "replaced-guid").Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name: "uptime_regression_structural",
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("uptime_secs", uint64(50)).Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name:  "uptime_regression_fenced",
				dirty: true,
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("uptime_secs", uint64(50)).Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name: "disabled_node",
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := (&NodeService{}).SetEnable(node.Id, false); err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name:  "offline_node_fenced",
				dirty: true,
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("status", "offline").Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name: "deleted_and_reenrolled",
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("created_at", node.CreatedAt+1000).Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrIneligibleNodeSnapshot,
			},
			{
				name: "deleted_missing",
				mutate: func(t *testing.T, db *gorm.DB, _ *InboundService, node *model.Node, _ []*model.Inbound) {
					if err := db.Where("id = ?", node.Id).Delete(&model.Node{}).Error; err != nil {
						t.Fatal(err)
					}
				},
				wantErr: gorm.ErrRecordNotFound,
			},
			{
				name: "inbound_move_reserved",
				mutate: func(t *testing.T, db *gorm.DB, svc *InboundService, node *model.Node, inbounds []*model.Inbound) {
					dest := &model.Node{Id: 2, Name: "dest", Guid: "dest-guid", Enable: true, Status: "online"}
					seedNodeRow(t, db, dest)
					if _, err := svc.ReserveInboundMove(t.Context(), inboundmove.Plan{
						OperationID: uuid.NewString(), InboundID: inbounds[0].Id, SourceNodeID: node.Id, DestinationNodeID: dest.Id,
						SnapshotDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					}); err != nil {
						t.Fatal(err)
					}
				},
				wantErr: ErrStaleInboundMovePoll,
			},
		}

		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "reject.db"))
				startSerializedWriter(t)
				if err := db.Model(node).Updates(map[string]any{
					"uptime_secs": uint64(100), "config_dirty": sc.dirty,
				}).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err := (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
				svc, fence := &InboundService{}, &NodeConfigFence{}
				if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-1", 100, 100), nil); err != nil {
					t.Fatal(err)
				}
				stamp, err := fence.Capture(t.Context(), sampled)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
				if err != nil {
					t.Fatal(err)
				}
				sc.mutate(t, db, svc, sampled, inbounds)
				published := 0
				_, err = svc.MergeScheduledNodeTraffic(t.Context(), sampled, scheduledSharedSnapshot(inbounds, "rev-2", 180, 180),
					svc.BeginNodeOnlinePoll(sampled.Id), time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ })
				if !errors.Is(err, sc.wantErr) {
					t.Fatalf("error=%v, want %v", err, sc.wantErr)
				}
				if published != 0 {
					t.Fatalf("rejected merge published %d times", published)
				}
				assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "rejected scope unchanged")
			})
		}
	})

	t.Run("fenced_subscription_conflict_rolls_back_without_retry", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "fenced-sub-40001.db"))
		startSerializedWriter(t)
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{"config_dirty": true, "config_dirty_at": int64(3)}).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		svc, fence := &InboundService{}, &NodeConfigFence{}
		if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-1", 100, 100), nil); err != nil {
			t.Fatal(err)
		}
		subStamp := time.Now().UnixMilli() + 500
		injected := false
		const hook = "test:fenced_subscription_40001"
		if err := db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
			if injected || tx.Statement.Table != "node_client_traffics" || tx.Statement.Context.Value(heartbeatAccountingTestKey{}) == nil {
				return
			}
			injected = true
			if uErr := db.Exec("UPDATE client_traffics SET last_sub_fetch = ? WHERE email = ?", subStamp, scheduledSharedEmail).Error; uErr != nil {
				tx.AddError(uErr)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

		stamp, err := fence.Capture(t.Context(), sampled)
		if err != nil {
			t.Fatal(err)
		}
		move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
		if err != nil {
			t.Fatal(err)
		}
		published := 0
		_, err = svc.MergeScheduledNodeTraffic(context.WithValue(t.Context(), heartbeatAccountingTestKey{}, true),
			sampled, scheduledSharedSnapshot(inbounds, "rev-2", 170, 170), svc.BeginNodeOnlinePoll(sampled.Id),
			time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ })
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "40001" || published != 0 {
			t.Fatalf("expected fenced 40001 rollback without publication: published=%d err=%v", published, err)
		}
		got := readTraffic(t, db, scheduledSharedEmail)
		if got.Up != 100 || got.Down != 100 || got.LastSubFetch != subStamp {
			t.Fatalf("fenced rollback corrupted usage or timestamp: %+v", got)
		}
	})

	t.Run("client_recreated_fenced_rejects_stale_credentials_and_resets_excluded", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "fenced-recreate-reset.db"))
		startSerializedWriter(t)
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{"config_dirty": true, "config_dirty_at": int64(3)}).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		svc, fence := &InboundService{}, &NodeConfigFence{}
		if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-1", 100, 100), nil); err != nil {
			t.Fatal(err)
		}
		// Delete and recreate the client with new credentials (new incarnation): the record
		// and the master's inbound rows carry them, the node still reports the old ones.
		const recreatedUUID = "99999999-9999-4999-8999-999999999999"
		setCredentials := func(uuid string) {
			t.Helper()
			if err := db.Model(&model.ClientRecord{}).Where("email = ?", scheduledSharedEmail).Update("uuid", uuid).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).
				Update("settings", strings.ReplaceAll(scheduledSharedSettings, scheduledSharedUUID, uuid)).Error; err != nil {
				t.Fatal(err)
			}
		}
		setCredentials(recreatedUUID)
		if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-2", 250, 250), nil); err != nil {
			t.Fatal(err)
		}
		assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "recreated client rejected stale credential usage")

		// Restore matching credentials, then test reset epoch + pending reset fences.
		setCredentials(scheduledSharedUUID)
		stamp, err := fence.Capture(t.Context(), sampled)
		if err != nil {
			t.Fatal(err)
		}
		move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
		if err != nil {
			t.Fatal(err)
		}
		// Advance reset epoch after Capture: merge must reject as stale.
		stamp.reset.epoch.Add(1)
		published := 0
		_, err = svc.MergeScheduledNodeTraffic(t.Context(), sampled, scheduledSharedSnapshot(inbounds, "rev-3", 300, 300),
			svc.BeginNodeOnlinePoll(sampled.Id), time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ })
		if !errors.Is(err, ErrStaleNodeAccountingSnapshot) || published != 0 {
			t.Fatalf("reset epoch mismatch: published=%d err=%v", published, err)
		}
		assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "stale reset epoch unchanged")

		// Pending reset row excludes the resetting client from fenced usage accounting.
		if err := db.Create(&model.NodePendingReset{NodeId: sampled.Id, Email: scheduledSharedEmail}).Error; err != nil {
			t.Fatal(err)
		}
		if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-4", 350, 350), nil); err != nil {
			t.Fatal(err)
		}
		assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "pending reset excluded from fenced usage")
	})

	t.Run("database_restoration_and_cancellation_reject_without_publication", func(t *testing.T) {
		for _, dirty := range []bool{false, true} {
			t.Run(fmt.Sprintf("dirty_%t", dirty), func(t *testing.T) {
				db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "restore-cancel.db"))
				startSerializedWriter(t)
				if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("config_dirty", dirty).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err := (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
				svc, fence := &InboundService{}, &NodeConfigFence{}
				if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-1", 100, 100), nil); err != nil {
					t.Fatal(err)
				}
				stamp, err := fence.Capture(t.Context(), sampled)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
				if err != nil {
					t.Fatal(err)
				}

				// Pause database work (simulating active restore) and verify zero node locks.
				if err := pauseDatabaseWork(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer resumeDatabaseWork()
				var nodeLocks atomic.Int32
				const hook = "test:restore_no_node_lock"
				if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Context.Value(heartbeatAccountingTestKey{}) != nil && tx.Statement.Table == "nodes" {
						if _, locking := tx.Statement.Clauses["FOR"]; locking {
							nodeLocks.Add(1)
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })
				published := 0
				_, err = svc.MergeScheduledNodeTraffic(context.WithValue(t.Context(), heartbeatAccountingTestKey{}, true),
					sampled, scheduledSharedSnapshot(inbounds, "rev-2", 200, 200), svc.BeginNodeOnlinePoll(sampled.Id),
					time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ })
				if !errors.Is(err, ErrDatabaseRestoring) || published != 0 || nodeLocks.Load() != 0 {
					t.Fatalf("restore rejection failed: err=%v published=%d nodeLocks=%d", err, published, nodeLocks.Load())
				}
				resumeDatabaseWork()

				// Canceled context must roll back without partial commits or publication.
				cancelCtx, cancel := context.WithCancel(t.Context())
				cancel()
				_, err = svc.MergeScheduledNodeTraffic(cancelCtx, sampled, scheduledSharedSnapshot(inbounds, "rev-3", 220, 220),
					svc.BeginNodeOnlinePoll(sampled.Id), time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ })
				if !errors.Is(err, context.Canceled) || published != 0 {
					t.Fatalf("canceled merge: err=%v published=%d", err, published)
				}
				assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "restore/cancel preserved usage")
			})
		}
	})
}

func TestNodeAccountingLockOrderAndMaintenancePostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row and advisory locks")
	}

	t.Run("flat_ip_reporter_vs_early_lock_detach_no_deadlock", func(t *testing.T) {
		for _, order := range []string{"merge_first", "ip_first"} {
			t.Run(order, func(t *testing.T) {
				db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "lock-ip.db"))
				startSerializedWriter(t)
				// Seed keepEmail (existing IP row) and attachedMissingEmail (still attached, no IP row).
				const keepEmail = "keep-ip-lock@fixture"
				const keepUUID = "33333333-3333-4333-8333-333333333333"
				const attachedMissingEmail = "attached-missing-ip@fixture"
				const attachedMissingUUID = "44444444-4444-4444-8444-444444444444"
				for _, extra := range []struct {
					email, uuid string
					seedIP      bool
				}{
					{keepEmail, keepUUID, true},
					{attachedMissingEmail, attachedMissingUUID, false},
				} {
					rec := model.ClientRecord{Email: extra.email, UUID: extra.uuid, Enable: true}
					if err := db.Create(&rec).Error; err != nil {
						t.Fatal(err)
					}
					if err := db.Create(&model.ClientInbound{InboundId: inbounds[0].Id, ClientId: rec.Id}).Error; err != nil {
						t.Fatal(err)
					}
					if err := db.Create(&xray.ClientTraffic{InboundId: inbounds[0].Id, Email: extra.email, Enable: true, Up: 10, Down: 10}).Error; err != nil {
						t.Fatal(err)
					}
					if extra.seedIP {
						if err := db.Create(&model.InboundClientIps{
							ClientEmail: extra.email,
							Ips:         marshalIps(t, model.ClientIpEntry{IP: "192.0.2.1", Timestamp: time.Now().Unix() - 10}),
						}).Error; err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("uptime_secs", uint64(100)).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err := (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
				svc, fence := &InboundService{}, &NodeConfigFence{}
				stamp, err := fence.Capture(t.Context(), sampled)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
				if err != nil {
					t.Fatal(err)
				}

				// Snapshot detaches scheduledSharedEmail while keeping keepEmail and attachedMissingEmail.
				keepSettings := fmt.Sprintf(`{"clients":[{"email":%q,"id":%q,"enable":true},{"email":%q,"id":%q,"enable":true}]}`,
					keepEmail, keepUUID, attachedMissingEmail, attachedMissingUUID)
				snap := scheduledSharedSnapshot(inbounds, "detach-rev", 100, 100)
				snap.Inbounds[0].Settings = keepSettings
				snap.Inbounds[0].ClientStats = []xray.ClientTraffic{
					{Email: keepEmail, Up: 20, Down: 20, Enable: true},
					{Email: attachedMissingEmail, Up: 20, Down: 20, Enable: true},
				}
				snap.Inbounds[1].Settings = keepSettings
				snap.Inbounds[1].ClientStats = []xray.ClientTraffic{
					{Email: keepEmail, Up: 20, Down: 20, Enable: true},
					{Email: attachedMissingEmail, Up: 20, Down: 20, Enable: true},
				}

				nowSec := time.Now().Unix()
				freshIP := marshalIps(t, model.ClientIpEntry{IP: "192.0.2.99", Timestamp: nowSec})
				ipRows := []model.InboundClientIps{
					{ClientEmail: keepEmail, Ips: freshIP},
					{ClientEmail: attachedMissingEmail, Ips: freshIP},
					{ClientEmail: scheduledSharedEmail, Ips: freshIP},
				}

				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				mergeCtx := context.WithValue(ctx, heartbeatAccountingTestKey{}, true)
				ipCtx := context.WithValue(ctx, nodeIPLockReportKey{}, true)

				paused := make(chan nodeIPLockEvent, 1)
				resume := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(resume) })
				var pauseOnce sync.Once

				const hook = "test:lock_order_merge_vs_flat_ip"
				if order == "merge_first" {
					// Pause merge after early nodes lock and before DELETE FROM client_inbounds.
					if err := db.Callback().Delete().Before("gorm:delete").Register(hook, func(tx *gorm.DB) {
						if tx.Statement.Context.Value(heartbeatAccountingTestKey{}) != nil && tx.Statement.Table == "client_inbounds" {
							pauseOnce.Do(func() {
								paused <- nodeIPTestBackend(tx)
								select {
								case <-resume:
								case <-ctx.Done():
									tx.AddError(ctx.Err())
								}
							})
						}
					}); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = db.Callback().Delete().Remove(hook) })
				} else {
					// Pause IP report after flatNodeIPBindings locks nodes, clients, links and stages missing row.
					if err := db.Callback().Create().After("gorm:create").Register(hook, func(tx *gorm.DB) {
						if tx.Statement.Context.Value(nodeIPLockReportKey{}) != nil && tx.Statement.Table == "inbound_client_ips" {
							pauseOnce.Do(func() {
								paused <- nodeIPTestBackend(tx)
								select {
								case <-resume:
								case <-ctx.Done():
									tx.AddError(ctx.Err())
								}
							})
						}
					}); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })
				}

				mergeDone := make(chan error, 1)
				ipDone := make(chan error, 1)
				var mergeErr, ipErr error
				var wg sync.WaitGroup
				defer func() {
					unblock()
					wg.Wait()
				}()

				startMerge := func() {
					wg.Go(func() {
						_, mergeErr = svc.MergeScheduledNodeTraffic(mergeCtx, sampled, snap, svc.BeginNodeOnlinePoll(sampled.Id),
							time.Now(), move, stamp, false, nil)
						mergeDone <- mergeErr
					})
				}
				startIP := func() {
					wg.Go(func() {
						ipErr = svc.MergePolledNodeClientIps(ipCtx, sampled, ipRows)
						ipDone <- ipErr
					})
				}

				if order == "merge_first" {
					startMerge()
					ev := waitNodeIPTestValue(t, ctx, paused, "merge reached client_inbounds delete holding node lock")
					if ev.Err != nil {
						t.Fatal(ev.Err)
					}
					startIP()
					committedFirst, waiterPID, earlyErr := waitForHeartbeatCommitOrBlock(t, ctx, db, ev.PID, ipDone)
					if committedFirst || waiterPID == 0 {
						t.Fatalf("[%s] expected IP reporter to wait on merge pid=%d: committedFirst=%t err=%v", order, ev.PID, committedFirst, earlyErr)
					}
					unblock()
				} else {
					startIP()
					ev := waitNodeIPTestValue(t, ctx, paused, "IP report locked nodes, clients, links and staged missing row")
					if ev.Err != nil {
						t.Fatal(ev.Err)
					}
					startMerge()
					committedFirst, waiterPID, earlyErr := waitForHeartbeatCommitOrBlock(t, ctx, db, ev.PID, mergeDone)
					if committedFirst || waiterPID == 0 {
						t.Fatalf("[%s] expected merge to wait on IP reporter pid=%d: committedFirst=%t err=%v", order, ev.PID, committedFirst, earlyErr)
					}
					unblock()
				}

				wg.Wait()
				for label, err := range map[string]error{"merge": mergeErr, "ip": ipErr} {
					var pgErr *pgconn.PgError
					if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
						t.Fatalf("%s hit PostgreSQL deadlock 40P01: %s", label, pgErr.Detail)
					}
					if err != nil {
						t.Fatalf("%s failed: %v", label, err)
					}
				}

				// Existing surviving IP row must keep both the prior and newly merged entries.
				keepGot, keepExists := readClientIps(t, keepEmail)
				if !keepExists || keepGot["192.0.2.1"] == 0 || keepGot["192.0.2.99"] == 0 {
					t.Fatalf("[%s] surviving IP union corrupted: exists=%t got=%v", order, keepExists, keepGot)
				}
				if order == "merge_first" {
					// Under early node lock, missing rows were omitted without resurrecting detached client.
					if got, exists := readClientIps(t, scheduledSharedEmail); exists {
						t.Fatalf("[merge_first] detached client IP resurrected: %v", got)
					}
					if got, exists := readClientIps(t, attachedMissingEmail); exists {
						t.Fatalf("[merge_first] expected contended missing row omission before recovery: %v", got)
					}
					// Next uncontended IP report must recover the still-attached missing row and keep detached excluded.
					if err := svc.MergePolledNodeClientIps(ctx, sampled, ipRows); err != nil {
						t.Fatalf("[merge_first] recovery IP report failed: %v", err)
					}
					if got, exists := readClientIps(t, attachedMissingEmail); !exists || got["192.0.2.99"] == 0 {
						t.Fatalf("[merge_first] still-attached missing IP did not recover: exists=%t got=%v", exists, got)
					}
					if got, exists := readClientIps(t, scheduledSharedEmail); exists {
						t.Fatalf("[merge_first] detached client IP resurrected on recovery report: %v", got)
					}
				} else {
					// In ip_first, IP report committed before detach; subsequent report must keep surviving rows valid.
					if got, exists := readClientIps(t, attachedMissingEmail); !exists || got["192.0.2.99"] == 0 {
						t.Fatalf("[ip_first] still-attached missing IP was not persisted: exists=%t got=%v", exists, got)
					}
				}
			})
		}
	})

	t.Run("sub_sort_index_node_edit_attribution_and_down_notified_no_deadlock", func(t *testing.T) {
		for _, dirty := range []bool{false, true} {
			t.Run(fmt.Sprintf("dirty_%t", dirty), func(t *testing.T) {
				db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "lock-writers.db"))
				startSerializedWriter(t)
				if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{
					"uptime_secs": uint64(100), "config_dirty": dirty,
					"scheme": "http", "address": "127.0.0.1", "port": 2053,
					"base_path": "/", "api_token": "token", "allow_private_address": true,
				}).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err := (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
				svc, fence := &InboundService{}, &NodeConfigFence{}
				if err := runScheduledAccounting(t, svc, fence, sampled, scheduledSharedSnapshot(inbounds, "rev-1", 100, 100), nil); err != nil {
					t.Fatal(err)
				}
				stamp, err := fence.Capture(t.Context(), sampled)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
				if err != nil {
					t.Fatal(err)
				}

				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				paused := make(chan nodeIPLockEvent, 1)
				resume := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(resume) })
				var once sync.Once
				const hook = "test:lock_order_concurrent_writers"
				if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Table == "node_client_traffics" && tx.Statement.Context.Value(heartbeatAccountingTestKey{}) != nil {
						once.Do(func() {
							paused <- nodeIPTestBackend(tx)
							select {
							case <-resume:
							case <-ctx.Done():
								tx.AddError(ctx.Err())
							}
						})
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })

				var wg sync.WaitGroup
				mergeErrCh := make(chan error, 1)
				sortErrCh := make(chan error, 1)
				editErrCh := make(chan error, 1)
				attrErrCh := make(chan error, 1)
				downErrCh := make(chan error, 1)
				defer func() {
					unblock()
					wg.Wait()
				}()

				wg.Go(func() {
					_, err := svc.MergeScheduledNodeTraffic(context.WithValue(ctx, heartbeatAccountingTestKey{}, true),
						sampled, scheduledSharedSnapshot(inbounds, "rev-2", 140, 140), svc.BeginNodeOnlinePoll(sampled.Id),
						time.Now(), move, stamp, false, nil)
					mergeErrCh <- err
				})
				ev := waitNodeIPTestValue(t, ctx, paused, "merge holding node lock")
				if ev.Err != nil {
					t.Fatal(ev.Err)
				}

				// Launch all competing writers while the merge holds the early node row lock.
				wg.Go(func() { sortErrCh <- svc.SetInboundSubSortIndex(inbounds[0].Id, 7) })
				wg.Go(func() {
					edited := *sampled
					edited.Remark = "edited-during-merge"
					editErrCh <- (&NodeService{}).Update(sampled.Id, &edited)
				})
				wg.Go(func() {
					attrErrCh <- svc.MergePolledClientIpsByGuid(ctx, sampled, map[string]map[string][]model.ClientIpEntry{
						sampled.Guid: {scheduledSharedEmail: {{IP: "192.0.2.5", Timestamp: time.Now().Unix()}}},
					})
				})
				wg.Go(func() {
					_, err := (&NodeService{}).SetDownNotified(ctx, sampled, true)
					downErrCh <- err
				})

				// Confirm PostgreSQL backends wait cleanly on merge's node lock without deadlocking.
				waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
				for {
					var waiters int
					qErr := db.WithContext(waitCtx).Raw(
						`SELECT count(*) FROM pg_stat_activity WHERE pid <> ? AND ? = ANY(pg_blocking_pids(pid))`,
						ev.PID, ev.PID,
					).Scan(&waiters).Error
					if qErr != nil {
						if errors.Is(qErr, context.DeadlineExceeded) {
							break
						}
						cancelWait()
						t.Fatal(qErr)
					}
					if waiters >= 2 {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				cancelWait()
				unblock()
				wg.Wait()

				for name, err := range map[string]error{
					"merge": <-mergeErrCh, "subSortIndex": <-sortErrCh,
					"nodeEdit": <-editErrCh, "ipAttribution": <-attrErrCh, "downNotified": <-downErrCh,
				} {
					var pgErr *pgconn.PgError
					if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
						t.Fatalf("%s deadlocked (40P01): %s", name, pgErr.Detail)
					}
					if err != nil {
						t.Fatalf("%s failed: %v", name, err)
					}
				}
				assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 140, 140, "merge committed cleanly before concurrent edits")
			})
		}
	})

	t.Run("exclusive_maintenance_rejects_before_node_row_lock", func(t *testing.T) {
		for _, dirty := range []bool{false, true} {
			t.Run(fmt.Sprintf("dirty_%t", dirty), func(t *testing.T) {
				db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "maint.db"))
				if err := db.Model(node).Update("config_dirty", dirty).Error; err != nil {
					t.Fatal(err)
				}
				sampled, err := (&NodeService{}).GetById(node.Id)
				if err != nil {
					t.Fatal(err)
				}
				svc, fence := &InboundService{}, &NodeConfigFence{}
				stamp, err := fence.Capture(t.Context(), sampled)
				if err != nil {
					t.Fatal(err)
				}
				move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
				if err != nil {
					t.Fatal(err)
				}

				lease, err := database.AcquirePostgresMaintenance(t.Context(), config.GetDBDSN(), true)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lease.Close() }()

				var nodeLockQueries atomic.Int32
				const hook = "test:maint_no_node_lock"
				if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Context.Value(heartbeatAccountingTestKey{}) == nil {
						return
					}
					if _, locking := tx.Statement.Clauses["FOR"]; locking && tx.Statement.Table == "nodes" {
						nodeLockQueries.Add(1)
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

				_, err = svc.MergeScheduledNodeTraffic(context.WithValue(t.Context(), heartbeatAccountingTestKey{}, true),
					sampled, scheduledSharedSnapshot(inbounds, "maint-rev", 130, 130), svc.BeginNodeOnlinePoll(sampled.Id),
					time.Now(), move, stamp, false, nil)
				if !errors.Is(err, database.ErrMaintenanceBusy) {
					t.Fatalf("expected ErrMaintenanceBusy under exclusive maintenance, got %v", err)
				}
				if nodeLockQueries.Load() != 0 {
					t.Fatalf("acquired %d node row locks despite maintenance rejection", nodeLockQueries.Load())
				}
			})
		}
	})

	t.Run("one_connection_pool_never_deadlocks", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "one-conn.db"))
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { sqlDB.SetMaxOpenConns(10) })

		svc, fence := &InboundService{}, &NodeConfigFence{}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		// Structural + warm cache + fenced compact + fenced legacy all on 1 connection.
		for i, step := range []struct {
			dirty bool
			rev   string
			up    int64
		}{
			{false, "one-conn-1", 100},
			{false, "one-conn-1", 110},
			{false, "one-conn-1", 120},
			{true, "one-conn-1", 135},
			{true, "", 150},
		} {
			if err := db.WithContext(ctx).Model(node).Update("config_dirty", step.dirty).Error; err != nil {
				t.Fatal(err)
			}
			sampled, err := (&NodeService{}).GetById(node.Id)
			if err != nil {
				t.Fatal(err)
			}
			stamp, err := fence.Capture(ctx, sampled)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(ctx, sampled.Id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.MergeScheduledNodeTraffic(ctx, sampled, scheduledSharedSnapshot(inbounds, step.rev, step.up, step.up),
				svc.BeginNodeOnlinePoll(sampled.Id), time.Now(), move, stamp, false, nil); err != nil {
				t.Fatalf("step %d (dirty=%t rev=%q) failed on 1-conn pool: %v", i, step.dirty, step.rev, err)
			}
		}
		assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 150, 150, "1-conn pool exact accounting")
	})
}

func TestNodeHeartbeatEnrollmentCancelAndProgressPostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row locks")
	}

	t.Run("cancel_unblocks_waiting_heartbeat_immediately", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-cancel.db"))
		startSerializedWriter(t)
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		svc, fence := &InboundService{}, &NodeConfigFence{}
		stamp, err := fence.Capture(t.Context(), sampled)
		if err != nil {
			t.Fatal(err)
		}
		move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		paused := make(chan nodeIPLockEvent, 1)
		resume := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(resume) })
		var once sync.Once
		const hook = "test:hb_cancel_while_blocked"
		if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
			if tx.Statement.Table == "node_client_traffics" && tx.Statement.Context.Value(heartbeatAccountingTestKey{}) != nil {
				once.Do(func() {
					paused <- nodeIPTestBackend(tx)
					select {
					case <-resume:
					case <-ctx.Done():
						tx.AddError(ctx.Err())
					}
				})
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })

		mergeDone := make(chan struct{})
		var mergeErr error
		go func() {
			defer close(mergeDone)
			_, mergeErr = svc.MergeScheduledNodeTraffic(context.WithValue(ctx, heartbeatAccountingTestKey{}, true),
				sampled, scheduledSharedSnapshot(inbounds, "rev-cancel", 120, 120), svc.BeginNodeOnlinePoll(sampled.Id),
				time.Now(), move, stamp, false, nil)
		}()
		defer func() { unblock(); <-mergeDone }()

		ev := waitNodeIPTestValue(t, ctx, paused, "merge holding node lock")
		if ev.Err != nil {
			t.Fatal(ev.Err)
		}

		hbCtx, cancelHB := context.WithCancel(ctx)
		hbDone := make(chan error, 1)
		go func() {
			_, err := (&NodeService{}).UpdateHeartbeatForEnrollment(hbCtx, sampled, HeartbeatPatch{
				Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(), LatencyMs: 42, UptimeSecs: 999,
			})
			hbDone <- err
		}()

		committed, waiterPID, hbErr := waitForHeartbeatCommitOrBlock(t, ctx, db, ev.PID, hbDone)
		if committed || waiterPID == 0 {
			t.Fatalf("expected heartbeat to block on merge lock: committed=%t err=%v", committed, hbErr)
		}
		cancelHB()
		select {
		case err := <-hbDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on blocked heartbeat, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("canceled heartbeat stayed blocked on merge lock")
		}
		unblock()
		<-mergeDone
		if mergeErr != nil {
			t.Fatalf("merge failed after heartbeat cancel: %v", mergeErr)
		}
		var after model.Node
		if err := db.Take(&after, sampled.Id).Error; err != nil {
			t.Fatal(err)
		}
		if after.UptimeSecs == 999 {
			t.Fatalf("canceled heartbeat still mutated node row: %+v", after)
		}
	})

	t.Run("enrollment_change_prevents_stale_heartbeat_overwrite", func(t *testing.T) {
		db, node, _ := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-reenroll.db"))
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate endpoint change (replacement peer) after sampling.
		if err := db.Model(node).Update("address", "192.0.2.77").Error; err != nil {
			t.Fatal(err)
		}
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "offline", LastError: "stale-peer-error", LastHeartbeat: time.Now().Unix(),
		})
		if err != nil || updated {
			t.Fatalf("stale heartbeat overwrote changed enrollment: updated=%t err=%v", updated, err)
		}
		var after model.Node
		if err := db.Take(&after, sampled.Id).Error; err != nil {
			t.Fatal(err)
		}
		if after.Status != "online" || after.LastError != "" {
			t.Fatalf("replacement enrollment mutated by stale heartbeat: %+v", after)
		}
	})

	t.Run("guid_change_and_restart_invalidate_online_and_rearm", func(t *testing.T) {
		db, node, _ := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-restart.db"))
		process := useOnlineTestProcess(t)
		if err := db.Model(node).Update("uptime_secs", uint64(500)).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		poll := process.BeginNodeOnlinePoll(sampled.Id)
		poll.Publish(process, map[string][]string{sampled.Guid: {scheduledSharedEmail}}, nil, sampled.Guid, 1, time.Now(), "")
		if !slices.Equal(process.GetOnlineClients(), []string{scheduledSharedEmail}) {
			t.Fatal("failed to seed online observation")
		}
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(), UptimeSecs: 10,
		})
		if err != nil || !updated {
			t.Fatalf("restart heartbeat failed: updated=%t err=%v", updated, err)
		}
		if got := process.GetOnlineClients(); len(got) != 0 {
			t.Fatalf("uptime regression did not invalidate online polls: %v", got)
		}
	})

	t.Run("independent_healthy_peer_heartbeat_unblocked_during_peer_merge", func(t *testing.T) {
		db, peerA, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-independent.db"))
		startSerializedWriter(t)
		peerB := &model.Node{
			Id: 2, Name: "healthy-peer", Guid: "healthy-peer-guid", Enable: true, Status: "online",
			Scheme: "http", Address: "127.0.0.1", Port: 2054, BasePath: "/", ApiToken: "token", AllowPrivateAddress: true,
		}
		seedNodeRow(t, db, peerB)
		sampledA, err := (&NodeService{}).GetById(peerA.Id)
		if err != nil {
			t.Fatal(err)
		}
		sampledB, err := (&NodeService{}).GetById(peerB.Id)
		if err != nil {
			t.Fatal(err)
		}
		svc, fence := &InboundService{}, &NodeConfigFence{}
		stamp, err := fence.Capture(t.Context(), sampledA)
		if err != nil {
			t.Fatal(err)
		}
		move, err := ReadNodeMovePollStamp(t.Context(), sampledA.Id)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		paused := make(chan nodeIPLockEvent, 1)
		resume := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(resume) })
		var once sync.Once
		const hook = "test:hb_independent_peer"
		if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
			if tx.Statement.Table == "node_client_traffics" && tx.Statement.Context.Value(heartbeatAccountingTestKey{}) != nil {
				once.Do(func() {
					paused <- nodeIPTestBackend(tx)
					select {
					case <-resume:
					case <-ctx.Done():
						tx.AddError(ctx.Err())
					}
				})
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })

		mergeDone := make(chan struct{})
		var mergeErr error
		go func() {
			defer close(mergeDone)
			_, mergeErr = svc.MergeScheduledNodeTraffic(context.WithValue(ctx, heartbeatAccountingTestKey{}, true),
				sampledA, scheduledSharedSnapshot(inbounds, "rev-indep", 125, 125), svc.BeginNodeOnlinePoll(sampledA.Id),
				time.Now(), move, stamp, false, nil)
		}()
		defer func() { unblock(); <-mergeDone }()

		ev := waitNodeIPTestValue(t, ctx, paused, "peer A merge holding node lock")
		if ev.Err != nil {
			t.Fatal(ev.Err)
		}
		// Peer B's heartbeat must commit immediately while Peer A holds Peer A's node row lock.
		hbCtx, cancelHB := context.WithTimeout(ctx, 2*time.Second)
		defer cancelHB()
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(hbCtx, sampledB, HeartbeatPatch{
			Status: "online", Guid: sampledB.Guid, LastHeartbeat: time.Now().Unix(), LatencyMs: 11, UptimeSecs: 777,
		})
		if err != nil || !updated {
			t.Fatalf("independent peer heartbeat blocked or failed: updated=%t err=%v", updated, err)
		}
		var afterB model.Node
		if err := db.Take(&afterB, sampledB.Id).Error; err != nil {
			t.Fatal(err)
		}
		if afterB.UptimeSecs != 777 || afterB.LatencyMs != 11 {
			t.Fatalf("independent peer heartbeat did not persist: %+v", afterB)
		}
		unblock()
		<-mergeDone
		if mergeErr != nil {
			t.Fatalf("peer A merge failed: %v", mergeErr)
		}
	})

	t.Run("out_of_order_delayed_heartbeat_and_manual_probe_postgres", func(t *testing.T) {
		db, node, _ := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-order-pg.db"))
		process := useOnlineTestProcess(t)
		baseTS := time.Now().Unix()
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{
			"last_heartbeat": baseTS + 10, "uptime_secs": uint64(500), "latency_ms": 15,
			"scheme": "http", "address": "127.0.0.1", "port": 2053, "base_path": "/",
			"api_token": "token", "allow_private_address": true,
		}).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		poll := process.BeginNodeOnlinePoll(sampled.Id)
		poll.Publish(process, map[string][]string{sampled.Guid: {scheduledSharedEmail}}, nil, sampled.Guid, 1, time.Now(), "")

		// Delayed older scheduled and manual probes must be rejected atomically without side effects.
		for _, manual := range []bool{false, true} {
			patch := HeartbeatPatch{
				Status: "offline", Guid: "stale-guid", LastHeartbeat: baseTS + 5, UptimeSecs: 10, LastError: "delayed",
			}
			var updated bool
			if manual {
				updated, err = (&NodeService{}).UpdateHeartbeatForManualProbe(t.Context(), sampled, patch)
			} else {
				updated, err = (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, patch)
			}
			if err != nil || updated {
				t.Fatalf("manual=%t stale probe overwrote newer heartbeat: updated=%t err=%v", manual, updated, err)
			}
		}
		var row model.Node
		if err := db.Take(&row, sampled.Id).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != "online" || row.Guid != sampled.Guid || row.LastHeartbeat != baseTS+10 || row.UptimeSecs != 500 {
			t.Fatalf("stale probe corrupted node row: %+v", row)
		}
		if !slices.Equal(process.GetOnlineClients(), []string{scheduledSharedEmail}) {
			t.Fatalf("stale probe invalidated online polls: %v", process.GetOnlineClients())
		}

		// Newer observation with lower uptime is an actual reboot and must persist and invalidate.
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: baseTS + 15, UptimeSecs: 8, LatencyMs: 12,
		})
		if err != nil || !updated {
			t.Fatalf("actual reboot heartbeat rejected: updated=%t err=%v", updated, err)
		}
		if got := process.GetOnlineClients(); len(got) != 0 {
			t.Fatalf("actual reboot did not invalidate online polls: %v", got)
		}

		// Manual probe on an intentionally disabled node succeeds while binding matches, then fences edits.
		if err := (&NodeService{}).SetEnable(sampled.Id, false); err != nil {
			t.Fatal(err)
		}
		disabledSample, err := (&NodeService{}).GetById(sampled.Id)
		if err != nil {
			t.Fatal(err)
		}
		updated, err = (&NodeService{}).UpdateHeartbeatForManualProbe(t.Context(), disabledSample, HeartbeatPatch{
			Status: "online", Guid: disabledSample.Guid, LastHeartbeat: baseTS + 20, LatencyMs: 9, UptimeSecs: 13,
		})
		if err != nil || !updated {
			t.Fatalf("disabled node manual probe failed: updated=%t err=%v", updated, err)
		}
		if err := db.Model(&model.Node{}).Where("id = ?", sampled.Id).Update("address", "192.0.2.99").Error; err != nil {
			t.Fatal(err)
		}
		updated, err = (&NodeService{}).UpdateHeartbeatForManualProbe(t.Context(), disabledSample, HeartbeatPatch{
			Status: "offline", LastHeartbeat: baseTS + 25, LastError: "old-endpoint",
		})
		if err != nil || updated {
			t.Fatalf("stale manual probe overwrote edited disabled node: updated=%t err=%v", updated, err)
		}
	})
}
