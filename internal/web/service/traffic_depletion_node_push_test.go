package service

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type hangingUpdateRuntime struct {
	fakeNodeRuntime
	entered chan struct{}
	release chan struct{}
}

func (h *hangingUpdateRuntime) UpdateInbound(ctx context.Context, _, _ *model.Inbound) error {
	h.updateInbound.Add(1)
	select {
	case h.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.release:
		return nil
	}
}

func seedDepletedNodeClient(t *testing.T, nodeID, port int) {
	t.Helper()
	client := model.Client{Email: fmt.Sprintf("spent-%d", port), Enable: true}
	ib := nodeInbound(t, nodeID, port, []model.Client{client})
	if err := database.GetDB().Create(&xray.ClientTraffic{
		InboundId: ib.Id, Email: client.Email, Enable: true, Up: 100, Total: 100,
	}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
}

// A depletion wave used to push every node inbound on the serial writer, one by
// one with no deadline, so a hanging node froze traffic accounting and client edits.
func TestTrafficDisableNodePushLeavesWriterFreeAndGivesUp(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	setupConflictDB(t)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	nodeID, _ := setupNodeRuntime(t)
	hanging := &hangingUpdateRuntime{entered: make(chan struct{}, 1), release: make(chan struct{})}
	runtime.GetManager().SetRuntimeOverride(nodeID, hanging)
	seedDepletedNodeClient(t, nodeID, 46311)
	seedDepletedNodeClient(t, nodeID, 46313)

	returned := make(chan error, 1)
	t.Cleanup(func() {
		close(hanging.release)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Join the producer before waiting for work it may have dispatched.
		select {
		case <-returned:
		case <-ctx.Done():
			t.Errorf("join AddTraffic: %v", ctx.Err())
			return
		}
		if err := WaitRemoteDepletionDispatch(ctx); err != nil {
			t.Errorf("join remote depletion dispatch: %v", err)
		}
	})
	go func() {
		defer close(returned)
		_, _, err := (&InboundService{}).AddTraffic(nil, nil)
		returned <- err
	}()
	select {
	case <-hanging.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("depleted node client was never pushed to its node")
	}

	writerCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := submitTrafficWriteContext(writerCtx, func() error { return nil }, false); err != nil {
		t.Fatalf("traffic write while node push hangs: %v", err)
	}

	// Two hanging pushes: one at a time they would take twice the push timeout.
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("AddTraffic: %v", err)
		}
	case <-time.After(nodeClientPushTimeout * 3 / 2):
		t.Fatal("AddTraffic kept waiting on hanging node pushes past one push timeout")
	}
}

func TestTrafficDisableSkipsOfflineNodePushButMarksDirty(t *testing.T) {
	setupConflictDB(t)
	nodeID, fake := setupNodeRuntime(t)
	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", nodeID).Update("status", "offline").Error; err != nil {
		t.Fatalf("mark node offline: %v", err)
	}
	seedDepletedNodeClient(t, nodeID, 46312)

	if _, _, err := (&InboundService{}).AddTraffic(nil, nil); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}
	if got := fake.updateInbound.Load(); got != 0 {
		t.Fatalf("UpdateInbound calls to an offline node = %d, want 0", got)
	}
	if _, _, dirty, _, err := (&NodeService{}).NodeSyncState(nodeID); err != nil || !dirty {
		t.Fatalf("node dirty = %v (err %v), want true so reconcile applies the disable", dirty, err)
	}
}

// A receiver that delays cutoff acknowledgement must leave traffic polling free.
func TestTrafficDisableNodeRestartDoesNotBlockTrafficPoll(t *testing.T) {
	setupConflictDB(t)
	setRestartOnClientDisable(t, false)
	if err := (&SettingService{}).saveSetting("restartXrayOnClientDepleted", "true"); err != nil {
		t.Fatal(err)
	}
	nodeID, _ := setupNodeRuntime(t)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			fmt.Fprint(w, `{"success":true,"obj":[]}`)
		case "/panel/api/server/dropDepletedSessions":
			entered <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
				fmt.Fprint(w, `{"success":true}`)
			}
		default:
			t.Errorf("unexpected depletion request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(receiver.Close)
	t.Cleanup(func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := WaitRemoteDepletionDispatch(ctx); err != nil {
			t.Errorf("join remote depletion dispatch: %v", err)
		}
	})
	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", nodeID).
		Updates(map[string]any{
			"scheme": "http", "port": receiver.Listener.Addr().(*net.TCPAddr).Port,
			"allow_private_address": true, "guid": "cutoff-receiver",
		}).Error; err != nil {
		t.Fatal(err)
	}
	seedDepletedNodeClient(t, nodeID, 46314)

	returned := make(chan error, 1)
	go func() {
		_, _, err := (&InboundService{}).AddTraffic(nil, nil)
		returned <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("node never received a cutoff after its client was disabled")
	}
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("AddTraffic: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AddTraffic waited on a hanging node restart")
	}
}
