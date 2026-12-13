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
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupDepletionConvergenceDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	if os.Getenv("XUI_DB_TYPE") == database.DialectPostgres {
		cleanup, err := testpg.IsolatePackage(name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		setupScaleDB(t)
	} else {
		setupConflictDB(t)
	}
	useTestRuntimeManager(t)
	return database.GetDB()
}

func openIsolatedMasterSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "master.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open master sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&model.Node{},
		&model.Inbound{},
		&model.ClientRecord{},
		&model.ClientInbound{},
		&model.NodePendingDepletion{},
		&model.InboundMoveJob{},
	); err != nil {
		t.Fatalf("migrate master sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("master sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func seedModernDepletionFixture(t *testing.T, db *gorm.DB, port int, guid string, dirty bool, emails ...string) (model.Node, *model.Inbound) {
	t.Helper()
	node := model.Node{
		Name: "modern-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
		Enable: true, Status: "online", AllowPrivateAddress: true, Guid: guid, ApiToken: "test",
		ConfigDirty: dirty, ConfigDirtyAt: time.Now().UnixMilli(),
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	clients := make([]model.Client, len(emails))
	for i, email := range emails {
		clients[i] = model.Client{
			Email:  email,
			Enable: false,
			ID:     fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
		}
	}
	ib := nodeInbound(t, node.Id, freeLoopbackPort(t), clients)
	if err := db.Model(&model.ClientRecord{}).Where("email IN ?", emails).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return queueRemoteDepletion(tx, map[int][]string{node.Id: emails})
	}); err != nil {
		t.Fatal(err)
	}
	return node, ib
}

// Reproduces #7547: modern peer with a pending depletion batch while client-disable
// delivery is delayed must not repeat expensive receiver AddTraffic/GetXrayConfig every 5s.
func TestModernRemoteDepletionDefersPendingDesiredStateAndResumesOnConvergence(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "receiver.db"))
	useTestRuntimeManager(t)

	receiverDB := database.GetDB()
	masterDB := openIsolatedMasterSQLite(t)

	const email = "depleted-modern@example.test"
	const receiverGUID = "modern-peer-guid"

	receiverClient := model.Client{Email: email, Enable: true, ID: "00000000-0000-4000-8000-000000000101"}
	receiverInbound := &model.Inbound{
		UserId:         1,
		Tag:            "peer-vless",
		Port:           freeLoopbackPort(t),
		Enable:         true,
		Protocol:       model.VLESS,
		Settings:       clientsSettings(t, []model.Client{receiverClient}),
		StreamSettings: `{"network":"tcp"}`,
	}
	if err := receiverDB.Create(receiverInbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, receiverInbound.Id, []model.Client{receiverClient}); err != nil {
		t.Fatal(err)
	}

	var cutoffRPCs, addTrafficCalls, getXrayConfigCalls, coreReplacements atomic.Int32
	var servedActive atomic.Bool
	servedActive.Store(true)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			fmt.Fprint(w, `{"success":true,"obj":[]}`)
		case "/panel/api/server/dropDepletedSessions":
			cutoffRPCs.Add(1)
			var body struct {
				Guid   string   `json:"guid"`
				Emails []string `json:"emails"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Guid != receiverGUID {
				http.Error(w, "bad cutoff request", http.StatusBadRequest)
				return
			}
			addTrafficCalls.Add(1)
			if _, _, err := (&InboundService{}).AddTraffic(nil, nil); err != nil {
				fmt.Fprintf(w, `{"success":false,"msg":%q}`, err.Error())
				return
			}
			getXrayConfigCalls.Add(1)
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				fmt.Fprintf(w, `{"success":false,"msg":%q}`, err.Error())
				return
			}
			active := xray.ClientEmails(cfg)
			pending := false
			for _, e := range body.Emails {
				if _, exists := active[e]; exists {
					pending = true
					break
				}
			}
			if pending {
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
					ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
				return
			}
			if servedActive.Swap(false) {
				coreReplacements.Add(1)
			}
			fmt.Fprint(w, `{"success":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(receiver.Close)

	port := receiver.Listener.Addr().(*net.TCPAddr).Port
	node := model.Node{
		Name: "modern-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
		Enable: true, AllowPrivateAddress: true, Guid: receiverGUID, ApiToken: "test",
		ConfigDirty: true, ConfigDirtyAt: time.Now().UnixMilli(),
	}
	if err := masterDB.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	masterClient := model.Client{Email: email, Enable: false, ID: receiverClient.ID}
	masterInbound := model.Inbound{
		UserId: 1, NodeID: &node.Id, Tag: "n1-peer-vless", Port: receiverInbound.Port,
		Enable: true, Protocol: model.VLESS, Settings: clientsSettings(t, []model.Client{masterClient}),
	}
	if err := masterDB.Create(&masterInbound).Error; err != nil {
		t.Fatal(err)
	}
	clientRec := model.ClientRecord{
		Email: email, Enable: false, UUID: receiverClient.ID, CreatedAt: 1000, UpdatedAt: 1000,
	}
	if err := masterDB.Create(&clientRec).Error; err != nil {
		t.Fatal(err)
	}
	if err := masterDB.Model(&clientRec).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := masterDB.Create(&model.ClientInbound{ClientId: clientRec.Id, InboundId: masterInbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := masterDB.Transaction(func(tx *gorm.DB) error {
		return queueRemoteDepletion(tx, map[int][]string{node.Id: {email}})
	}); err != nil {
		t.Fatal(err)
	}

	assertPending := func(want int64) {
		t.Helper()
		var got int64
		if err := masterDB.Model(&model.NodePendingDepletion{}).Count(&got).Error; err != nil || got != want {
			t.Fatalf("pending rows = %d, want %d (err=%v)", got, want, err)
		}
	}

	if err := deliverRemoteDepletion(t.Context(), masterDB, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionDesiredStatePending) {
		t.Fatalf("initial unconverged cutoff err = %v, want ErrDepletionDesiredStatePending", err)
	}
	t0 := time.Now()
	for tick := 1; tick <= 5; tick++ {
		simNow := t0.Add(time.Duration(tick)*depletionRetryInterval + 50*time.Millisecond)
		due := simNow.Add(-depletionRetryInterval).UnixMilli()
		if err := deliverRemoteDepletion(t.Context(), masterDB, node.Id, due); err != nil {
			t.Fatalf("tick %d deferred delivery returned unexpected err: %v", tick, err)
		}
	}

	t.Logf("unconverged 25s window: cutoff_rpcs=%d add_traffic=%d get_xray_config=%d core_replacements=%d",
		cutoffRPCs.Load(), addTrafficCalls.Load(), getXrayConfigCalls.Load(), coreReplacements.Load())

	assertPending(1)
	if got := coreReplacements.Load(); got != 0 {
		t.Fatalf("core replacements while client still active = %d, want 0", got)
	}
	if got := cutoffRPCs.Load(); got != 1 {
		t.Fatalf("cutoff RPCs during 25s unconverged window = %d, want 1", got)
	}
	if got := addTrafficCalls.Load(); got != 1 {
		t.Fatalf("receiver AddTraffic calls = %d, want 1", got)
	}
	if got := getXrayConfigCalls.Load(); got != 1 {
		t.Fatalf("receiver GetXrayConfig calls = %d, want 1", got)
	}

	disabledClient := receiverClient
	disabledClient.Enable = false
	receiverInbound.Settings = clientsSettings(t, []model.Client{disabledClient})
	if err := receiverDB.Model(receiverInbound).Update("settings", receiverInbound.Settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := receiverDB.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	dueAt30s := t0.Add(depletionPendingRetryInterval + 100*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
	if err := deliverRemoteDepletion(t.Context(), masterDB, node.Id, dueAt30s); err != nil {
		t.Fatalf("post-convergence cutoff failed: %v", err)
	}
	assertPending(0)
	if got := cutoffRPCs.Load(); got != 2 {
		t.Fatalf("total cutoff RPCs = %d, want 2", got)
	}
	if got := coreReplacements.Load(); got != 1 {
		t.Fatalf("core replacements after convergence = %d, want 1", got)
	}
}

func TestDepletionCutoffTurnDoesNotSuppressClientDelta(t *testing.T) {
	t.Run("committed_delta_waits_behind_cutoff_and_runs_after_release", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_turn_delta")

		const email = "turn-check@example.test"
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
			case "/panel/api/server/dropDepletedSessions":
				entered <- struct{}{}
				<-release
				fmt.Fprint(w, `{"success":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(receiver.Close)

		port := receiver.Listener.Addr().(*net.TCPAddr).Port
		node, ib := seedModernDepletionFixture(t, db, port, "turn-guid", true, email)
		if _, err := runtime.GetManager().RemoteFor(&node); err != nil {
			t.Fatal(err)
		}

		var deliverErr error
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			deliverErr = deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
		}()
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			<-joined
		})

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("cutoff did not reach receiver")
		}

		mutation := beginInboundClientMutation(ib.Id)
		t.Cleanup(mutation.close)
		if err := mutation.commit(ib, nodeClientDelta, func(*gorm.DB) error { return nil }); err != nil {
			t.Fatalf("commit client delta during cutoff: %v", err)
		}
		if mutation.turn == nil {
			t.Fatal("committed client delta turn was suppressed while depletion cutoff held the node turn")
		}
		select {
		case <-mutation.turn.ready:
			t.Fatal("client delta overtook the exclusive depletion cutoff turn")
		default:
		}

		close(release)
		<-joined
		if deliverErr != nil && !errors.Is(deliverErr, context.Canceled) {
			t.Fatalf("deliverRemoteDepletion: %v", deliverErr)
		}
		select {
		case <-mutation.turn.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("client delta was not woken after depletion cutoff released its turn")
		}
	})

	t.Run("full_reconcile_retains_delta_suppression_and_cutoff_cancel_releases_turn", func(t *testing.T) {
		nodeID := 9101
		reconcile := reserveNodeConfigTurn(nodeID, 0, nodeFullReconcile)
		t.Cleanup(reconcile.release)
		if suppressed := reserveNodeConfigTurn(nodeID, 11, nodeClientDelta); suppressed != nil {
			suppressed.release()
			t.Fatal("full reconcile failed to suppress subsequent client delta")
		}

		cutoff := reserveNodeConfigTurn(nodeID, 0, nodeDepletionCutoff)
		t.Cleanup(cutoff.release)
		// Wait on cutoff with a canceled/timed-out context, then release it.
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if cutoff.wait(cancelCtx) {
			t.Fatal("canceled cutoff wait returned ready")
		}
		timeoutCtx, stopTimeout := context.WithTimeout(t.Context(), time.Millisecond)
		defer stopTimeout()
		if cutoff.wait(timeoutCtx) {
			t.Fatal("timed-out cutoff wait returned ready")
		}
		cutoff.release()

		// Reconcile is still active, so client deltas remain suppressed until reconcile releases.
		if stillSuppressed := reserveNodeConfigTurn(nodeID, 11, nodeClientDelta); stillSuppressed != nil {
			stillSuppressed.release()
			t.Fatal("releasing a canceled cutoff cleared full reconcile suppression")
		}
		reconcile.release()

		// Now reserve cutoff alone, queue a delta behind it, cancel cutoff, and verify delta wakes.
		cutoff2 := reserveNodeConfigTurn(nodeID, 0, nodeDepletionCutoff)
		delta := reserveNodeConfigTurn(nodeID, 11, nodeClientDelta)
		if delta == nil {
			cutoff2.release()
			t.Fatal("client delta suppressed behind standalone cutoff")
		}
		t.Cleanup(delta.release)
		select {
		case <-delta.ready:
			cutoff2.release()
			t.Fatal("delta overtook standalone cutoff")
		default:
		}
		cutoff2.release()
		select {
		case <-delta.ready:
		case <-time.After(time.Second):
			t.Fatal("delta did not wake after cutoff release")
		}
	})
}

func TestModernRemoteDepletionConvergenceScenarios(t *testing.T) {
	t.Run("reconcile_clears_dirty_rearms_before_30s", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_reconcile_rearm")
		const email = "reconcile-rearm@example.test"
		const guid = "reconcile-rearm-guid"

		var converged atomic.Bool
		var cutoffs, updates atomic.Int32
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				fmt.Fprint(w, `{"success":true,"obj":[{"id":10,"tag":"peer-ib","port":20001,"protocol":"vless"}]}`)
			case "/panel/api/inbounds/add", "/panel/api/inbounds/update/10":
				updates.Add(1)
				converged.Store(true)
				fmt.Fprint(w, `{"success":true,"obj":{"id":10,"tag":"peer-ib"}}`)
			case "/panel/api/server/dropDepletedSessions":
				cutoffs.Add(1)
				if !converged.Load() {
					fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
						ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
					return
				}
				fmt.Fprint(w, `{"success":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(receiver.Close)

		port := receiver.Listener.Addr().(*net.TCPAddr).Port
		node, _ := seedModernDepletionFixture(t, db, port, guid, true, email)

		if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionDesiredStatePending) {
			t.Fatalf("first cutoff err = %v, want ErrDepletionDesiredStatePending", err)
		}
		t0 := time.Now()
		// Next 5s tick before reconcile must NOT send another cutoff RPC.
		dueAt5s := t0.Add(depletionRetryInterval + 50*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt5s); err != nil {
			t.Fatalf("deferred tick err = %v", err)
		}
		if cutoffs.Load() != 1 {
			t.Fatalf("cutoffs before reconcile = %d, want 1", cutoffs.Load())
		}

		// Re-arming must also catch anchors inside the final 5s window (last_attempt_at in (now-5s, now]).
		if err := db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", node.Id).
			Update("last_attempt_at", time.Now().Add(-2*time.Second).UnixMilli()).Error; err != nil {
			t.Fatal(err)
		}

		// Real ReconcileScheduledNode converges the node and clears ConfigDirty, re-arming deferred rows.
		cleared, _, err := (&InboundService{}).ReconcileScheduledNode(t.Context(), runtime.GetManager(), &node, &NodeConfigFence{})
		if err != nil || !cleared {
			t.Fatalf("ReconcileScheduledNode cleared=%t err=%v", cleared, err)
		}
		if updates.Load() == 0 {
			t.Fatal("reconcile did not push inbound")
		}

		// Immediately after reconcile (still long before 30s), normal 5s due window delivers the cutoff.
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt5s); err != nil {
			t.Fatalf("post-reconcile cutoff err = %v", err)
		}
		if cutoffs.Load() != 2 {
			t.Fatalf("cutoffs after reconcile = %d, want 2", cutoffs.Load())
		}
		var pending int64
		if err := db.Model(&model.NodePendingDepletion{}).Count(&pending).Error; err != nil || pending != 0 {
			t.Fatalf("pending = %d (err=%v), want 0", pending, err)
		}
	})

	t.Run("inbound_push_rearms_only_affected_inbound", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_inbound_rearm")
		const emailA = "ib-a@example.test"
		const emailB = "ib-b@example.test"
		const guid = "inbound-rearm-guid"

		var ibAConverged atomic.Bool
		var mu sync.Mutex
		var cutoffEmails [][]string
		var ibATag, ibBTag string

		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				fmt.Fprintf(w, `{"success":true,"obj":[{"id":11,"tag":%q,"port":20011,"protocol":"vless"},{"id":12,"tag":%q,"port":20012,"protocol":"vless"}]}`, ibATag, ibBTag)
			case "/panel/api/inbounds/update/11":
				ibAConverged.Store(true)
				fmt.Fprintf(w, `{"success":true,"obj":{"id":11,"tag":%q}}`, ibATag)
			case "/panel/api/inbounds/update/12":
				http.Error(w, "unrelated inbound failing", http.StatusInternalServerError)
			case "/panel/api/server/dropDepletedSessions":
				var body struct {
					Emails []string `json:"emails"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				cutoffEmails = append(cutoffEmails, slices.Clone(body.Emails))
				mu.Unlock()
				if slices.Contains(body.Emails, emailB) || !ibAConverged.Load() {
					fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
						ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
					return
				}
				fmt.Fprint(w, `{"success":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(receiver.Close)

		port := receiver.Listener.Addr().(*net.TCPAddr).Port
		node := model.Node{
			Name: "two-ib-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
			Enable: true, Status: "online", AllowPrivateAddress: true, Guid: guid, ApiToken: "test",
			ConfigDirty: true, ConfigDirtyAt: time.Now().UnixMilli(),
		}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		ibA := nodeInbound(t, node.Id, freeLoopbackPort(t), []model.Client{{Email: emailA, Enable: false, ID: "00000000-0000-4000-8000-000000000301"}})
		ibB := nodeInbound(t, node.Id, freeLoopbackPort(t), []model.Client{{Email: emailB, Enable: false, ID: "00000000-0000-4000-8000-000000000302"}})
		ibATag, ibBTag = ibA.Tag, ibB.Tag
		if err := db.Model(&model.ClientRecord{}).Where("email IN ?", []string{emailA, emailB}).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			return queueRemoteDepletion(tx, map[int][]string{node.Id: {emailA, emailB}})
		}); err != nil {
			t.Fatal(err)
		}

		// Both emails are initially unconverged and get deferred for 30s.
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionDesiredStatePending) {
			t.Fatalf("initial cutoff err = %v, want ErrDepletionDesiredStatePending", err)
		}
		t0 := time.Now()

		// Reconcile pushes ibA cleanly while ibB fails (so node stays ConfigDirty=true).
		rt, err := runtime.GetManager().RemoteFor(&node)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&InboundService{}).ReconcileNode(t.Context(), rt, &node); err == nil {
			t.Fatal("expected partial reconcile failure from failing ibB")
		}

		// Before 30s, only emailA (on converged ibA) is re-armed and settled; emailB stays deferred.
		dueAt5s := t0.Add(depletionRetryInterval + 50*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt5s); err != nil {
			t.Fatalf("re-armed ibA cutoff err = %v", err)
		}
		mu.Lock()
		gotBatches := slices.Clone(cutoffEmails)
		mu.Unlock()
		if len(gotBatches) != 2 || !slices.Equal(gotBatches[1], []string{emailA}) {
			t.Fatalf("cutoff batches = %v, want second batch [%s] only", gotBatches, emailA)
		}
		var remaining []model.NodePendingDepletion
		if err := db.Where("node_id = ?", node.Id).Find(&remaining).Error; err != nil || len(remaining) != 1 || remaining[0].Email != emailB {
			t.Fatalf("remaining pending rows = %+v (err=%v), want only %s", remaining, err, emailB)
		}
		var storedNode model.Node
		if err := db.First(&storedNode, node.Id).Error; err != nil || !storedNode.ConfigDirty {
			t.Fatalf("ConfigDirty = %t (err=%v), want true (cutoff ack must not clear dirty)", storedNode.ConfigDirty, err)
		}
	})

	t.Run("unrelated_dirty_does_not_starve_cutoff_and_preserves_dirty", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_unrelated_dirty")
		const email = "unrelated-dirty@example.test"
		const guid = "unrelated-dirty-guid"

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
		node, _ := seedModernDepletionFixture(t, db, port, guid, true, email)
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); err != nil {
			t.Fatalf("valid cutoff under unrelated dirty config failed: %v", err)
		}
		if cutoffs.Load() != 1 {
			t.Fatalf("cutoffs = %d, want 1", cutoffs.Load())
		}
		var pending int64
		if err := db.Model(&model.NodePendingDepletion{}).Count(&pending).Error; err != nil || pending != 0 {
			t.Fatalf("pending = %d (err=%v), want 0", pending, err)
		}
		var stored model.Node
		if err := db.First(&stored, node.Id).Error; err != nil || !stored.ConfigDirty {
			t.Fatalf("ConfigDirty = %t (err=%v), want true preserved", stored.ConfigDirty, err)
		}
	})

	t.Run("successful_client_delta_while_node_remains_dirty", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_delta_dirty")
		setRestartOnClientDisable(t, false)
		if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
			t.Fatal(err)
		}
		const email = "delta-dirty@example.test"
		const guid = "delta-dirty-guid"

		var updated, cutoffs atomic.Int32
		var ibTag string
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				fmt.Fprintf(w, `{"success":true,"obj":[{"id":21,"tag":%q,"port":20021,"protocol":"vless"}]}`, ibTag)
			case "/panel/api/inbounds/update/21":
				updated.Add(1)
				fmt.Fprintf(w, `{"success":true,"obj":{"id":21,"tag":%q}}`, ibTag)
			case "/panel/api/server/dropDepletedSessions":
				cutoffs.Add(1)
				if updated.Load() == 0 {
					fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
						ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
					return
				}
				fmt.Fprint(w, `{"success":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(receiver.Close)

		port := receiver.Listener.Addr().(*net.TCPAddr).Port
		node := model.Node{
			Name: "delta-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
			Enable: true, Status: "online", AllowPrivateAddress: true, Guid: guid, ApiToken: "test",
		}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		ib := nodeInbound(t, node.Id, freeLoopbackPort(t), []model.Client{{Email: email, Enable: true, ID: "00000000-0000-4000-8000-000000000311"}})
		ibTag = ib.Tag
		if err := db.Create(&xray.ClientTraffic{
			InboundId: ib.Id, Email: email, Enable: true, Up: 100, Total: 100,
		}).Error; err != nil {
			t.Fatal(err)
		}

		if _, disabled, err := (&InboundService{}).AddTraffic(nil, nil); err != nil || !disabled {
			t.Fatalf("AddTraffic disabled=%t err=%v", disabled, err)
		}
		waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := WaitRemoteDepletionDispatch(waitCtx); err != nil {
			t.Fatalf("WaitRemoteDepletionDispatch: %v", err)
		}
		if updated.Load() != 1 || cutoffs.Load() != 1 {
			t.Fatalf("updated=%d cutoffs=%d, want 1/1", updated.Load(), cutoffs.Load())
		}
		var pending int64
		if err := db.Model(&model.NodePendingDepletion{}).Count(&pending).Error; err != nil || pending != 0 {
			t.Fatalf("pending = %d (err=%v), want 0", pending, err)
		}
		var stored model.Node
		if err := db.First(&stored, node.Id).Error; err != nil || !stored.ConfigDirty {
			t.Fatalf("ConfigDirty = %t (err=%v), want true while delta succeeded", stored.ConfigDirty, err)
		}
	})
}

func TestModernRemoteDepletionRevalidatesDuringCapabilityDiscovery(t *testing.T) {
	scenarios := []struct {
		name           string
		wantCutoffs    int32
		wantPending    int64
		wantDeliverErr bool
		mutate         func(t *testing.T, db *gorm.DB, node *model.Node, ib *model.Inbound, email string)
	}{
		{
			name:           "config_dirty_revision_changed",
			wantCutoffs:    0,
			wantPending:    1,
			wantDeliverErr: true,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := (&NodeService{}).MarkNodeDirtyTx(db, node.Id); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "node_disabled",
			wantCutoffs:    0,
			wantPending:    1,
			wantDeliverErr: true,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := db.Model(node).Update("enable", false).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "node_deleted",
			wantCutoffs:    0,
			wantPending:    0,
			wantDeliverErr: false,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := db.Delete(node).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "guid_changed",
			wantCutoffs:    0,
			wantPending:    1,
			wantDeliverErr: true,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := db.Model(node).Update("guid", "replacement-guid").Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "token_rotated",
			wantCutoffs:    0,
			wantPending:    1,
			wantDeliverErr: true,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := db.Model(node).Update("api_token", "rotated-token").Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "endpoint_changed",
			wantCutoffs:    0,
			wantPending:    1,
			wantDeliverErr: true,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := db.Model(node).Update("port", node.Port+1).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "move_fence_started",
			wantCutoffs:    0,
			wantPending:    1,
			wantDeliverErr: false,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, ib *model.Inbound, _ string) {
				activeID := ib.Id
				job := &model.InboundMoveJob{
					OperationID:     "move-fence-during-probe",
					InboundID:       ib.Id,
					ActiveInboundID: &activeID,
					SourceNodeID:    node.Id,
					InboundTag:      ib.Tag,
					SnapshotDigest:  "move-digest",
					Phase:           inboundmove.Reserved,
				}
				if err := db.Create(job).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "client_renewed",
			wantCutoffs:    0,
			wantPending:    0,
			wantDeliverErr: false,
			mutate: func(t *testing.T, db *gorm.DB, _ *model.Node, _ *model.Inbound, email string) {
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", true).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "client_recreated",
			wantCutoffs:    0,
			wantPending:    0,
			wantDeliverErr: false,
			mutate: func(t *testing.T, db *gorm.DB, _ *model.Node, ib *model.Inbound, email string) {
				if err := db.Where("email = ?", email).Delete(&model.ClientRecord{}).Error; err != nil {
					t.Fatal(err)
				}
				recreated := model.Client{Email: email, Enable: false, ID: "00000000-0000-4000-8000-000000000999"}
				if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{recreated}); err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", false).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "ordinary_heartbeat_telemetry_allowed",
			wantCutoffs:    1,
			wantPending:    0,
			wantDeliverErr: false,
			mutate: func(t *testing.T, db *gorm.DB, node *model.Node, _ *model.Inbound, _ string) {
				if err := db.Model(node).Updates(map[string]any{
					"last_heartbeat": time.Now().Unix(),
					"uptime_secs":    999,
				}).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			db := setupDepletionConvergenceDB(t, "depletion_reval_"+sc.name)
			const email = "reval@example.test"
			const guid = "reval-guid"

			inCatalog := make(chan struct{}, 1)
			releaseCatalog := make(chan struct{})
			var cutoffs atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				switch r.URL.Path {
				case "/panel/api/inbounds/catalog":
					select {
					case inCatalog <- struct{}{}:
					default:
					}
					<-releaseCatalog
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
			node, ib := seedModernDepletionFixture(t, db, port, guid, true, email)

			var deliverErr error
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				deliverErr = deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
			}()
			t.Cleanup(func() {
				select {
				case <-releaseCatalog:
				default:
					close(releaseCatalog)
				}
				<-joined
			})

			select {
			case <-inCatalog:
			case <-time.After(5 * time.Second):
				t.Fatal("capability discovery did not reach catalog endpoint")
			}

			sc.mutate(t, db, &node, ib, email)
			close(releaseCatalog)
			<-joined

			if (deliverErr != nil) != sc.wantDeliverErr {
				t.Fatalf("deliverErr = %v, wantErr = %t", deliverErr, sc.wantDeliverErr)
			}
			if got := cutoffs.Load(); got != sc.wantCutoffs {
				t.Fatalf("cutoffs = %d, want %d", got, sc.wantCutoffs)
			}
			var pending int64
			if err := db.Model(&model.NodePendingDepletion{}).Count(&pending).Error; err != nil || pending != sc.wantPending {
				t.Fatalf("pending = %d, want %d (err=%v)", pending, sc.wantPending, err)
			}
		})
	}

	t.Run("database_reopened_during_discovery", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_reval_reopen")
		const email = "reval-reopen@example.test"
		const guid = "reval-reopen-guid"

		inCatalog := make(chan struct{}, 1)
		releaseCatalog := make(chan struct{})
		var cutoffs atomic.Int32
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				select {
				case inCatalog <- struct{}{}:
				default:
				}
				<-releaseCatalog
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
		node, _ := seedModernDepletionFixture(t, db, port, guid, true, email)

		var deliverErr error
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			deliverErr = deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
		}()
		t.Cleanup(func() {
			select {
			case <-releaseCatalog:
			default:
				close(releaseCatalog)
			}
			<-joined
		})

		select {
		case <-inCatalog:
		case <-time.After(5 * time.Second):
			t.Fatal("capability discovery did not reach catalog endpoint")
		}

		if err := database.CloseDB(); err != nil {
			t.Fatal(err)
		}
		if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = database.CloseDB() })

		close(releaseCatalog)
		<-joined
		if deliverErr == nil || cutoffs.Load() != 0 {
			t.Fatalf("deliverErr=%v cutoffs=%d, want error and 0 cutoffs after DB reopen", deliverErr, cutoffs.Load())
		}
		var pending int64
		if err := database.GetDB().Model(&model.NodePendingDepletion{}).Count(&pending).Error; err != nil || pending != 1 {
			t.Fatalf("pending = %d (err=%v), want 1 retained in reopened DB", pending, err)
		}
	})
}

func TestModernRemoteDepletionGenerationIsolation(t *testing.T) {
	for _, outcome := range []string{"pending", "ack"} {
		t.Run("new_generation_during_"+outcome, func(t *testing.T) {
			db := setupDepletionConvergenceDB(t, "depletion_gen_"+outcome)
			const email = "gen-race@example.test"
			const guid = "gen-race-guid"

			inCutoff := make(chan struct{}, 1)
			releaseCutoff := make(chan struct{})
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				switch r.URL.Path {
				case "/panel/api/inbounds/catalog":
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
				case "/panel/api/server/dropDepletedSessions":
					inCutoff <- struct{}{}
					<-releaseCutoff
					if outcome == "pending" {
						fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
							ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
						return
					}
					fmt.Fprint(w, `{"success":true}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(receiver.Close)

			port := receiver.Listener.Addr().(*net.TCPAddr).Port
			node, _ := seedModernDepletionFixture(t, db, port, guid, true, email)
			var gen1 model.NodePendingDepletion
			if err := db.First(&gen1).Error; err != nil {
				t.Fatal(err)
			}

			var deliverErr error
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				deliverErr = deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
			}()
			t.Cleanup(func() {
				select {
				case <-releaseCutoff:
				default:
					close(releaseCutoff)
				}
				<-joined
			})

			select {
			case <-inCutoff:
			case <-time.After(5 * time.Second):
				t.Fatal("cutoff did not reach receiver")
			}

			// Enqueue a newer generation for the same email while G1's RPC is in flight.
			if err := db.Transaction(func(tx *gorm.DB) error {
				return queueRemoteDepletion(tx, map[int][]string{node.Id: {email}})
			}); err != nil {
				t.Fatal(err)
			}
			var gen2 model.NodePendingDepletion
			if err := db.First(&gen2).Error; err != nil || gen2.Generation == gen1.Generation || gen2.LastAttemptAt != 0 {
				t.Fatalf("expected fresh generation G2 with LastAttemptAt=0, got %+v (err=%v)", gen2, err)
			}

			close(releaseCutoff)
			<-joined
			if outcome == "pending" && !errors.Is(deliverErr, runtime.ErrDepletionDesiredStatePending) {
				t.Fatalf("deliverErr = %v, want ErrDepletionDesiredStatePending", deliverErr)
			}
			if outcome == "ack" && deliverErr != nil {
				t.Fatalf("deliverErr = %v, want nil", deliverErr)
			}

			// G2 must survive intact with LastAttemptAt == 0 (never deleted or delayed by G1).
			var after model.NodePendingDepletion
			if err := db.First(&after).Error; err != nil {
				t.Fatalf("newer generation G2 was deleted by G1 settlement: %v", err)
			}
			if after.Generation != gen2.Generation || after.LastAttemptAt != 0 {
				t.Fatalf("G2 mutated by G1 %s response: got gen=%q last_attempt_at=%d, want gen=%q last_attempt_at=0",
					outcome, after.Generation, after.LastAttemptAt, gen2.Generation)
			}
		})
	}

	t.Run("multiple_pages_and_concurrent_generations", func(t *testing.T) {
		db := setupDepletionConvergenceDB(t, "depletion_multipage")
		const guid = "multipage-guid"
		const total = depletionDeliveryPage + 6

		var mu sync.Mutex
		var batches [][]string
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
			switch r.URL.Path {
			case "/panel/api/inbounds/catalog":
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
			case "/panel/api/server/dropDepletedSessions":
				var body struct {
					Emails []string `json:"emails"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				batches = append(batches, slices.Clone(body.Emails))
				call := len(batches)
				mu.Unlock()
				if call == 1 {
					fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
						ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
					return
				}
				fmt.Fprint(w, `{"success":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(receiver.Close)

		port := receiver.Listener.Addr().(*net.TCPAddr).Port
		emails := make([]string, total)
		for i := range total {
			emails[i] = fmt.Sprintf("page-%04d@example.test", i)
		}
		node, _ := seedModernDepletionFixture(t, db, port, guid, true, emails[:depletionDeliveryPage]...)
		// Enqueue page 2 emails as a second generation on the same node.
		page2Clients := make([]model.Client, len(emails)-depletionDeliveryPage)
		for i, email := range emails[depletionDeliveryPage:] {
			page2Clients[i] = model.Client{
				Email: email, Enable: false, ID: fmt.Sprintf("00000000-0000-4000-9000-%012d", i+1),
			}
		}
		_ = nodeInbound(t, node.Id, freeLoopbackPort(t), page2Clients)
		if err := db.Model(&model.ClientRecord{}).Where("email IN ?", emails[depletionDeliveryPage:]).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			return queueRemoteDepletion(tx, map[int][]string{node.Id: emails[depletionDeliveryPage:]})
		}); err != nil {
			t.Fatal(err)
		}

		// Page 1 (1024 rows) gets DEPLETION_DESIRED_STATE_PENDING -> deferred for 30s.
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionDesiredStatePending) {
			t.Fatalf("page 1 err = %v, want ErrDepletionDesiredStatePending", err)
		}
		t0 := time.Now()
		// Immediately on the next tick (before 30s), page 2's 6 rows are STILL due (LastAttemptAt == 0) and settle!
		dueAt5s := t0.Add(depletionRetryInterval + 50*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
		if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt5s); err != nil {
			t.Fatalf("page 2 err = %v", err)
		}
		mu.Lock()
		gotBatches := slices.Clone(batches)
		mu.Unlock()
		if len(gotBatches) != 2 || len(gotBatches[0]) != depletionDeliveryPage || len(gotBatches[1]) != 6 {
			t.Fatalf("batch sizes = [%d, ...] (count=%d), want [%d, 6]", len(gotBatches[0]), len(gotBatches), depletionDeliveryPage)
		}
		var remaining int64
		if err := db.Model(&model.NodePendingDepletion{}).Count(&remaining).Error; err != nil || remaining != depletionDeliveryPage {
			t.Fatalf("remaining = %d (err=%v), want %d (page 1 deferred, page 2 settled)", remaining, err, depletionDeliveryPage)
		}
	})

	for _, outcome := range []string{"ack", "pending"} {
		t.Run("database_reopen_during_cutoff_"+outcome, func(t *testing.T) {
			db := setupDepletionConvergenceDB(t, "depletion_reopen_"+outcome)
			const email = "reopen-cutoff@example.test"
			const guid = "reopen-guid"

			inCutoff := make(chan struct{}, 1)
			releaseCutoff := make(chan struct{})
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				switch r.URL.Path {
				case "/panel/api/inbounds/catalog":
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
				case "/panel/api/server/dropDepletedSessions":
					inCutoff <- struct{}{}
					<-releaseCutoff
					if outcome == "pending" {
						fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
							ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
						return
					}
					fmt.Fprint(w, `{"success":true}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(receiver.Close)

			port := receiver.Listener.Addr().(*net.TCPAddr).Port
			node, _ := seedModernDepletionFixture(t, db, port, guid, true, email)
			var deliverErr error
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				deliverErr = deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
			}()
			t.Cleanup(func() {
				select {
				case <-releaseCutoff:
				default:
					close(releaseCutoff)
				}
				<-joined
			})

			select {
			case <-inCutoff:
			case <-time.After(5 * time.Second):
				t.Fatal("cutoff did not reach receiver")
			}

			// Reopen the database while the RPC is in flight to bump ConnectionGeneration.
			if err := database.CloseDB(); err != nil {
				t.Fatal(err)
			}
			if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = database.CloseDB() })

			close(releaseCutoff)
			<-joined
			if deliverErr == nil {
				t.Fatal("expected error when database generation changed before settlement")
			}
			// Reopened DB still retains the pending row untouched by the stale settlement/deferral.
			var row model.NodePendingDepletion
			if err := database.GetDB().First(&row).Error; err != nil {
				t.Fatalf("stale settlement deleted row after DB reopen: %v", err)
			}
			if row.LastAttemptAt > time.Now().Add(time.Second).UnixMilli() {
				t.Fatalf("stale deferral wrote future anchor %d after DB reopen", row.LastAttemptAt)
			}
		})
	}
}

func TestModernRemoteDepletionErrorClassificationAndMixedVersion(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		hijackClose bool
		wantPending bool
		wantBusy    bool
	}{
		{
			name:        "ordinary_http_503_uses_5s_retry",
			status:      http.StatusServiceUnavailable,
			body:        "temporarily unavailable",
			wantPending: false,
		},
		{
			name:        "lost_acknowledgement_uses_5s_retry",
			hijackClose: true,
			wantPending: false,
		},
		{
			name:        "older_modern_receiver_without_code_uses_5s_retry",
			status:      http.StatusOK,
			body:        `{"success":false,"msg":"depletion cutoff is waiting for disabled credentials","obj":null}`,
			wantPending: false,
		},
		{
			name:        "unknown_code_never_acknowledged_and_uses_5s_retry",
			status:      http.StatusOK,
			body:        `{"success":false,"code":"SOMETHING_ELSE","msg":"pending"}`,
			wantPending: false,
		},
		{
			name:        "malformed_code_never_acknowledged_and_uses_5s_retry",
			status:      http.StatusOK,
			body:        `{"success":false,"code":"DEPLETION_DESIRED_STATE_PENDING_V2","msg":"pending"}`,
			wantPending: false,
		},
		{
			name:        "http_500_with_pending_code_not_classified_as_pending",
			status:      http.StatusInternalServerError,
			body:        fmt.Sprintf(`{"success":false,"code":%q}`, wirecodec.DepletionDesiredStatePendingCode),
			wantPending: false,
		},
		{
			name:        "classified_pending_uses_30s_retry",
			status:      http.StatusOK,
			body:        fmt.Sprintf(`{"success":false,"code":%q,"msg":"pending","obj":null}`, wirecodec.DepletionDesiredStatePendingCode),
			wantPending: true,
		},
		{
			name:     "classified_receiver_busy_uses_15s_retry",
			status:   http.StatusOK,
			body:     fmt.Sprintf(`{"success":false,"code":%q,"msg":"busy","obj":null}`, wirecodec.DepletionReceiverBusyCode),
			wantBusy: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDepletionConvergenceDB(t, "depletion_err_"+tc.name)
			const email = "err-class@example.test"
			const guid = "err-class-guid"

			var cutoffs, legacyRestarts atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				switch r.URL.Path {
				case "/panel/api/inbounds/catalog":
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
				case "/panel/api/server/restartXrayService":
					legacyRestarts.Add(1)
					fmt.Fprint(w, `{"success":true}`)
				case "/panel/api/server/dropDepletedSessions":
					hit := cutoffs.Add(1)
					if hit == 1 {
						if tc.hijackClose {
							conn, _, err := w.(http.Hijacker).Hijack()
							if err == nil {
								_ = conn.Close()
							}
							return
						}
						w.WriteHeader(tc.status)
						fmt.Fprint(w, tc.body)
						return
					}
					fmt.Fprint(w, `{"success":true}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(receiver.Close)

			port := receiver.Listener.Addr().(*net.TCPAddr).Port
			node, _ := seedModernDepletionFixture(t, db, port, guid, true, email)

			err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli())
			if err == nil {
				t.Fatal("first delivery must not acknowledge error response")
			}
			if got := errors.Is(err, runtime.ErrDepletionDesiredStatePending); got != tc.wantPending {
				t.Fatalf("Is(ErrDepletionDesiredStatePending) = %t, want %t (err=%v)", got, tc.wantPending, err)
			}
			if got := errors.Is(err, runtime.ErrDepletionReceiverBusy); got != tc.wantBusy {
				t.Fatalf("Is(ErrDepletionReceiverBusy) = %t, want %t (err=%v)", got, tc.wantBusy, err)
			}
			if legacyRestarts.Load() != 0 {
				t.Fatalf("failed modern cutoff fell back to legacy restart (%d calls)", legacyRestarts.Load())
			}

			t0 := time.Now()
			dueAt5s := t0.Add(depletionRetryInterval + 50*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
			if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt5s); err != nil {
				t.Fatalf("retry at +5s returned unexpected error: %v", err)
			}
			switch {
			case tc.wantPending:
				if cutoffs.Load() != 1 {
					t.Fatalf("classified pending retried early at +5s (cutoffs=%d, want 1)", cutoffs.Load())
				}
				dueAt30s := t0.Add(depletionPendingRetryInterval + 100*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
				if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt30s); err != nil {
					t.Fatalf("retry at +30s failed: %v", err)
				}
			case tc.wantBusy:
				if cutoffs.Load() != 1 {
					t.Fatalf("classified receiver busy retried early at +5s (cutoffs=%d, want 1)", cutoffs.Load())
				}
				dueAt15s := t0.Add(depletionBusyRetryInterval + 100*time.Millisecond).Add(-depletionRetryInterval).UnixMilli()
				if err := deliverRemoteDepletion(t.Context(), db, node.Id, dueAt15s); err != nil {
					t.Fatalf("retry at +15s failed: %v", err)
				}
			}
			if cutoffs.Load() != 2 {
				t.Fatalf("total cutoffs = %d, want 2", cutoffs.Load())
			}
			if legacyRestarts.Load() != 0 {
				t.Fatalf("unexpected legacy fallback (%d calls)", legacyRestarts.Load())
			}
			var pending int64
			if err := db.Model(&model.NodePendingDepletion{}).Count(&pending).Error; err != nil || pending != 0 {
				t.Fatalf("pending = %d (err=%v), want 0 after recovery", pending, err)
			}
		})
	}
}

