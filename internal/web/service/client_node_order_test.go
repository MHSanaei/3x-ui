package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type blockedClientPushRuntime struct {
	fakeNodeRuntime
	calls          chan string
	release        <-chan struct{}
	blockedEmail   string
	waitForTimeout bool
	expired        atomic.Bool
}

func (r *blockedClientPushRuntime) AddClient(ctx context.Context, _ *model.Inbound, client model.Client) (runtime.ClientApplyResult, error) {
	r.calls <- "add " + client.Email
	if client.Email != r.blockedEmail {
		return runtime.ClientApplyResult{}, nil
	}
	if r.waitForTimeout {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > nodeClientPushTimeout {
			return runtime.ClientApplyResult{}, errors.New("push timeout was not enforced")
		}
		// Give the node a shorter deadline so this case exercises RPC ordering
		// and the queue-expiry regression can test the separate wait budget.
		call, cancel := context.WithTimeout(ctx, nodeClientPushTimeout/2)
		defer cancel()
		<-call.Done()
		r.expired.Store(errors.Is(call.Err(), context.DeadlineExceeded))
		return runtime.ClientApplyResult{}, call.Err()
	}
	select {
	case <-r.release:
		return runtime.ClientApplyResult{}, nil
	case <-ctx.Done():
		return runtime.ClientApplyResult{}, ctx.Err()
	}
}

func (r *blockedClientPushRuntime) UpdateUser(_ context.Context, _ *model.Inbound, email string, client model.Client) (runtime.ClientApplyResult, error) {
	r.calls <- "update " + email + " " + client.Comment
	return runtime.ClientApplyResult{}, nil
}

func (r *blockedClientPushRuntime) DeleteUser(_ context.Context, _ *model.Inbound, email string) (runtime.ClientApplyResult, error) {
	r.calls <- "detach " + email
	return runtime.ClientApplyResult{}, nil
}

func (r *blockedClientPushRuntime) UpdateInbound(_ context.Context, _ *model.Inbound, inbound *model.Inbound) error {
	r.calls <- "lifecycle " + inbound.Tag
	return nil
}

func setupClientNodeOrderDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("client_node_order")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
	startSerializedWriter(t)
}

func TestNodeClientMutationsCommitWhileAnEarlierPushIsBlocked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
	}{
		{name: "successful push"},
		{name: "ambiguous timeout", timeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			nodeID, _ := setupNodeRuntime(t)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			const email = "ordered@example.test"
			blocked := &blockedClientPushRuntime{
				calls: make(chan string, 8), release: release, blockedEmail: email, waitForTimeout: tc.timeout,
			}
			mgr := runtime.GetManager()
			mgr.SetRuntimeOverride(nodeID, blocked)
			ib := nodeInbound(t, nodeID, 46001, nil)
			siblingInbound := nodeInbound(t, nodeID, 46003, nil)
			controlNode := model.Node{Name: "control", Address: "127.0.0.1", Port: 2097, ApiToken: "token", Enable: true, Status: "online"}
			if err := database.GetDB().Create(&controlNode).Error; err != nil {
				t.Fatal(err)
			}
			control := &fakeNodeRuntime{}
			mgr.SetRuntimeOverride(controlNode.Id, control)
			other := nodeInbound(t, controlNode.Id, 46002, nil)
			clientSvc, inboundSvc := &ClientService{}, &InboundService{}
			client := model.Client{Email: email, ID: uuid.NewString(), Enable: true}
			changed := client
			changed.Comment = "committed update"
			sibling := model.Client{Email: "control@example.test", ID: uuid.NewString(), Enable: true}
			sameNode := model.Client{Email: "same-node@example.test", ID: uuid.NewString(), Enable: true}
			data := func(inbound *model.Inbound, client model.Client) *model.Inbound {
				return &model.Inbound{Id: inbound.Id, Protocol: inbound.Protocol, Settings: clientsSettings(t, []model.Client{client})}
			}
			addData, updateData, controlData := data(ib, client), data(ib, changed), data(other, sibling)
			siblingData := data(siblingInbound, sameNode)

			var wg sync.WaitGroup
			t.Cleanup(func() {
				unblock()
				wg.Wait()
			})
			async := func(operation func() (bool, error)) <-chan error {
				done := make(chan error, 1)
				wg.Go(func() {
					restart, err := operation()
					if restart {
						err = errors.Join(err, errors.New("requested a local restart for a remote mutation"))
					}
					done <- err
				})
				return done
			}
			expectCall := func(want string) {
				t.Helper()
				select {
				case got := <-blocked.calls:
					if got != want {
						t.Fatalf("node operation = %q, want %q", got, want)
					}
				case <-time.After(nodeClientPushTimeout + time.Second):
					t.Fatalf("node never received %q", want)
				}
			}
			waitSettings := func(id int, contains string, present bool) {
				t.Helper()
				start := time.Now()
				for {
					current, err := inboundSvc.GetInbound(id)
					if err == nil && strings.Contains(current.Settings, contains) == present {
						t.Logf("local commit observed after %s while first RPC was blocked", time.Since(start))
						return
					}
					if time.Since(start) >= time.Second {
						t.Fatalf("local settings did not reach %q present=%t while first RPC was blocked (last read err=%v)", contains, present, err)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}

			add := async(func() (bool, error) { return clientSvc.AddInboundClient(inboundSvc, addData) })
			expectCall("add " + client.Email)
			start := time.Now()
			locked := make(chan time.Duration, 1)
			wg.Go(func() {
				start := time.Now()
				lockInbound(ib.Id).Unlock()
				locked <- time.Since(start)
			})
			select {
			case took := <-locked:
				t.Logf("inbound mutation lock acquired in %s while first RPC was blocked", took)
			case <-time.After(time.Second):
				t.Fatal("first RPC still holds the inbound mutation lock")
			}
			writerStart := time.Now()
			if err := runSerializedTx(func(*gorm.DB) error { return nil }); err != nil {
				t.Fatal(err)
			}
			t.Logf("independent writer turn took %s while first RPC was blocked", time.Since(writerStart))
			update := async(func() (bool, error) { return clientSvc.UpdateInboundClient(inboundSvc, updateData, client.Email) })
			waitSettings(ib.Id, changed.Comment, true)
			detach := async(func() (bool, error) {
				return clientSvc.DelInboundClientByEmail(inboundSvc, ib.Id, client.Email, true, false)
			})
			waitSettings(ib.Id, client.Email, false)
			sameNodeDone := async(func() (bool, error) { return clientSvc.AddInboundClient(inboundSvc, siblingData) })
			waitSettings(siblingInbound.Id, sameNode.Email, true)
			expectCall("add " + sameNode.Email)
			if err := waitTrafficWriterErr(t, sameNodeDone); err != nil {
				t.Fatal(err)
			}
			controlDone := async(func() (bool, error) { return clientSvc.AddInboundClient(inboundSvc, controlData) })
			select {
			case err := <-controlDone:
				if err != nil || control.addClient.Load() != 1 {
					t.Fatalf("control inbound did not complete independently: %v (pushes=%d)", err, control.addClient.Load())
				}
			case <-time.After(time.Second):
				t.Fatal("control inbound waited for unrelated node")
			}
			select {
			case got := <-blocked.calls:
				t.Fatalf("%q overtook the first RPC", got)
			default:
			}
			unblock()
			expectCall("update " + client.Email + " " + changed.Comment)
			t.Logf("first RPC held its dispatch turn for %s", time.Since(start))
			if tc.timeout && !blocked.expired.Load() {
				t.Fatal("the first push did not finish through its deadline")
			}
			expectCall("detach " + client.Email)
			for i, done := range []<-chan error{add, update, detach} {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(fmt.Errorf("operation %d reported %w after commit", i, err))
					}
				case <-time.After(time.Second):
					t.Fatalf("operation %d did not complete", i)
				}
			}
			if _, _, dirty, _, err := (&NodeService{}).NodeSyncState(nodeID); err != nil || !dirty {
				t.Fatalf("node dirty=%t error=%v after committed client batch", dirty, err)
			}
		})
	}
}

func TestNodeClientQueueTimeoutDefersCommittedDelta(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	setupClientNodeOrderDB(t)
	nodeID, fake := setupNodeRuntime(t)
	inbound := nodeInbound(t, nodeID, 46004, nil)
	first := reserveNodeConfigTurn(nodeID, inbound.Id, nodeClientDelta)
	t.Cleanup(first.release)

	email := "wait-deadline@example.test"
	data := &model.Inbound{Id: inbound.Id, Protocol: inbound.Protocol, Settings: clientsSettings(t, []model.Client{{
		Email: email, ID: uuid.NewString(), Enable: true,
	}})}
	inboundSvc, clientSvc := &InboundService{}, &ClientService{}
	done := make(chan error, 1)
	completed := make(chan struct{})
	t.Cleanup(func() {
		first.release()
		<-completed
	})
	go func() {
		defer close(completed)
		_, err := clientSvc.AddInboundClient(inboundSvc, data)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(nodeClientPushTimeout * 3 / 2):
		t.Fatal("client request waited for a dispatch turn past its deadline")
	}
	if fake.addClient.Load() != 0 {
		t.Fatal("expired client push overtook the in-flight operation")
	}
	current, err := inboundSvc.GetInbound(inbound.Id)
	if err != nil || !strings.Contains(current.Settings, email) {
		t.Fatalf("expired queue wait lost the committed client: %v", err)
	}
	if _, _, dirty, _, err := (&NodeService{}).NodeSyncState(nodeID); err != nil || !dirty {
		t.Fatalf("expired queue wait did not leave the node dirty: dirty=%v err=%v", dirty, err)
	}
	first.release()
	next := reserveNodeConfigTurn(nodeID, inbound.Id, nodeClientDelta)
	defer next.release()
	select {
	case <-next.ready:
	default:
		t.Fatal("expired dispatch turn blocked the next mutation")
	}
}

func TestTrafficDepletionWaitsForEarlierNodeClientPush(t *testing.T) {
	setupClientNodeOrderDB(t)
	nodeID, _ := setupNodeRuntime(t)
	mgr := runtime.GetManager()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	const email = "depleted-while-pushing@example.test"
	blocked := &blockedClientPushRuntime{calls: make(chan string, 4), release: release, blockedEmail: email}
	mgr.SetRuntimeOverride(nodeID, blocked)
	ib := nodeInbound(t, nodeID, 46012, nil)
	inboundSvc := &InboundService{}
	client := model.Client{Email: email, ID: uuid.NewString(), Enable: true, TotalGB: 5}
	add := &model.Inbound{Id: ib.Id, Protocol: ib.Protocol, Settings: clientsSettings(t, []model.Client{client})}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		unblock()
		wg.Wait()
	})
	addDone := make(chan error, 1)
	wg.Go(func() {
		_, err := (&ClientService{}).AddInboundClient(inboundSvc, add)
		addDone <- err
	})
	select {
	case got := <-blocked.calls:
		if got != "add "+client.Email {
			t.Fatalf("first node operation = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("node did not receive the add")
	}
	depletionDone := make(chan error, 1)
	wg.Go(func() {
		_, disabled, err := inboundSvc.AddTraffic(nil, []*xray.ClientTraffic{{Email: client.Email, Up: 10}})
		if !disabled {
			err = errors.Join(err, errors.New("traffic did not disable the depleted client"))
		}
		depletionDone <- err
	})
	deadline := time.Now().Add(time.Second)
	for readTraffic(t, database.GetDB(), client.Email).Enable {
		if time.Now().After(deadline) {
			t.Fatal("depletion did not commit while the add was blocked")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case got := <-blocked.calls:
		t.Fatalf("node operation %q overtook the pending add", got)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	select {
	case got := <-blocked.calls:
		if got != "lifecycle "+ib.Tag {
			t.Fatalf("second node operation = %q, want the depletion update", got)
		}
	case <-time.After(time.Second):
		t.Fatal("node did not receive the depletion update")
	}
	for _, done := range []<-chan error{addDone, depletionDone} {
		if err := waitTrafficWriterErr(t, done); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReconcileDoesNotOvertakeCommittedClientState(t *testing.T) {
	setupClientNodeOrderDB(t)
	mgr := useTestRuntimeManager(t)
	const tag = "in-46011"
	listStarted := make(chan struct{})
	releaseList := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseList) })
	var lists atomic.Int32
	pushedSettings := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var obj any
		switch r.URL.Path {
		case "/panel/api/inbounds/list":
			if lists.Add(1) == 1 {
				close(listStarted)
				select {
				case <-r.Context().Done():
					return
				case <-releaseList:
				}
			}
			obj = []map[string]any{{"id": 1, "tag": tag}}
		case "/panel/api/inbounds/update/1":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pushedSettings <- r.Form.Get("settings")
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release)

	node := reconcileTestNode(t, server, "reconcile-overlap", "all", nil)
	remote := runtime.NewRemote(node, nil)
	fast := &fakeNodeRuntime{}
	mgr.SetRuntimeOverride(node.Id, fast)
	ib := nodeInbound(t, node.Id, 46011, nil)
	clientSvc, inboundSvc, nodeSvc := &ClientService{}, &InboundService{}, &NodeService{}
	// Exercise generation ordering even when the previous timestamp is ahead of the clock.
	oldGeneration := time.Now().Add(time.Minute).UnixMilli()
	if err := database.GetDB().Model(node).Updates(map[string]any{
		"config_dirty": true, "config_dirty_at": oldGeneration,
	}).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reconciled := make(chan error, 1)
	go func() { reconciled <- inboundSvc.ReconcileNode(ctx, remote, node) }()
	waitTrafficWriterSignal(t, listStarted, "reconcile never reached the remote list")

	client := model.Client{Email: "during-reconcile@example.test", ID: uuid.NewString(), Enable: true}
	if needRestart, err := clientSvc.AddInboundClient(inboundSvc, &model.Inbound{
		Id: ib.Id, Protocol: ib.Protocol, Settings: clientsSettings(t, []model.Client{client}),
	}); needRestart || err != nil {
		t.Fatalf("add during reconcile: restart=%t err=%v", needRestart, err)
	}
	if got := fast.addClient.Load(); got != 0 {
		t.Fatalf("%d incremental pushes overlapped a reconcile of older settings", got)
	}
	release()
	if err := waitTrafficWriterErr(t, reconciled); err != nil {
		t.Fatal(err)
	}
	select {
	case pushed := <-pushedSettings:
		if strings.Contains(pushed, client.Email) {
			t.Fatalf("first reconcile should still carry the pre-add settings, got %s", pushed)
		}
	default:
		t.Fatal("first reconcile did not push the captured configuration")
	}

	if err := nodeSvc.ClearNodeDirty(node.Id, oldGeneration); err != nil {
		t.Fatal(err)
	}
	_, _, dirty, generation, err := nodeSvc.NodeSyncState(node.Id)
	if err != nil || !dirty || generation <= oldGeneration {
		t.Fatalf("new generation lost after stale reconcile: dirty=%t generation=%d previous=%d err=%v", dirty, generation, oldGeneration, err)
	}
	if err := inboundSvc.ReconcileNode(ctx, remote, node); err != nil {
		t.Fatal(err)
	}
	select {
	case pushed := <-pushedSettings:
		if !strings.Contains(pushed, client.Email) {
			t.Fatalf("next reconcile did not deliver the committed client: %s", pushed)
		}
	default:
		t.Fatal("next reconcile did not push the new configuration")
	}
}

func TestNodeWideDeleteSkipsReattachmentSentByQueuedReconcile(t *testing.T) {
	setupClientNodeOrderDB(t)
	mgr := useTestRuntimeManager(t)
	const primaryTag, blockerTag, recreatedTag = "in-46013", "in-46014", "in-46015"
	const email = "recreated@example.test"
	firstPush := make(chan struct{})
	releaseFirstPush := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFirstPush) })
	var hasClient atomic.Bool
	hasClient.Store(true)
	var adds, deletes, blockerUpdates, recreatedUpdates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var obj any
		switch r.URL.Path {
		case "/panel/api/inbounds/list":
			obj = []map[string]any{{"id": 1, "tag": primaryTag}, {"id": 2, "tag": blockerTag}, {"id": 3, "tag": recreatedTag}}
		case "/panel/api/clients/add":
			if adds.Add(1) == 1 {
				close(firstPush)
				select {
				case <-r.Context().Done():
					return
				case <-releaseFirstPush:
				}
			}
		case "/panel/api/inbounds/update/1":
		case "/panel/api/inbounds/update/3":
			recreatedUpdates.Add(1)
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			hasClient.Store(strings.Contains(r.Form.Get("settings"), "recreated configuration"))
		case "/panel/api/inbounds/update/2":
			blockerUpdates.Add(1)
		case "/panel/api/clients/del/" + email:
			deletes.Add(1)
			hasClient.Store(false)
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
	}))
	t.Cleanup(server.Close)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		release()
		wg.Wait()
	})

	node := reconcileTestNode(t, server, "reconcile-full-delete", "all", nil)
	remote := runtime.NewRemote(node, nil)
	mgr.SetRuntimeOverride(node.Id, remote)
	client := model.Client{Email: email, ID: uuid.NewString(), SubID: "reconcile-recreated", Enable: true}
	inbound := nodeInbound(t, node.Id, 46013, []model.Client{client})
	blocker := nodeInbound(t, node.Id, 46014, nil)
	recreated := nodeInbound(t, node.Id, 46015, nil)
	inboundSvc, clientSvc := &InboundService{}, &ClientService{}
	addPayload := &model.Inbound{Id: blocker.Id, Protocol: model.VLESS, Settings: clientsSettings(t, []model.Client{{
		Email: "first-push@example.test", ID: uuid.NewString(), Enable: true,
	}})}
	async := func(run func() error) <-chan error {
		done := make(chan error, 1)
		wg.Go(func() { done <- run() })
		return done
	}
	waitUntil := func(message string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				t.Fatal(message)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	added := async(func() error {
		_, err := clientSvc.AddInboundClient(inboundSvc, addPayload)
		return err
	})
	waitTrafficWriterSignal(t, firstPush, "first AddClient never reached the node")
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	reconciled := async(func() error { return inboundSvc.ReconcileNode(ctx, remote, node) })
	waitUntil("reconcile did not queue behind the first add", func() bool {
		nodeConfigDispatchMu.Lock()
		defer nodeConfigDispatchMu.Unlock()
		queue := nodeConfigDispatch[node.Id]
		return queue != nil && queue.reconciles > 0
	})
	deleted := async(func() error {
		_, err := clientSvc.DelInboundClientByEmail(inboundSvc, inbound.Id, email, true, true)
		return err
	})
	waitUntil("full delete did not commit behind the reconcile", func() bool {
		current, err := inboundSvc.GetInbound(inbound.Id)
		return err == nil && !strings.Contains(current.Settings, email)
	})
	client.Comment = "recreated configuration"
	if _, err := clientSvc.AddInboundClient(inboundSvc, &model.Inbound{
		Id: recreated.Id, Protocol: recreated.Protocol, Settings: clientsSettings(t, []model.Client{client}),
	}); err != nil {
		t.Fatal(err)
	}
	release()
	for _, done := range []<-chan error{added, reconciled, deleted} {
		if err := waitTrafficWriterErr(t, done); err != nil {
			t.Fatal(err)
		}
	}
	if adds.Load() != 1 || deletes.Load() != 0 || !hasClient.Load() {
		t.Fatalf("queued delete touched the reattachment: adds=%d deletes=%d client=%t", adds.Load(), deletes.Load(), hasClient.Load())
	}
	if err := inboundSvc.ReconcileNode(ctx, remote, node); err != nil {
		t.Fatal(err)
	}
	if !hasClient.Load() || recreatedUpdates.Load() != 1 {
		t.Fatalf("reconcile unnecessarily re-sent the reattachment (pushes=%d)", recreatedUpdates.Load())
	}
	if blockerUpdates.Load() != 1 {
		t.Fatalf("reconcile re-sent unrelated inbound (pushes=%d)", blockerUpdates.Load())
	}
}