func TestDepletionRearmBoundsAndZeroHotPathSQL(t *testing.T) {
	db := setupDepletionConvergenceDB(t, "depletion_rearm_bounds")
	const (
		emailPending = "pending-future@example.test"
		emailOrdFail = "ordinary-fail@example.test"
		emailBusy    = "busy-peer@example.test"
		guid         = "rearm-bounds-guid"
	)

	var mode atomic.Int32 // 0=pending, 1=busy, 2=ok
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			fmt.Fprint(w, `{"success":true,"obj":[]}`)
		case "/panel/api/server/dropDepletedSessions":
			switch mode.Load() {
			case 0:
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
					ErrDepletionDesiredStatePending.Error(), wirecodec.DepletionDesiredStatePendingCode)
			case 1:
				fmt.Fprintf(w, `{"success":false,"msg":%q,"obj":null,"code":%q}`,
					ErrDepletionReceiverBusy.Error(), wirecodec.DepletionReceiverBusyCode)
			default:
				fmt.Fprint(w, `{"success":true}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(receiver.Close)

	port := receiver.Listener.Addr().(*net.TCPAddr).Port
	node := model.Node{
		Name: "rearm-bounds-node", Scheme: "http", Address: "127.0.0.1", Port: port,
		Enable: true, Status: "online", AllowPrivateAddress: true, Guid: guid, ApiToken: "test",
		ConfigDirty: true, ConfigDirtyAt: time.Now().UnixMilli(),
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	ib := nodeInbound(t, node.Id, freeLoopbackPort(t), []model.Client{
		{Email: emailPending, Enable: false, ID: "00000000-0000-4000-8000-000000000501"},
		{Email: emailOrdFail, Enable: false, ID: "00000000-0000-4000-8000-000000000502"},
		{Email: emailBusy, Enable: false, ID: "00000000-0000-4000-8000-000000000503"},
	})
	if err := db.Model(&model.ClientRecord{}).Where("email IN ?", []string{emailPending, emailOrdFail, emailBusy}).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	dbGen := database.ConnectionGeneration()

	var pendingSQL atomic.Int32
	const sqlHook = "test:count_rearm_pending_sql"
	countFn := func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "node_pending_depletions" {
			pendingSQL.Add(1)
		}
	}
	_ = db.Callback().Update().Before("gorm:update").Register(sqlHook, countFn)
	_ = db.Callback().Query().Before("gorm:query").Register(sqlHook, countFn)
	t.Cleanup(func() {
		_ = db.Callback().Update().Remove(sqlHook)
		_ = db.Callback().Query().Remove(sqlHook)
	})

	// 1. Unrelated dirty push with no pending-state deferral executes 0 SQL.
	pendingSQL.Store(0)
	rearmDeferredInboundDepletion(t.Context(), node.Id, ib.Id, dbGen)
	rearmDeferredNodeDepletion(t.Context(), node.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("re-arm without deferral executed %d SQL queries, want 0", got)
	}

	// 2. Repeated DEPLETION_RECEIVER_BUSY sets no re-arm hint and runs 0 re-arm SQL.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return queueRemoteDepletion(tx, map[int][]string{node.Id: {emailBusy}})
	}); err != nil {
		t.Fatal(err)
	}
	mode.Store(1)
	if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionReceiverBusy) {
		t.Fatalf("busy delivery err = %v, want ErrDepletionReceiverBusy", err)
	}
	var busyBefore model.NodePendingDepletion
	if err := db.Where("node_id = ? AND email = ?", node.Id, emailBusy).First(&busyBefore).Error; err != nil {
		t.Fatal(err)
	}
	pendingSQL.Store(0)
	rearmDeferredInboundDepletion(t.Context(), node.Id, ib.Id, dbGen)
	rearmDeferredNodeDepletion(t.Context(), node.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("re-arm after busy response executed %d SQL queries, want 0", got)
	}
	var busyAfter model.NodePendingDepletion
	if err := db.Where("node_id = ? AND email = ?", node.Id, emailBusy).First(&busyAfter).Error; err != nil {
		t.Fatal(err)
	}
	if busyAfter.LastAttemptAt != busyBefore.LastAttemptAt {
		t.Fatalf("busy row anchor changed from %d to %d", busyBefore.LastAttemptAt, busyAfter.LastAttemptAt)
	}
	if err := db.Where("node_id = ?", node.Id).Delete(&model.NodePendingDepletion{}).Error; err != nil {
		t.Fatal(err)
	}

	// 3. Future pending anchor vs ordinary recent failure (last_attempt_at <= now):
	// canceled ctx runs 0 SQL, and active re-arm resets ONLY the future anchor.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return queueRemoteDepletion(tx, map[int][]string{node.Id: {emailPending}})
	}); err != nil {
		t.Fatal(err)
	}
	mode.Store(0)
	if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionDesiredStatePending) {
		t.Fatalf("pending delivery err = %v, want ErrDepletionDesiredStatePending", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return queueRemoteDepletion(tx, map[int][]string{node.Id: {emailOrdFail}})
	}); err != nil {
		t.Fatal(err)
	}
	recentAttempt := time.Now().Add(-time.Second).UnixMilli()
	if err := db.Model(&model.NodePendingDepletion{}).
		Where("node_id = ? AND email = ?", node.Id, emailOrdFail).
		Update("last_attempt_at", recentAttempt).Error; err != nil {
		t.Fatal(err)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	pendingSQL.Store(0)
	rearmDeferredInboundDepletion(canceledCtx, node.Id, ib.Id, dbGen)
	rearmDeferredNodeDepletion(canceledCtx, node.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("canceled re-arm executed %d SQL queries, want 0", got)
	}

	rearmDeferredInboundDepletion(t.Context(), node.Id, ib.Id, dbGen)
	var ordRow, futRow model.NodePendingDepletion
	if err := db.Where("node_id = ? AND email = ?", node.Id, emailOrdFail).First(&ordRow).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("node_id = ? AND email = ?", node.Id, emailPending).First(&futRow).Error; err != nil {
		t.Fatal(err)
	}
	if ordRow.LastAttemptAt != recentAttempt {
		t.Fatalf("ordinary recent failure anchor was reset: got %d, want %d", ordRow.LastAttemptAt, recentAttempt)
	}
	if futRow.LastAttemptAt != 0 {
		t.Fatalf("future pending anchor was not re-armed: got %d, want 0", futRow.LastAttemptAt)
	}
	// Hint was pruned as soon as the last future row was re-armed; subsequent pushes do 0 SQL.
	pendingSQL.Store(0)
	rearmDeferredInboundDepletion(t.Context(), node.Id, ib.Id, dbGen)
	rearmDeferredNodeDepletion(t.Context(), node.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("post-rearm pushes executed %d SQL queries, want 0", got)
	}

	// 4. Settlement prunes hint; expired or wrong-DB-generation hints self-delete with 0 SQL.
	mode.Store(0)
	if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().UnixMilli()); !errors.Is(err, runtime.ErrDepletionDesiredStatePending) {
		t.Fatalf("re-defer err = %v", err)
	}
	mode.Store(2)
	if err := deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Minute).UnixMilli()); err != nil {
		t.Fatalf("settlement err = %v", err)
	}
	pendingSQL.Store(0)
	rearmDeferredInboundDepletion(t.Context(), node.Id, ib.Id, dbGen)
	rearmDeferredNodeDepletion(t.Context(), node.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("post-settlement pushes executed %d SQL queries, want 0", got)
	}

	recordDeferredDepletionHint(node.Id, dbGen, time.Now().Add(-time.Second).UnixMilli())
	pendingSQL.Store(0)
	rearmDeferredInboundDepletion(t.Context(), node.Id, ib.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("expired hint executed %d SQL queries, want 0", got)
	}
	if _, loaded := deferredDepletionNodes.Load(node.Id); loaded {
		t.Fatal("expired hint was not cleaned up")
	}

	recordDeferredDepletionHint(node.Id, dbGen+99, time.Now().Add(time.Minute).UnixMilli())
	pendingSQL.Store(0)
	rearmDeferredNodeDepletion(t.Context(), node.Id, dbGen)
	if got := pendingSQL.Load(); got != 0 {
		t.Fatalf("stale dbGeneration hint executed %d SQL queries, want 0", got)
	}
	if _, loaded := deferredDepletionNodes.Load(node.Id); loaded {
		t.Fatal("stale dbGeneration hint was not cleaned up")
	}
}