func TestNodeDeleteCommitChecksIncarnationAndCancellation(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	const email = "delete-incarnation@example.test"
	node := &model.Node{Name: "delete-incarnation", Address: "127.0.0.1", Port: 2096}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	inbound := nodeInbound(t, node.Id, 46023, []model.Client{{
		Email: email, ID: uuid.NewString(), SubID: "delete-incarnation", Enable: true,
	}})
	record := lookupClientRecord(t, email)
	svc := &ClientService{}
	inbounds := &InboundService{}

	stale := clientDeleteTarget{id: record.Id + 1}
	if _, err := svc.delInboundClientByEmail(t.Context(), inbounds, inbound.Id, email, false, true, &stale); !errors.Is(err, errClientDeleteIncarnationChanged) {
		t.Fatalf("stale delete reached the current incarnation: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.delInboundClientByEmail(ctx, inbounds, inbound.Id, email, false, true, &clientDeleteTarget{id: record.Id}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delete passed the mutation fence: %v", err)
	}
	got, err := inbounds.GetInbound(inbound.Id)
	if err != nil || !strings.Contains(got.Settings, email) {
		t.Fatalf("rejected deletions changed the inbound: %v", err)
	}
}

func TestBoundNodeDeleteRepairsMatchingLegacyMembership(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	const email = "legacy-remnant@example.test"
	original := model.Client{Email: email, ID: uuid.NewString(), SubID: "original", CreatedAt: 123}
	recreated := original
	recreated.CreatedAt++
	unrelated := model.Client{Email: "unrelated@example.test", ID: uuid.NewString()}
	db := database.GetDB()
	matching := &model.Inbound{Protocol: model.VLESS, Tag: "legacy-match", Port: 46031, Settings: clientsSettings(t, []model.Client{original, unrelated})}
	changed := &model.Inbound{Protocol: model.VLESS, Tag: "legacy-changed", Port: 46032, Settings: clientsSettings(t, []model.Client{recreated})}
	if err := db.Create([]*model.Inbound{matching, changed}).Error; err != nil {
		t.Fatal(err)
	}
	svc, inbounds := &ClientService{}, &InboundService{}
	version := original.ToRecord().ClientDeleteVersion()
	if _, err := svc.DeleteBoundNodeClient(t.Context(), inbounds, email, version, 0); !IsClientAlreadyAbsent(err) {
		t.Fatalf("verify-only replay attempted a repair: %v", err)
	}
	if _, err := svc.DeleteBoundNodeClient(t.Context(), inbounds, email, version, 42); !errors.Is(err, runtime.DeleteLegacyMembership) {
		t.Fatalf("unproven incarnation should remain pending: %v", err)
	}
	current, err := inbounds.GetInbound(matching.Id)
	if err != nil || strings.Contains(current.Settings, email) || !strings.Contains(current.Settings, unrelated.Email) {
		t.Fatalf("scoped repair did not remove only the proven membership: %v", err)
	}
	current, err = inbounds.GetInbound(changed.Id)
	if err != nil || current.Settings != changed.Settings {
		t.Fatalf("scoped repair changed a recreated membership: %v", err)
	}
}

func TestGuardedInboundRemarkChecksReceiverMembership(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	const email = "Protected@example.test"
	const userID = 42
	raw := model.Inbound{UserId: userID, Tag: "raw-protected", Remark: "old", Settings: clientsSettings(t, []model.Client{{Email: email}})}
	linked := model.Inbound{UserId: userID, Tag: "linked-protected", Remark: "old", Settings: clientsSettings(t, nil)}
	independent := model.Inbound{UserId: userID, Tag: "independent-remark", Remark: "old", Settings: clientsSettings(t, nil)}
	if err := db.Create([]*model.Inbound{&raw, &linked, &independent}).Error; err != nil {
		t.Fatal(err)
	}
	record := model.ClientRecord{Email: email, UUID: uuid.NewString()}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: linked.Id}).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	fence := []string{strings.ToLower(email)}
	for _, inbound := range []model.Inbound{raw, linked} {
		if err := svc.ReconcileInboundRemark(userID, inbound.Id, inbound.Tag, "new", fence); !errors.Is(err, ErrInboundDeleteFence) {
			t.Fatalf("protected %s: %v", inbound.Tag, err)
		}
	}
	if err := svc.ReconcileInboundRemark(userID, independent.Id, "stale-tag", "new", fence); !errors.Is(err, ErrInboundDeleteFence) {
		t.Fatalf("stale receiver tag: %v", err)
	}
	if err := svc.ReconcileInboundRemark(userID, independent.Id, independent.Tag, "new", fence); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetInbound(independent.Id)
	if err != nil || got.Remark != "new" || got.Settings != independent.Settings {
		t.Fatalf("independent remark or settings changed incorrectly: %v", err)
	}
}

func TestBoundNodeDeleteRejectsRecreatedRecordWithSameCredentials(t *testing.T) {
	setupClientNodeOrderDB(t)
	const email = "rebound-delete@example.test"
	db := database.GetDB()
	original := &model.ClientRecord{Email: email, UUID: uuid.NewString(), SubID: "recreated"}
	if err := db.Create(original).Error; err != nil {
		t.Fatal(err)
	}
	svc := &ClientService{}
	identity := original.ClientDeleteIdentity()
	binding, version, err := svc.BindNodeClientDelete(t.Context(), email, identity)
	if err != nil || binding != original.Id {
		t.Fatalf("bind original: %d %v", binding, err)
	}
	if err := db.Delete(original).Error; err != nil {
		t.Fatal(err)
	}
	replacement := *original
	replacement.Id = 0
	if err := db.Create(&replacement).Error; err != nil {
		t.Fatal(err)
	}
	otherIdentity := replacement
	otherIdentity.SubID = "different-subscription"
	if _, _, err := svc.BindNodeClientDelete(t.Context(), email, otherIdentity.ClientDeleteIdentity()); !errors.Is(err, ErrNodeDeleteBindingMismatch) {
		t.Fatalf("mismatched identity was not explicitly rejected: %v", err)
	}
	if _, err := svc.DeleteBoundNodeClient(t.Context(), &InboundService{}, email, version, binding); !errors.Is(err, errClientDeleteIncarnationChanged) {
		t.Fatalf("stale bound request did not reject the replacement: %v", err)
	}
	if got := lookupClientRecord(t, email); got.Id != replacement.Id {
		t.Fatalf("bound replay altered replacement: %+v", got)
	}
}

func TestBoundNodeDeleteRetainsEvidenceUntilRuntimeRecovers(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	db := database.GetDB()
	for _, linked := range []bool{false, true} {
		email := fmt.Sprintf("retry-%t@example.test", linked)
		client := model.Client{Email: email, ID: uuid.NewString(), SubID: "bound-evidence", CreatedAt: 123, Enable: true}
		record := client.ToRecord()
		if err := db.Create(record).Error; err != nil {
			t.Fatal(err)
		}
		if linked {
			inbound := model.Inbound{Tag: "restart-needed", Protocol: model.VLESS, Port: 46034, Settings: clientsSettings(t, []model.Client{client})}
			if err := db.Create(&inbound).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: inbound.Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
		svc, inbounds := &ClientService{}, &InboundService{}
		version := record.ClientDeleteVersion()
		for attempt := range 2 {
			restart, err := svc.DeleteBoundNodeClient(t.Context(), inbounds, email, version, record.Id)
			if !errors.Is(err, runtime.DeleteInventoryUnavailable) || restart != (linked && attempt == 0) {
				t.Fatalf("linked=%v attempt=%d: restart=%v err=%v", linked, attempt, restart, err)
			}
			if got := lookupClientRecord(t, email); got.Id != record.Id || got.ClientDeleteVersion() != version {
				t.Fatal("pending replay lost the bound UUID evidence")
			}
		}
		if _, err := svc.Delete(inbounds, record.Id, true); err != nil {
			t.Fatalf("ordinary CRUD still owns its deletion policy: %v", err)
		}
	}
}

func TestNodeDeleteCooldownDoesNotMaskIndependentFailure(t *testing.T) {
	deadline := time.Now().Add(time.Second)
	cooldown := &nodeClientDeleteCooldown{until: deadline}
	if got := NodeClientDeleteRetryAt(errors.Join(cooldown)); !got.Equal(deadline) {
		t.Fatalf("delete retry time = %v, want %v", got, deadline)
	}
	mixed := errors.Join(cooldown, errors.New("independent reconcile failure"))
	if OnlyNodeClientDeleteCoolingDown(mixed) || !NodeClientDeleteRetryAt(mixed).IsZero() {
		t.Fatal("mixed failure was classified as a delete cooldown")
	}
}

func TestFailedDeleteAndSnapshotRecoverAccountingExactlyOnce(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	const email, tag = "accounting-recovery@example.test", "in-46024"
	const deleted = "pending-recovery@example.test"
	var up atomic.Int64
	up.Store(100)
	var interrupted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := map[string]any{"success": true}
		switch r.URL.Path {
		case "/panel/api/clients/del/" + deleted:
			http.Error(w, "fixture delete unavailable", http.StatusServiceUnavailable)
			return
		case "/panel/api/inbounds/catalog":
			reply["obj"] = []map[string]any{{"id": 17, "tag": tag}}
		case "/panel/api/inbounds/list":
			if interrupted.Load() {
				w.Header().Set("Content-Length", "1024")
				fmt.Fprint(w, `{"success":true`)
				return
			}
			reply["obj"] = []*model.Inbound{{
				Id: 17, Tag: tag, Protocol: model.VLESS, Enable: true,
				Settings:    `{"clients":[{"email":"accounting-recovery@example.test","enable":true}]}`,
				ClientStats: []xray.ClientTraffic{{Id: 1, InboundId: 17, Email: email, Enable: true, Up: up.Load()}},
			}}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(server.Close)
	db := database.GetDB()
	node := reconcileTestNode(t, server, "combined-fault", "all", nil)
	rt := runtime.NewRemote(node, nil)
	createNodeInboundWithClient(t, db, node.Id, tag, 46024, email)
	svc := &InboundService{}
	pull := func(dirty bool) error {
		snapshot, err := rt.FetchTrafficSnapshot(t.Context())
		if err != nil {
			return err
		}
		_, err = svc.SetRemoteTraffic(node.Id, snapshot, dirty, false)
		return err
	}
	if err := pull(false); err != nil {
		t.Fatal(err)
	}
	row := model.NodePendingClientDelete{NodeId: node.Id, Email: deleted, Generation: uuid.NewString(), QueuedAt: time.Now().UnixMilli()}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	up.Store(180)
	interrupted.Store(true)
	if err := svc.ReconcileNode(t.Context(), rt, node); err == nil {
		t.Fatal("expected pending delete RPC failure")
	}
	if err := pull(true); err == nil {
		t.Fatal("interrupted snapshot was accepted")
	}
	var baseline model.NodeClientTraffic
	if err := db.Where("node_id = ? AND email = ?", node.Id, email).Take(&baseline).Error; err != nil || baseline.Up != 100 {
		t.Fatalf("failed fetch advanced the accounting baseline: %d (%v)", baseline.Up, err)
	}
	var pending int64
	if err := sameNodeClientDelete(db, row).Count(&pending).Error; err != nil || pending != 1 {
		t.Fatalf("failed delivery lost its generation: %d (%v)", pending, err)
	}
	interrupted.Store(false)
	for range 2 {
		if err := pull(true); err != nil {
			t.Fatal(err)
		}
	}
	assertUpDown(t, readTraffic(t, db, email), 80, 0, "recovered traffic counted once")
}

func TestMigratedNodeDeleteQueuePreservesOriginalGeneration(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	db := database.GetDB()
	original := model.ClientRecord{Email: "original@example.test", SubID: "original-subscription"}
	replacement := model.ClientRecord{Email: "replacement@example.test", SubID: "new-subscription"}
	if err := db.Create(&[]*model.ClientRecord{&original, &replacement}).Error; err != nil {
		t.Fatal(err)
	}
	var deletes, binds atomic.Int32
	var legacyPeer atomic.Bool
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !legacyPeer.Load() {
			w.Header().Set("X-3x-Node-Caps", "bound-client-delete-v1")
		}
		reply := map[string]any{"success": true}
		query := r.URL.Query()
		switch {
		case r.URL.Path == "/panel/api/clients/get":
			binds.Add(1)
			switch query.Get("email") {
			case original.Email:
				if query.Get("deleteBinding") != original.ClientDeleteIdentity() {
					t.Error("migration did not reuse the original record's identity")
				}
				reply["obj"] = map[string]any{"deleteRecordId": 97, "deleteVersion": strings.Repeat("a", 64)}
			case replacement.Email:
				if query.Get("deleteBinding") != "" {
					t.Error("migration borrowed identity from the replacement")
				}
				reply["success"] = false
				reply["obj"] = map[string]string{"deleteBindingState": "original_identity_unavailable"}
			default:
				reply["obj"] = map[string]any{"deleteRecordId": 0}
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/panel/api/clients/del":
			deletes.Add(1)
			if query.Get("email") == replacement.Email {
				t.Error("quarantined operation reached the destructive endpoint")
			}
			if query.Get("email") == original.Email && (query.Get("recordId") != "97" || query.Get("identity") != strings.Repeat("a", 64)) {
				t.Error("recovered operation has the wrong receiver binding")
			}
			if query.Get("email") == "absent@example.test" && query.Get("recordId") != "0" {
				t.Error("absent target was not verification-only")
			}
			reply["obj"] = map[string]string{"deleteOutcome": "verified_absent"}
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/clients/del"):
			t.Error("migration attempted an unguarded delete")
		default:
			reply["obj"] = []any{}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer peer.Close()
	node := reconcileTestNode(t, peer, "migrated-delete", "all", nil)
	if NodeHasDueClientDeletes(node.Id, time.Now()) {
		t.Fatal("an empty queue was reported due")
	}
	if err := db.Migrator().DropTable(&model.NodePendingClientDelete{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE node_pending_client_deletes (
		node_id BIGINT NOT NULL, email TEXT NOT NULL, client_id BIGINT NOT NULL,
		generation TEXT NOT NULL, last_attempt_at BIGINT NOT NULL, PRIMARY KEY (node_id, email))`).Error; err != nil {
		t.Fatal(err)
	}
	rows := []model.NodePendingClientDelete{
		{NodeId: node.Id, Email: original.Email, ClientId: original.Id, Generation: "original"},
		{NodeId: node.Id, Email: replacement.Email, ClientId: replacement.Id + 100, Generation: "replacement"},
		{NodeId: node.Id, Email: "absent@example.test", Generation: "absent"},
	}
	for _, row := range rows {
		if err := db.Exec("INSERT INTO node_pending_client_deletes (node_id, email, client_id, generation, last_attempt_at) VALUES (?, ?, ?, ?, 0)",
			row.NodeId, row.Email, row.ClientId, row.Generation).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&model.NodePendingClientDelete{}); err != nil {
		t.Fatal(err)
	}
	rt := runtime.NewRemote(node, nil)
	if err := deliverNodeClientDeletes(t.Context(), node.Id, rt, nodeMoveFences{}); err != nil {
		t.Fatalf("a deletion set aside for the operator still held the queue: %v", err)
	}
	var kept []model.NodePendingClientDelete
	if err := db.Find(&kept).Error; err != nil {
		t.Fatal(err)
	}
	if deletes.Load() != 2 || len(kept) != 1 || kept[0].Generation != "replacement" ||
		kept[0].RecoveryState != "original_identity_unavailable" || kept[0].RemoteRecord != nil {
		t.Fatalf("unexpected queue after migration: deletes=%d rows=%+v", deletes.Load(), kept)
	}
	asked := binds.Load()
	if err := deliverNodeClientDeletes(t.Context(), node.Id, rt, nodeMoveFences{}); err != nil || binds.Load() != asked {
		t.Fatalf("quarantined generation retried without its read-only probe delay: asked %d more times, err=%v", binds.Load()-asked, err)
	}
	if now := time.Now(); NodeHasDueClientDeletes(node.Id, now.Add(4*time.Minute)) || !NodeHasDueClientDeletes(node.Id, now.Add(nodeClientDeleteProbeDelay)) {
		t.Fatal("the quarantined generation is not scheduled for its probe five minutes after the attempt")
	}
	legacyPeer.Store(true)
	upgrade := model.NodePendingClientDelete{NodeId: node.Id, Email: "legacy-peer@example.test", Generation: "upgrade"}
	if err := db.Create(&upgrade).Error; err != nil {
		t.Fatal(err)
	}
	if err := deliverNodeClientDeletes(t.Context(), node.Id, runtime.NewRemote(node, nil), nodeMoveFences{}); err != nil {
		t.Fatalf("a deletion waiting for the node's upgrade still held the queue: %v", err)
	}
	var staged model.NodePendingClientDelete
	if err := sameNodeClientDelete(db, upgrade).Take(&staged).Error; err != nil || staged.RecoveryState != "bound_peer_required" || deletes.Load() != 2 {
		t.Fatalf("old peer changed the queued operation: deletes=%d row=%+v err=%v", deletes.Load(), staged, err)
	}
	legacyPeer.Store(false)
	if err := sameNodeClientDelete(db, upgrade).Update("last_attempt_at", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := deliverNodeClientDeletes(t.Context(), node.Id, runtime.NewRemote(node, nil), nodeMoveFences{}); err != nil {
		t.Fatalf("upgraded receiver did not verify the original generation: %v", err)
	}
	if err := sameNodeClientDelete(db, upgrade).Take(&staged).Error; !errors.Is(err, gorm.ErrRecordNotFound) || deletes.Load() != 3 {
		t.Fatalf("verified generation did not settle: deletes=%d err=%v", deletes.Load(), err)
	}
}

func TestNodeWideDeleteRetriesAfterQueueExpiry(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	for _, mode := range []string{"expired queue", "lost acknowledgment", "recreated client", "recreated on another node"} {
		t.Run(mode, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			mgr := useTestRuntimeManager(t)
			const email = "durable-delete@example.test"
			const tag = "in-46019"
			var remoteRecord, remoteLink, dropAck, runtimePending atomic.Bool
			var deletes atomic.Int32
			remoteRecord.Store(true)
			remoteLink.Store(true)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				response := map[string]any{"success": true}
				switch r.URL.Path {
				case "/panel/api/inbounds/list":
					response["obj"] = []map[string]any{{"id": 1, "tag": tag}}
				case "/panel/api/inbounds/update/1":
					if err := r.ParseForm(); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					remoteLink.Store(strings.Contains(r.Form.Get("settings"), email))
				case "/panel/api/clients/add":
					remoteLink.Store(true)
					remoteRecord.Store(true)
				case "/panel/api/clients/del/" + email:
					deletes.Add(1)
					remoteLink.Store(false)
					if !remoteRecord.Swap(false) {
						response["obj"] = map[string]string{"deleteOutcome": "verified_absent"}
					}
					if dropAck.CompareAndSwap(true, false) {
						<-r.Context().Done()
						return
					}
					if runtimePending.Load() {
						response["obj"] = map[string]string{"deleteOutcome": "pending"}
					}
				default:
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			t.Cleanup(server.Close)
			node := reconcileTestNode(t, server, "durable-client-delete", "all", nil)
			remote := runtime.NewRemote(node, nil)
			mgr.SetRuntimeOverride(node.Id, remote)
			client := model.Client{Email: email, ID: uuid.NewString(), SubID: "durable-delete", Enable: true}
			inbound := nodeInbound(t, node.Id, 46019, []model.Client{client})
			inboundSvc, clientSvc := &InboundService{}, &ClientService{}
			record := lookupClientRecord(t, email)

			if mode == "expired queue" {
				earlier := reserveNodeConfigTurn(node.Id, inbound.Id, nodeClientDelta)
				defer earlier.release()
				start := time.Now()
				if _, err := clientSvc.Delete(inboundSvc, record.Id, false); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed >= 2*nodeClientPushTimeout || deletes.Load() != 0 {
					t.Fatalf("delete ignored its queue budget: elapsed=%v RPCs=%d", elapsed, deletes.Load())
				}
				earlier.release()
			} else {
				if err := database.GetDB().Model(node).Update("status", "offline").Error; err != nil {
					t.Fatal(err)
				}
				if _, err := clientSvc.Delete(inboundSvc, record.Id, false); err != nil {
					t.Fatal(err)
				}
				if err := database.GetDB().Model(node).Update("status", "online").Error; err != nil {
					t.Fatal(err)
				}
			}

			if _, err := clientSvc.GetRecordByEmail(nil, email); !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("master still has the deleted record: %v", err)
			}
			if !remoteRecord.Load() || !remoteLink.Load() {
				t.Fatal("fixture deleted the node client before delivery")
			}
			wantCalls := int32(1)
			var otherNode *model.Node
			var otherInbound *model.Inbound
			var otherRuntime *fakeNodeRuntime
			if mode == "recreated on another node" {
				otherNode = &model.Node{Name: "other-delete-node", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online"}
				if err := database.GetDB().Create(otherNode).Error; err != nil {
					t.Fatal(err)
				}
				otherRuntime = &fakeNodeRuntime{}
				mgr.SetRuntimeOverride(otherNode.Id, otherRuntime)
				otherInbound = nodeInbound(t, otherNode.Id, 46020, nil)
				client.ID = uuid.NewString()
				if _, err := clientSvc.AddInboundClient(inboundSvc, &model.Inbound{
					Id: otherInbound.Id, Protocol: otherInbound.Protocol, Settings: clientsSettings(t, []model.Client{client}),
				}); err != nil {
					t.Fatal(err)
				}
				if got := lookupClientRecord(t, email); got.Id == record.Id {
					t.Fatal("test did not create a new client incarnation on the other node")
				}
				var pending int64
				if err := database.GetDB().Model(&model.NodePendingClientDelete{}).Where("node_id = ? AND email = ?", node.Id, email).Count(&pending).Error; err != nil || pending != 1 {
					t.Fatalf("recreation on another node must keep the original pending delete: %d (%v)", pending, err)
				}
			}
			if mode == "recreated client" {
				client.ID = uuid.NewString()
				if _, err := clientSvc.AddInboundClient(inboundSvc, &model.Inbound{
					Id: inbound.Id, Protocol: inbound.Protocol, Settings: clientsSettings(t, []model.Client{client}),
				}); err != nil {
					t.Fatal(err)
				}
				if got := lookupClientRecord(t, email); got.Id == record.Id {
					t.Fatal("test did not create a new client incarnation")
				}
				wantCalls = 0
			}
			if mode == "lost acknowledgment" {
				dropAck.Store(true)
				runtimePending.Store(true)
				ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
				err := inboundSvc.ReconcileNode(ctx, remote, node)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) || remoteRecord.Load() || remoteLink.Load() {
					t.Fatalf("expected remote commit with an uncertain reply: %v", err)
				}
				db := database.GetDB().Model(&model.NodePendingClientDelete{}).
					Where("node_id = ? AND email = ?", node.Id, email)
				if err := inboundSvc.ReconcileNode(t.Context(), remote, node); !errors.Is(err, ErrNodeClientDeleteCoolingDown) || deletes.Load() != 1 {
					t.Fatalf("delete retried during cooldown: calls=%d err=%v", deletes.Load(), err)
				}
				expired := time.Now().Add(-nodeClientDeleteRetryDelay).UnixNano()
				if err := db.Update("last_attempt_at", expired).Error; err != nil {
					t.Fatal(err)
				}
				if err := inboundSvc.ReconcileNode(t.Context(), remote, node); err == nil {
					t.Fatal("reconcile accepted a delete while runtime cleanup was pending")
				}
				var pending int64
				err = database.GetDB().Model(&model.NodePendingClientDelete{}).
					Where("node_id = ? AND email = ?", node.Id, email).Count(&pending).Error
				if err != nil || pending != 1 {
					t.Fatalf("pending runtime cleanup lost: %d (%v)", pending, err)
				}
				runtimePending.Store(false)
				if err := db.Update("last_attempt_at", expired).Error; err != nil {
					t.Fatal(err)
				}
				wantCalls = 3
			}
			if err := inboundSvc.ReconcileNode(t.Context(), remote, node); err != nil {
				t.Fatal(err)
			}
			wantPresent := mode == "recreated client"
			if deletes.Load() != wantCalls || remoteRecord.Load() != wantPresent || remoteLink.Load() != wantPresent {
				t.Fatalf("node after replay: RPCs=%d record=%v membership=%v", deletes.Load(), remoteRecord.Load(), remoteLink.Load())
			}
			if otherNode != nil {
				current, err := inboundSvc.GetInbound(otherInbound.Id)
				if err != nil || !strings.Contains(current.Settings, email) {
					t.Fatalf("reconcile changed the other node's desired client: %v", err)
				}
				if otherRuntime.addClient.Load() != 1 || otherRuntime.deleteClient.Load() != 0 {
					t.Fatalf("other node RPCs: adds=%d deletes=%d", otherRuntime.addClient.Load(), otherRuntime.deleteClient.Load())
				}
				if got := lookupClientRecord(t, email); got.Id == record.Id {
					t.Fatal("reconcile did not preserve the new client record")
				}
			}
			var pending int64
			if err := database.GetDB().Model(&model.NodePendingClientDelete{}).Where("node_id = ?", node.Id).Count(&pending).Error; err != nil || pending != 0 {
				t.Fatalf("pending deletes after reconciliation: %d (%v)", pending, err)
			}
		})
	}
}

func TestInboundEnableQueuesBeforeNewerClientEdit(t *testing.T) {
	setupClientNodeOrderDB(t)
	nodeID, _ := setupNodeRuntime(t)
	peer := &blockedClientPushRuntime{calls: make(chan string, 2)}
	runtime.GetManager().SetRuntimeOverride(nodeID, peer)
	ib := nodeInbound(t, nodeID, 46021, nil)
	off := map[string]any{"enable": false, "settings": `{"clients":[],"decryption":"none"}`}
	if err := database.GetDB().Model(ib).Updates(off).Error; err != nil {
		t.Fatal(err)
	}
	hold := reserveNodeConfigTurn(nodeID, ib.Id, nodeClientDelta)
	defer hold.release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	svc := &InboundService{}
	var jobs sync.WaitGroup
	defer func() {
		hold.release()
		jobs.Wait()
	}()
	enableDone, addDone := make(chan error, 1), make(chan error, 1)
	jobs.Go(func() {
		_, err := svc.SetInboundEnable(ib.Id, true)
		enableDone <- err
	})
	waitInboundDeliveryQueue(t, ctx, hold, 2)
	client := model.Client{Email: "enable-ordered@x", ID: uuid.NewString(), Enable: true}
	add := &model.Inbound{Id: ib.Id, Protocol: ib.Protocol, Settings: clientsSettings(t, []model.Client{client})}
	jobs.Go(func() {
		_, err := (&ClientService{}).AddInboundClient(svc, add)
		addDone <- err
	})
	waitInboundDeliveryQueue(t, ctx, hold, 3)
	select {
	case call := <-peer.calls:
		t.Fatalf("queued operation overtook its predecessor: %s", call)
	default:
	}
	hold.release()
	for _, want := range []string{"lifecycle " + ib.Tag, "add " + client.Email} {
		select {
		case got := <-peer.calls:
			if got != want {
				t.Fatalf("node received %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("node did not receive %q", want)
		}
	}
	for _, done := range []<-chan error{enableDone, addDone} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

type boundPeerSimulator struct {
	mu           sync.Mutex
	nextRecID    int
	tags         map[string]int
	records      map[string]*model.ClientRecord
	adds         []ClientCreatePayload
	protoAdds    int
	bindMismatch int
	deletes      int
	caps         string
}

func newBoundPeerSimulator(t *testing.T, caps string) (*boundPeerSimulator, *httptest.Server) {
	t.Helper()
	sim := &boundPeerSimulator{
		nextRecID: 1,
		tags:      map[string]int{},
		records:   map[string]*model.ClientRecord{},
		caps:      caps,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(wirecodec.CapsHeader, sim.caps)
		reply := map[string]any{"success": true}
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/inbounds/catalog"), strings.HasSuffix(r.URL.Path, "/inbounds/list"):
			sim.mu.Lock()
			list := make([]map[string]any, 0, len(sim.tags))
			for tag, id := range sim.tags {
				list = append(list, map[string]any{"id": id, "tag": tag})
			}
			sim.mu.Unlock()
			reply["obj"] = list
		case strings.HasSuffix(r.URL.Path, "/clients/add"):
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var payload ClientCreatePayload
			isProto := wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type"))
			if isProto {
				var pbReq nodepb.ClientCreateRequest
				if err := proto.Unmarshal(raw, &pbReq); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				c, _, _ := runtime.ClientFromProto(pbReq.Client)
				ids := make([]int, len(pbReq.InboundIds))
				for i, id := range pbReq.InboundIds {
					ids[i] = int(id)
				}
				payload = ClientCreatePayload{Client: c, InboundIds: ids}
			} else if err := json.Unmarshal(raw, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sim.mu.Lock()
			if isProto {
				sim.protoAdds++
			}
			sim.adds = append(sim.adds, payload)
			// Mirror receiver CreateWithContext defaulting for omitted CreatedAt/SubID.
			recClient := payload.Client
			if recClient.CreatedAt == 0 {
				recClient.CreatedAt = time.Now().UnixMilli()
			}
			if recClient.SubID == "" {
				recClient.SubID = uuid.NewString()
			}
			key := strings.ToLower(recClient.Email)
			if existing, ok := sim.records[key]; ok {
				applyClientRecordMerge(existing, recClient.ToRecord())
			} else {
				row := recClient.ToRecord()
				row.Id = sim.nextRecID
				sim.nextRecID++
				sim.records[key] = row
			}
			sim.mu.Unlock()
		case r.URL.Path == "/panel/api/clients/get":
			email := q.Get("email")
			wantID := q.Get("deleteBinding")
			sim.mu.Lock()
			row := sim.records[strings.ToLower(email)]
			if row == nil {
				reply["obj"] = map[string]any{"deleteRecordId": 0}
			} else if wantID == "" {
				reply["success"] = false
				reply["obj"] = map[string]string{"deleteBindingState": "original_identity_unavailable"}
			} else if row.ClientDeleteIdentity() != wantID {
				sim.bindMismatch++
				reply["success"] = false
				reply["obj"] = map[string]string{"deleteBindingState": "receiver_identity_mismatch"}
			} else {
				reply["obj"] = map[string]any{
					"deleteRecordId": row.Id,
					"deleteVersion":  row.ClientDeleteVersion(),
				}
			}
			sim.mu.Unlock()
		case r.Method == http.MethodDelete && r.URL.Path == "/panel/api/clients/del":
			email := q.Get("email")
			sim.mu.Lock()
			row := sim.records[strings.ToLower(email)]
			if row != nil {
				if fmt.Sprint(row.Id) != q.Get("recordId") || row.ClientDeleteVersion() != q.Get("identity") {
					sim.mu.Unlock()
					reply["success"] = false
					reply["msg"] = "bound delete mismatch"
					_ = json.NewEncoder(w).Encode(reply)
					return
				}
				delete(sim.records, strings.ToLower(email))
				sim.deletes++
				reply["obj"] = map[string]string{"deleteOutcome": "applied"}
			} else {
				reply["obj"] = map[string]string{"deleteOutcome": "verified_absent"}
			}
			sim.mu.Unlock()
		case strings.Contains(r.URL.Path, "/inbounds/update/"):
			_, _ = io.Copy(io.Discard, r.Body)
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return sim, srv
}

func TestReaddPreservesExistingCreatedAtAcrossPeersAndBoundDelete(t *testing.T) {
	modes := []struct {
		name      string
		caps      string
		readdPath string
		future    bool
	}{
		{name: "json-create-batched", caps: wirecodec.CapBoundClientDelete, readdPath: "create"},
		{name: "proto-create-batched", caps: wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf, readdPath: "create"},
		{name: "json-bulk-create-remote", caps: wirecodec.CapBoundClientDelete, readdPath: "bulkCreate"},
		{name: "proto-create-tunnel-slow", caps: wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf, readdPath: "wireguard"},
		{name: "json-create-batched-future-ts", caps: wirecodec.CapBoundClientDelete, readdPath: "create", future: true},
		{name: "proto-create-batched-future-ts", caps: wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf, readdPath: "create", future: true},
		{name: "json-bulk-create-remote-future-ts", caps: wirecodec.CapBoundClientDelete, readdPath: "bulkCreate", future: true},
		{name: "proto-create-tunnel-slow-future-ts", caps: wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf, readdPath: "wireguard", future: true},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			mgr := useTestRuntimeManager(t)
			simA, srvA := newBoundPeerSimulator(t, tc.caps)
			simB, srvB := newBoundPeerSimulator(t, tc.caps)
			nodeA := reconcileTestNode(t, srvA, "peer-a-"+tc.name, "all", nil)
			nodeB := reconcileTestNode(t, srvB, "peer-b-"+tc.name, "all", nil)
			rtA := runtime.NewRemote(nodeA, nil)
			rtB := runtime.NewRemote(nodeB, nil)
			mgr.SetRuntimeOverride(nodeA.Id, rtA)
			mgr.SetRuntimeOverride(nodeB.Id, rtB)

			ibA := nodeInbound(t, nodeA.Id, 46101, nil)
			simA.tags[ibA.Tag] = 101
			var ibB *model.Inbound
			if tc.readdPath == "wireguard" {
				ibB = &model.Inbound{
					UserId: 1, Tag: fmt.Sprintf("node-%d-wg-46102", nodeB.Id), Enable: true,
					Port: 46102, Protocol: model.WireGuard, NodeID: &nodeB.Id, OriginNodeGuid: "reported",
					Settings: `{"clients":[]}`, StreamSettings: `{}`, Sniffing: `{}`,
				}
				if err := database.GetDB().Create(ibB).Error; err != nil {
					t.Fatal(err)
				}
			} else {
				ibB = nodeInbound(t, nodeB.Id, 46102, nil)
			}
			simB.tags[ibB.Tag] = 202

			const (
				email = "SharedUser@example.test"
				subID = "shared-sub-7847"
			)
			earlierTs := int64(1700000000000)
			if tc.future {
				earlierTs = time.Now().Add(24 * time.Hour).UnixMilli()
			}
			origUUID := uuid.NewString()
			clientSvc, inboundSvc := &ClientService{}, &InboundService{}
			if _, err := clientSvc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{
				Client: model.Client{
					Email: email, ID: origUUID, SubID: subID, Enable: true, CreatedAt: earlierTs,
				},
				InboundIds: []int{ibA.Id},
			}); err != nil {
				t.Fatalf("seed create on peer A: %v", err)
			}

			// Re-add same email (lower-case variant) and matching SubID onto fresh peer B with omitted CreatedAt.
			readd := ClientCreatePayload{
				Client:     model.Client{Email: strings.ToLower(email), SubID: subID, Enable: true},
				InboundIds: []int{ibB.Id},
			}
			switch tc.readdPath {
			case "bulkCreate":
				res, _, err := clientSvc.BulkCreate(inboundSvc, []ClientCreatePayload{readd})
				if err != nil || res.Created != 1 {
					t.Fatalf("BulkCreate re-add on peer B: created=%d skipped=%+v err=%v", res.Created, res.Skipped, err)
				}
			default:
				if _, err := clientSvc.CreateWithContext(t.Context(), inboundSvc, &readd); err != nil {
					t.Fatalf("CreateWithContext re-add on peer B: %v", err)
				}
			}

			masterRec := lookupClientRecord(t, email)
			if masterRec.CreatedAt != earlierTs {
				t.Fatalf("master CreatedAt = %d, want %d", masterRec.CreatedAt, earlierTs)
			}
			savedB, ok := settingsClient(t, ibB.Id, email)
			if !ok {
				t.Fatal("client missing from peer B inbound settings")
			}
			if savedB.CreatedAt != earlierTs || savedB.Email != email {
				t.Fatalf("peer B settings client = (%q, %d), want (%q, %d)", savedB.Email, savedB.CreatedAt, email, earlierTs)
			}
			simB.mu.Lock()
			recB := simB.records[strings.ToLower(email)]
			var sentB ClientCreatePayload
			if len(simB.adds) > 0 {
				sentB = simB.adds[len(simB.adds)-1]
			}
			protoAdds := simB.protoAdds
			simB.mu.Unlock()
			if strings.Contains(tc.caps, wirecodec.CapProtobuf) && protoAdds == 0 {
				t.Fatal("expected protobuf AddClient request on protobuf-capable peer B")
			}
			if sentB.Client.CreatedAt != earlierTs {
				t.Fatalf("peer B transmitted CreatedAt = %d, want %d", sentB.Client.CreatedAt, earlierTs)
			}
			if recB == nil || recB.CreatedAt != earlierTs || recB.ClientDeleteIdentity() != masterRec.ClientDeleteIdentity() {
				t.Fatalf("peer B receiver record diverged: got=%+v wantCreatedAt=%d wantDigest=%s",
					recB, earlierTs, masterRec.ClientDeleteIdentity())
			}

			// Verify peer A stayed untouched.
			simA.mu.Lock()
			recA := simA.records[strings.ToLower(email)]
			simA.mu.Unlock()
			if recA == nil || recA.CreatedAt != earlierTs || recA.UUID != origUUID {
				t.Fatalf("peer A record changed unexpectedly: %+v", recA)
			}

			// Permanently delete and verify bound deletion settles cleanly on BOTH peers.
			if err := database.GetDB().Model(&model.Node{}).Where("id IN ?", []int{nodeA.Id, nodeB.Id}).Update("status", "offline").Error; err != nil {
				t.Fatal(err)
			}
			if _, err := clientSvc.Delete(inboundSvc, masterRec.Id, false); err != nil {
				t.Fatalf("permanent Delete: %v", err)
			}
			if err := database.GetDB().Model(&model.Node{}).Where("id IN ?", []int{nodeA.Id, nodeB.Id}).Update("status", "online").Error; err != nil {
				t.Fatal(err)
			}
			for _, pair := range []struct {
				name string
				node *model.Node
				rt   *runtime.Remote
				sim  *boundPeerSimulator
			}{
				{"peerA", nodeA, rtA, simA},
				{"peerB", nodeB, rtB, simB},
			} {
				if err := deliverNodeClientDeletes(t.Context(), pair.node.Id, pair.rt, nodeMoveFences{}); err != nil {
					t.Fatalf("deliverNodeClientDeletes(%s): %v", pair.name, err)
				}
				pair.sim.mu.Lock()
				mismatch := pair.sim.bindMismatch
				remaining := pair.sim.records[strings.ToLower(email)]
				pair.sim.mu.Unlock()
				if mismatch != 0 || remaining != nil {
					t.Fatalf("%s delete did not settle: mismatches=%d remaining=%+v", pair.name, mismatch, remaining)
				}
			}
			var pending int64
			if err := database.GetDB().Model(&model.NodePendingClientDelete{}).Count(&pending).Error; err != nil || pending != 0 {
				t.Fatalf("pending deletes left = %d (err=%v), want 0", pending, err)
			}
		})
	}

	// Brand-new client fanned out across local + remote + tunnel peers gets ONE single CreatedAt.
	t.Run("new-client-mixed-fanout-single-timestamp", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		mgr := useTestRuntimeManager(t)
		simA, srvA := newBoundPeerSimulator(t, wirecodec.CapBoundClientDelete+","+wirecodec.CapProtobuf)
		simB, srvB := newBoundPeerSimulator(t, wirecodec.CapBoundClientDelete)
		nodeA := reconcileTestNode(t, srvA, "fanout-a", "all", nil)
		nodeB := reconcileTestNode(t, srvB, "fanout-b", "all", nil)
		mgr.SetRuntimeOverride(nodeA.Id, runtime.NewRemote(nodeA, nil))
		mgr.SetRuntimeOverride(nodeB.Id, runtime.NewRemote(nodeB, nil))

		ibLocal := mkInbound(t, 46151, model.VLESS, `{"clients":[]}`)
		ibRemoteA := nodeInbound(t, nodeA.Id, 46152, nil)
		ibRemoteB := &model.Inbound{
			UserId: 1, Tag: fmt.Sprintf("node-%d-wg-46153", nodeB.Id), Enable: true,
			Port: 46153, Protocol: model.WireGuard, NodeID: &nodeB.Id, OriginNodeGuid: "reported",
			Settings: `{"clients":[]}`, StreamSettings: `{}`, Sniffing: `{}`,
		}
		if err := database.GetDB().Create(ibRemoteB).Error; err != nil {
			t.Fatal(err)
		}
		simA.tags[ibRemoteA.Tag] = 601
		simB.tags[ibRemoteB.Tag] = 602

		const email = "FanoutNew@example.test"
		clientSvc, inboundSvc := &ClientService{}, &InboundService{}
		if _, err := clientSvc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: email, Enable: true},
			InboundIds: []int{ibLocal.Id, ibRemoteA.Id, ibRemoteB.Id},
		}); err != nil {
			t.Fatalf("mixed new CreateWithContext: %v", err)
		}
		rec := lookupClientRecord(t, email)
		for _, ibID := range []int{ibLocal.Id, ibRemoteA.Id, ibRemoteB.Id} {
			c, ok := settingsClient(t, ibID, email)
			if !ok || c.CreatedAt <= 0 || c.CreatedAt != rec.CreatedAt {
				t.Fatalf("inbound %d CreatedAt = (%d, ok=%t), want master=%d", ibID, c.CreatedAt, ok, rec.CreatedAt)
			}
		}
		for name, sim := range map[string]*boundPeerSimulator{"peerA": simA, "peerB": simB} {
			sim.mu.Lock()
			peerRec := sim.records[strings.ToLower(email)]
			sim.mu.Unlock()
			if peerRec == nil || peerRec.CreatedAt != rec.CreatedAt || peerRec.ClientDeleteIdentity() != rec.ClientDeleteIdentity() {
				t.Fatalf("%s diverged on new mixed fanout: got=%+v want=%d", name, peerRec, rec.CreatedAt)
			}
		}
	})
}

func TestReceiverOlderTimestampDoesNotSpreadDriftAcrossPathsAndRelay(t *testing.T) {
	const (
		olderReceiverTs  = int64(1600000000000)
		upstreamMasterTs = int64(1750000000000)
		email            = "DriftGuard@example.test"
		subID            = "sub-drift-guard"
	)

	// 1. Real receiver persistence across batched Create, direct AddInboundClient, and queued tunnel slow-add.
	for _, path := range []string{"batched-create", "direct-add", "queued-tunnel-add"} {
		t.Run("receiver-"+path, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			inboundSvc := &InboundService{}
			localSvc := &ClientService{}
			receiverSvc := &ClientService{FromNodeSync: true}

			// Seed receiver independently with an older canonical record and no membership on target inbound.
			seedIb := mkInbound(t, 46201, model.VLESS, `{"clients":[]}`)
			origUUID := uuid.NewString()
			if _, err := localSvc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, ID: origUUID, SubID: subID, Enable: true, CreatedAt: olderReceiverTs},
				InboundIds: []int{seedIb.Id},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := localSvc.DetachByEmail(inboundSvc, seedIb.Id, email); err != nil {
				t.Fatal(err)
			}
			if rec := lookupClientRecord(t, email); rec.CreatedAt != olderReceiverTs {
				t.Fatalf("seeded receiver record CreatedAt = %d, want %d", rec.CreatedAt, olderReceiverTs)
			}

			var targetIb *model.Inbound
			if path == "queued-tunnel-add" {
				targetIb = mkInbound(t, 46202, model.WireGuard, `{"clients":[]}`)
			} else {
				targetIb = mkInbound(t, 46202, model.VLESS, `{"clients":[]}`)
			}

			switch path {
			case "batched-create":
				if _, err := receiverSvc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: email, ID: origUUID, SubID: subID, Enable: true, CreatedAt: upstreamMasterTs},
					InboundIds: []int{targetIb.Id},
				}); err != nil {
					t.Fatalf("receiver batched CreateWithContext: %v", err)
				}
			case "direct-add":
				raw := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"subId":%q,"enable":true,"created_at":%d}]}`,
					origUUID, email, subID, upstreamMasterTs)
				if _, err := receiverSvc.AddInboundClient(inboundSvc, &model.Inbound{Id: targetIb.Id, Settings: raw}); err != nil {
					t.Fatalf("receiver AddInboundClient: %v", err)
				}
			case "queued-tunnel-add":
				var q queuedClientCreate
				raw := fmt.Sprintf(`{"clients":[{"email":%q,"subId":%q,"enable":true,"created_at":%d}]}`,
					email, subID, upstreamMasterTs)
				if _, err := receiverSvc.addInboundClient(inboundSvc, &model.Inbound{Id: targetIb.Id, Settings: raw}, false, &q, nil); err != nil {
					t.Fatalf("receiver queued tunnel addInboundClient: %v", err)
				}
			}

			// Receiver's new Settings membership retains upstream master timestamp; old canonical stays untouched.
			saved, ok := settingsClient(t, targetIb.Id, email)
			if !ok || saved.CreatedAt != upstreamMasterTs {
				t.Fatalf("receiver %s settings = (%+v, ok=%t), want upstream CreatedAt=%d", path, saved, ok, upstreamMasterTs)
			}
			if rec := lookupClientRecord(t, email); rec.CreatedAt != olderReceiverTs {
				t.Fatalf("receiver %s canonical CreatedAt = %d, want preserved older=%d", path, rec.CreatedAt, olderReceiverTs)
			}

			// Verify same-origin local re-add still reuses olderReceiverTs as intended.
			localIb := mkInbound(t, 46203, model.VLESS, `{"clients":[]}`)
			if _, err := localSvc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, SubID: subID, Enable: true},
				InboundIds: []int{localIb.Id},
			}); err != nil {
				t.Fatalf("local same-origin re-add: %v", err)
			}
			if localSaved, ok := settingsClient(t, localIb.Id, email); !ok || localSaved.CreatedAt != olderReceiverTs {
				t.Fatalf("local re-add settings = (%+v, ok=%t), want reused older=%d", localSaved, ok, olderReceiverTs)
			}
		})
	}

	// 2. Relay delivery (FromNodeSync=true -> downstream remote node) in JSON and Protobuf modes.
	for _, tc := range []struct {
		name string
		caps string
	}{
		{"json", wirecodec.CapBoundClientDelete},
		{"protobuf", wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf},
	} {
		t.Run("relay-"+tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			mgr := useTestRuntimeManager(t)
			simDown, srvDown := newBoundPeerSimulator(t, tc.caps)
			downNode := reconcileTestNode(t, srvDown, "relay-down-"+tc.name, "all", nil)
			mgr.SetRuntimeOverride(downNode.Id, runtime.NewRemote(downNode, nil))

			inboundSvc := &InboundService{}
			localSvc := &ClientService{}
			relaySvc := &ClientService{FromNodeSync: true}

			// Seed relay with an older canonical record and no membership on the downstream inbound.
			localSeed := mkInbound(t, 46211, model.VLESS, `{"clients":[]}`)
			origUUID := uuid.NewString()
			if _, err := localSvc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, ID: origUUID, SubID: subID, Enable: true, CreatedAt: olderReceiverTs},
				InboundIds: []int{localSeed.Id},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := localSvc.DetachByEmail(inboundSvc, localSeed.Id, email); err != nil {
				t.Fatal(err)
			}

			downIb := nodeInbound(t, downNode.Id, 46212, nil)
			simDown.tags[downIb.Tag] = 501
			if _, err := relaySvc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, ID: origUUID, SubID: subID, Enable: true, CreatedAt: upstreamMasterTs},
				InboundIds: []int{downIb.Id},
			}); err != nil {
				t.Fatalf("relay CreateWithContext: %v", err)
			}

			savedDown, ok := settingsClient(t, downIb.Id, email)
			if !ok || savedDown.CreatedAt != upstreamMasterTs {
				t.Fatalf("relay stored downstream settings CreatedAt = %d (ok=%t), want %d", savedDown.CreatedAt, ok, upstreamMasterTs)
			}
			if rec := lookupClientRecord(t, email); rec.CreatedAt != olderReceiverTs {
				t.Fatalf("relay canonical CreatedAt = %d, want preserved older=%d", rec.CreatedAt, olderReceiverTs)
			}
			simDown.mu.Lock()
			var sent ClientCreatePayload
			if len(simDown.adds) > 0 {
				sent = simDown.adds[len(simDown.adds)-1]
			}
			protoHits := simDown.protoAdds
			recDown := simDown.records[strings.ToLower(email)]
			simDown.mu.Unlock()
			if strings.Contains(tc.caps, wirecodec.CapProtobuf) && protoHits == 0 {
				t.Fatal("expected protobuf relay delivery")
			}
			if sent.Client.CreatedAt != upstreamMasterTs || recDown == nil || recDown.CreatedAt != upstreamMasterTs {
				t.Fatalf("downstream received (%d, rec=%+v), want upstream=%d", sent.Client.CreatedAt, recDown, upstreamMasterTs)
			}
		})
	}
}
