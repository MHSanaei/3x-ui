package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

const (
	resetLostOn  = `{"clients":[{"email":"reset-lost","totalGB":100,"enable":true}]}`
	resetLostOff = `{"clients":[{"email":"reset-lost","totalGB":100,"enable":false}]}`
)

// seedLatchedNodeClient leaves reset-lost depleted and latched off on the
// master by its node's own usage, as a real node sync does.
func seedLatchedNodeClient(t *testing.T, svc *InboundService) (*gorm.DB, *model.Inbound) {
	t.Helper()
	db := initTrafficTestDB(t)
	createNodeInboundWithClient(t, db, 1, "n1-in", 41901, "reset-lost")
	syncNodeWithSettings(t, svc, 1, "n1-in", resetLostOn, xray.ClientTraffic{Email: "reset-lost", Up: 10, Down: 10, Total: 100, Enable: true})
	syncNodeWithSettings(t, svc, 1, "n1-in", resetLostOff, xray.ClientTraffic{Email: "reset-lost", Up: 60, Down: 60, Total: 100, Enable: false})
	if got := readTraffic(t, db, "reset-lost"); got.Enable {
		t.Fatal("setup: the depleted client should be latched off")
	}
	var ib model.Inbound
	if err := db.Where("tag = ?", "n1-in").First(&ib).Error; err != nil {
		t.Fatalf("load inbound: %v", err)
	}
	return db, &ib
}

// A reset the node never received leaves its old counters, so the node keeps
// switching the client off; the master must not adopt that verdict.
func TestNodeResetNotDeliveredDoesNotRedisableClient(t *testing.T) {
	resets := []struct {
		name string
		run  func(svc *InboundService, ib *model.Inbound) error
	}{
		{"single", func(svc *InboundService, ib *model.Inbound) error {
			_, err := svc.ResetClientTraffic(ib.Id, "reset-lost")
			return err
		}},
		{"bulk", func(svc *InboundService, _ *model.Inbound) error {
			_, err := (&ClientService{}).BulkResetTraffic(svc, []string{"reset-lost"})
			return err
		}},
		{"inbound", func(svc *InboundService, ib *model.Inbound) error {
			_, err := (&ClientService{}).ResetAllClientTrafficsFor(svc, ib.Id, ResetByHand)
			return err
		}},
		{"all", func(*InboundService, *model.Inbound) error {
			_, err := (&ClientService{}).ResetAllTraffics()
			return err
		}},
	}
	for _, reset := range resets {
		t.Run(reset.name, func(t *testing.T) {
			svc := &InboundService{}
			db, ib := seedLatchedNodeClient(t, svc)
			if err := reset.run(svc, ib); err != nil {
				t.Fatalf("reset: %v", err)
			}
			syncNodeWithSettings(t, svc, 1, "n1-in", resetLostOff, xray.ClientTraffic{Email: "reset-lost", Up: 60, Down: 60, Total: 100, Enable: false})
			got := readTraffic(t, db, "reset-lost")
			if !got.Enable || got.Up+got.Down != 0 {
				t.Fatalf("after reset: enable=%v used=%d, want enabled at 0 — the undelivered reset re-disabled it", got.Enable, got.Up+got.Down)
			}
		})
	}
}

// resetRecordingRuntime is a node that accepts per-client resets unless failing.
type resetRecordingRuntime struct {
	fakeNodeRuntime
	mu   sync.Mutex
	fail bool
	got  []string
}

func (r *resetRecordingRuntime) ResetClientTraffic(_ context.Context, _ *model.Inbound, email string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return errors.New("node unreachable")
	}
	r.got = append(r.got, email)
	return nil
}

func (r *resetRecordingRuntime) delivered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

func pendingResetEmails(t *testing.T, nodeID int) []string {
	t.Helper()
	var emails []string
	if err := database.GetDB().Model(&model.NodePendingReset{}).Where("node_id = ?", nodeID).
		Order("email").Pluck("email", &emails).Error; err != nil {
		t.Fatalf("read pending resets: %v", err)
	}
	return emails
}

func setupRecordingNode(t *testing.T, fail bool) (int, *resetRecordingRuntime, *model.Inbound) {
	t.Helper()
	setupBulkDB(t)
	mgr := useTestRuntimeManager(t)
	node := &model.Node{Name: "reset-node", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	rec := &resetRecordingRuntime{fail: fail}
	mgr.SetRuntimeOverride(node.Id, rec)
	ib := nodeInbound(t, node.Id, 41911, []model.Client{{Email: "reset-lost", ID: "11111111-1111-1111-1111-1111111111aa", Enable: true}})
	if err := (&InboundService{}).AddClientStat(database.GetDB(), ib.Id, &model.Client{Email: "reset-lost", Enable: true}); err != nil {
		t.Fatalf("AddClientStat: %v", err)
	}
	return node.Id, rec, ib
}

// A reachable node gets the reset right after the master commits it.
func TestNodeResetDeliveredRightAway(t *testing.T) {
	resets := []struct {
		name string
		run  func(svc *InboundService, ib *model.Inbound) error
	}{
		{"single", func(svc *InboundService, ib *model.Inbound) error {
			_, err := svc.ResetClientTraffic(ib.Id, "reset-lost")
			return err
		}},
		{"bulk", func(svc *InboundService, _ *model.Inbound) error {
			_, err := (&ClientService{}).BulkResetTraffic(svc, []string{"reset-lost"})
			return err
		}},
		{"inbound", func(svc *InboundService, ib *model.Inbound) error {
			_, err := (&ClientService{}).ResetAllClientTrafficsFor(svc, ib.Id, ResetByHand)
			return err
		}},
		{"all", func(*InboundService, *model.Inbound) error {
			_, err := (&ClientService{}).ResetAllTraffics()
			return err
		}},
	}
	for _, reset := range resets {
		t.Run(reset.name, func(t *testing.T) {
			nodeID, rec, ib := setupRecordingNode(t, false)
			if err := reset.run(&InboundService{}, ib); err != nil {
				t.Fatalf("reset: %v", err)
			}
			if got := rec.delivered(); !slices.Equal(got, []string{"reset-lost"}) {
				t.Fatalf("node received resets %v, want [reset-lost]", got)
			}
			if left := pendingResetEmails(t, nodeID); len(left) != 0 {
				t.Fatalf("delivered reset still queued: %v", left)
			}
		})
	}
}

// bulkResetRuntime also takes a batch in one call.
type bulkResetRuntime struct {
	resetRecordingRuntime
	batches [][]string
}

func (b *bulkResetRuntime) ResetClientTraffics(_ context.Context, emails []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.batches = append(b.batches, slices.Clone(emails))
	return nil
}

// hostNodeClients attaches the clients to an inbound of the node, as an owed reset needs.
func hostNodeClients(t *testing.T, nodeID, port int, emails ...string) {
	t.Helper()
	clients := make([]model.Client, len(emails))
	for i, email := range emails {
		clients[i] = model.Client{Email: email, ID: fmt.Sprintf("33333333-3333-3333-3333-%012d", i), SubID: "sub-" + email, Enable: true}
	}
	nodeInbound(t, nodeID, port, clients)
}

// Above the per-client push threshold a backlog goes out as one bulk request,
// not one round-trip per client.
func TestNodeResetBacklogUsesBulkRequest(t *testing.T) {
	setupBulkDB(t)
	const nodeID = 7
	rows := make([]model.NodePendingReset, nodeBulkPushThreshold+1)
	emails := make([]string, len(rows))
	for i := range rows {
		emails[i] = fmt.Sprintf("owed-%02d", i)
		rows[i] = model.NodePendingReset{NodeId: nodeID, Email: emails[i], QueuedAt: 1}
	}
	hostNodeClients(t, nodeID, 41913, emails...)
	if err := database.GetDB().Create(&rows).Error; err != nil {
		t.Fatalf("seed pending resets: %v", err)
	}
	rt := &bulkResetRuntime{}
	if err := (&InboundService{}).DeliverNodeResets(context.Background(), nodeID, rt); err != nil {
		t.Fatalf("DeliverNodeResets: %v", err)
	}
	if len(rt.batches) != 1 || len(rt.batches[0]) != len(rows) || len(rt.delivered()) != 0 {
		t.Fatalf("bulk batches %d (first %d emails), per-client calls %d; want one batch of %d",
			len(rt.batches), len(rt.batches[0]), len(rt.delivered()), len(rows))
	}
	if left := pendingResetEmails(t, nodeID); len(left) != 0 {
		t.Fatalf("delivered backlog still queued: %d rows", len(left))
	}
}

func TestNodeResetBatchSettlementPreservesRequeuedRows(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	rows := []model.NodePendingReset{
		{NodeId: 7, Email: "requeued", QueuedAt: 1},
		{NodeId: 7, Email: "settled", QueuedAt: 2},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NodePendingReset{}).Where("id = ?", rows[0].Id).
		UpdateColumn("queued_at", rows[1].QueuedAt).Error; err != nil {
		t.Fatal(err)
	}
	if err := settleNodeResets(db, 7, rows); err != nil {
		t.Fatal(err)
	}
	if left := pendingResetEmails(t, 7); !slices.Equal(left, []string{"requeued"}) {
		t.Fatalf("queued resets = %v, want only the requeued reset", left)
	}
}

// slowNode answers one reset per round, then ends the round's context on the
// next request, and refuses that of a client it does not know.
type slowNode struct {
	fakeNodeRuntime
	knows  string
	down   bool
	left   int
	cancel context.CancelFunc
	taken  []string
}

func (n *slowNode) ResetClientTraffic(ctx context.Context, _ *model.Inbound, email string) error {
	if n.down {
		return errors.New("node unreachable")
	}
	if n.left--; n.left < 0 {
		if n.cancel != nil {
			n.cancel()
		}
		return ctx.Err()
	}
	if email != n.knows {
		return errors.New("record not found")
	}
	n.taken = append(n.taken, email)
	return nil
}

// A node never gets an inbound that was created switched off. The scheduled resets of its clients stood at
// the head of the queue for good, and used up every round's time before those of clients the node serves.
func TestScheduledResetsOfClientsTheNodeNeverHad(t *testing.T) {
	for _, tc := range []struct {
		name string
		// shared is whether the clients are on an inbound the node has taken, but not on it yet.
		shared bool
	}{{"on an inbound it never took", false}, {"on an inbound it has", true}} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			db := database.GetDB()
			node := &model.Node{Name: "n", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online"}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			rt := &slowNode{knows: "served", down: true}
			useTestRuntimeManager(t).SetRuntimeOverride(node.Id, rt)
			absent := []model.Client{
				{Email: "absent-1", ID: "33333333-3333-3333-3333-333333333331", SubID: "a1", Enable: true},
				{Email: "absent-2", ID: "33333333-3333-3333-3333-333333333332", SubID: "a2", Enable: true},
			}
			off := nodeInbound(t, node.Id, 41911, absent)
			if !tc.shared {
				if err := db.Model(off).UpdateColumn("origin_node_guid", "").Error; err != nil {
					t.Fatal(err)
				}
			}
			on := nodeInbound(t, node.Id, 41912, []model.Client{{Email: "served", ID: oursUUID, SubID: "s", Enable: true}})
			svc := &InboundService{}
			if _, err := (&ClientService{}).ResetAllClientTrafficsFor(svc, off.Id, ResetOnSchedule); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ResetClientTraffic(on.Id, "served"); err != nil {
				t.Fatal(err)
			}
			rt.down = false
			for range 3 {
				rt.left = 1
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				rt.cancel = cancel
				_ = svc.DeliverNodeResets(ctx, node.Id, rt)
				cancel()
				rt.cancel = nil
			}
			if !slices.Contains(rt.taken, "served") {
				t.Fatalf("the served client was never reset; still owed: %v", pendingResetEmails(t, node.Id))
			}
			if owed := pendingResetEmails(t, node.Id); tc.shared != (len(owed) == len(absent)) {
				t.Fatalf("resets still owed = %v", owed)
			}
		})
	}
}

// An unreachable node keeps the reset queued until a later delivery lands.
func TestNodeResetReplayedAfterFailure(t *testing.T) {
	nodeID, rec, ib := setupRecordingNode(t, true)
	if _, err := (&InboundService{}).ResetClientTraffic(ib.Id, "reset-lost"); err != nil {
		t.Fatalf("ResetClientTraffic: %v", err)
	}
	if left := pendingResetEmails(t, nodeID); !slices.Equal(left, []string{"reset-lost"}) {
		t.Fatalf("pending after failed delivery = %v, want [reset-lost]", left)
	}

	rec.mu.Lock()
	rec.fail = false
	rec.mu.Unlock()
	if err := (&InboundService{}).DeliverNodeResets(context.Background(), nodeID, rec); err != nil {
		t.Fatalf("DeliverNodeResets: %v", err)
	}
	if got := rec.delivered(); !slices.Equal(got, []string{"reset-lost"}) {
		t.Fatalf("node received resets %v, want [reset-lost]", got)
	}
	if left := pendingResetEmails(t, nodeID); len(left) != 0 {
		t.Fatalf("delivered reset still queued: %v", left)
	}
}

// slowResetRuntime holds each reset until a second one arrives or a short
// timeout passes, so two unserialized deliveries both reach the node.
type slowResetRuntime struct {
	resetRecordingRuntime
	calls atomic.Int32
	both  chan struct{}
}

func (r *slowResetRuntime) ResetClientTraffic(ctx context.Context, ib *model.Inbound, email string) error {
	if r.calls.Add(1) == 2 {
		close(r.both)
	}
	select {
	case <-r.both:
	case <-time.After(300 * time.Millisecond):
	}
	return r.resetRecordingRuntime.ResetClientTraffic(ctx, ib, email)
}

// The sync job and a reset's own delivery can run at once; the node must still
// get each owed reset once, or usage made in between is wiped a second time.
func TestConcurrentNodeResetDeliveriesSendOnce(t *testing.T) {
	setupBulkDB(t)
	const nodeID = 9
	hostNodeClients(t, nodeID, 41914, "once")
	if err := database.GetDB().Create(&model.NodePendingReset{NodeId: nodeID, Email: "once", QueuedAt: 1}).Error; err != nil {
		t.Fatalf("seed pending reset: %v", err)
	}
	rt := &slowResetRuntime{both: make(chan struct{})}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := (&InboundService{}).DeliverNodeResets(context.Background(), nodeID, rt); err != nil {
				t.Errorf("DeliverNodeResets: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := rt.delivered(); !slices.Equal(got, []string{"once"}) {
		t.Fatalf("node received resets %v, want exactly [once]", got)
	}
}

// selectiveResetRuntime refuses the resets of the emails in refuse.
type selectiveResetRuntime struct {
	resetRecordingRuntime
	refuse map[string]bool
}

func (r *selectiveResetRuntime) ResetClientTraffic(ctx context.Context, ib *model.Inbound, email string) error {
	if r.refuse[email] {
		return errors.New("refused")
	}
	return r.resetRecordingRuntime.ResetClientTraffic(ctx, ib, email)
}

// One reset the node never accepts must not hold back the ones queued after it, nor
// have the ones before it re-sent (each re-send wipes the usage made in between).
func TestNodeResetsSettleEachClientOnItsOwn(t *testing.T) {
	nodeID, _, _ := setupRecordingNode(t, false)
	hostNodeClients(t, nodeID, 41915, "a", "stuck", "c")
	now := time.Now().UnixNano()
	for i, email := range []string{"a", "stuck", "c"} {
		if err := database.GetDB().Create(&model.NodePendingReset{NodeId: nodeID, Email: email, QueuedAt: now + int64(i)}).Error; err != nil {
			t.Fatalf("queue %s: %v", email, err)
		}
	}
	rt := &selectiveResetRuntime{refuse: map[string]bool{"stuck": true}}
	for range 2 {
		_ = (&InboundService{}).DeliverNodeResets(context.Background(), nodeID, rt)
	}
	if got := rt.delivered(); !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("node received %v, want a and c once each", got)
	}
	if left := pendingResetEmails(t, nodeID); !slices.Equal(left, []string{"stuck"}) {
		t.Fatalf("still queued: %v, want only the refused reset", left)
	}
}

// neverAnswering lets every reset of a client called stuck run into the end of its context.
type neverAnswering struct{ bulkResetRuntime }

func (r *neverAnswering) ResetClientTraffic(ctx context.Context, ib *model.Inbound, email string) error {
	if strings.HasPrefix(email, "stuck") {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.bulkResetRuntime.ResetClientTraffic(ctx, ib, email)
}

func (r *neverAnswering) ResetClientTraffics(ctx context.Context, emails []string) error {
	if strings.HasPrefix(emails[0], "stuck") {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.bulkResetRuntime.ResetClientTraffics(ctx, emails)
}

// A reset that takes up the whole time of a delivery must not be first in line for the next one too.
func TestAResetThatTimesOutLetsTheNextOnesPass(t *testing.T) {
	for name, count := range map[string]int{"one by one": 1, "in bulk": nodeBulkPushThreshold + 1} {
		t.Run(name, func(t *testing.T) {
			nodeID, _, _ := setupRecordingNode(t, false)
			var emails, waiting []string
			var rows []model.NodePendingReset
			// The two kinds go out in calls of their own.
			for _, kind := range []string{"stuck", "waiting"} {
				for i := range count {
					email := fmt.Sprintf("%s-%02d", kind, i)
					emails = append(emails, email)
					rows = append(rows, model.NodePendingReset{NodeId: nodeID, Email: email, QueuedAt: int64(len(rows) + 1), OnSchedule: kind == "waiting"})
				}
			}
			hostNodeClients(t, nodeID, 41916, emails...)
			if err := database.GetDB().Create(&rows).Error; err != nil {
				t.Fatal(err)
			}
			rt := &neverAnswering{}
			for range 2 {
				ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
				if err := (&InboundService{}).DeliverNodeResets(ctx, nodeID, rt); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("delivery ended with %v", err)
				}
				cancel()
			}
			waiting = emails[count:]
			got := append(rt.delivered(), slices.Concat(rt.batches...)...)
			if !slices.Equal(got, waiting) {
				t.Fatalf("the node was sent %v, want %v once", got, waiting)
			}
			if left := pendingResetEmails(t, nodeID); len(left) != count || !strings.HasPrefix(left[0], "stuck") {
				t.Fatalf("still queued: %v, want what the node never answered", left)
			}
		})
	}
}

type neverAnsweringInbound struct {
	fakeNodeRuntime
	reset []string
}

func (r *neverAnsweringInbound) ResetInboundTraffic(ctx context.Context, ib *model.Inbound) error {
	if ib.Tag == "stuck" {
		<-ctx.Done()
		return ctx.Err()
	}
	r.reset = append(r.reset, ib.Tag)
	return nil
}

func TestAnInboundResetThatTimesOutLetsTheNextOnePass(t *testing.T) {
	nodeID, _, _ := setupRecordingNode(t, false)
	for i, tag := range []string{"stuck", "waiting"} {
		ib := nodeInbound(t, nodeID, 41917+i, nil)
		if err := database.GetDB().Model(ib).Update("tag", tag).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.NodePendingInboundReset{InboundId: ib.Id, NodeId: nodeID, QueuedAt: int64(i + 1)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	rt := &neverAnsweringInbound{}
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		if err := (&InboundService{}).DeliverNodeResets(ctx, nodeID, rt); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("delivery ended with %v", err)
		}
		cancel()
	}
	if !slices.Equal(rt.reset, []string{"waiting"}) {
		t.Fatalf("the node reset %v, want the inbound behind the stuck one", rt.reset)
	}
}

// stallingResetRuntime never answers a reset until its context ends or its test is over.
type stallingResetRuntime struct {
	fakeNodeRuntime
	started  chan struct{}
	testOver chan struct{}
}

func (r *stallingResetRuntime) ResetClientTraffic(ctx context.Context, _ *model.Inbound, _ string) error {
	close(r.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.testOver:
		return errors.New("test over")
	}
}

// A node relays its master's reset to its own sub-nodes inline; one silent sub-node must
// not hold that request until the master times out and sends the reset again.
func TestNodeResetDeliveryDoesNotHoldTheRequestBehindASilentNode(t *testing.T) {
	setupBulkDB(t)
	mgr := useTestRuntimeManager(t)
	node := &model.Node{Name: "silent", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	silent := &stallingResetRuntime{started: make(chan struct{}), testOver: make(chan struct{})}
	mgr.SetRuntimeOverride(node.Id, silent)
	t.Cleanup(func() {
		close(silent.testOver)
		// The delivery can outlive the request. Drain it before database cleanup.
		gate := resetDeliveryFor(node.Id).gate
		gate <- struct{}{}
		<-gate
	})
	ib := nodeInbound(t, node.Id, 41912, []model.Client{{Email: "held", ID: "11111111-1111-1111-1111-1111111111ab", Enable: true}})
	if err := (&InboundService{}).AddClientStat(database.GetDB(), ib.Id, &model.Client{Email: "held", Enable: true}); err != nil {
		t.Fatalf("AddClientStat: %v", err)
	}
	start := time.Now()
	if _, err := (&InboundService{}).ResetClientTraffic(ib.Id, "held"); err != nil {
		t.Fatalf("ResetClientTraffic: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the reset request took %v behind a silent node", took)
	}
	select {
	case <-silent.started:
	default:
		t.Fatal("the reset did not reach the silent node")
	}
}

// stallingUpdateRuntime never answers an inbound update until its context ends.
type stallingUpdateRuntime struct{ fakeNodeRuntime }

func (*stallingUpdateRuntime) UpdateInbound(ctx context.Context, _, _ *model.Inbound) error {
	<-ctx.Done()
	return ctx.Err()
}

// The sync job waits on these pushes before it serves any other node, so a hanging node
// gets one push budget in all, not one per inbound it chose to report.
func TestTrafficRemotePlansWaitOneBudgetPerNode(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	setupBulkDB(t)
	mgr := useTestRuntimeManager(t)
	node := &model.Node{Name: "hanging", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	mgr.SetRuntimeOverride(node.Id, &stallingUpdateRuntime{})
	plans := make([]trafficInboundUpdatePlan, 9)
	for i := range plans {
		ib := model.Inbound{Id: i + 1, Tag: fmt.Sprintf("in-%d", i), NodeID: &node.Id}
		plans[i] = trafficInboundUpdatePlan{oldInbound: ib, newInbound: ib}
	}
	start := time.Now()
	(&InboundService{}).applyTrafficRemotePlans(plans, reserveTrafficRemoteTurns(plans))
	if took := time.Since(start); took > nodeClientPushTimeout*3/2 {
		t.Fatalf("pushing %d inbounds to one hanging node took %v", len(plans), took)
	}
}

// An owed reset is the client's, not the name's: it must reach the node under the name the node will
// know, and go away with the client, or every sync asks the node for a client it never heard of.
func TestOwedResetFollowsTheClient(t *testing.T) {
	const second = "22222222-2222-2222-2222-2222222222bb"
	for _, tc := range []struct {
		name string
		then func(svc *InboundService, clients *ClientService, record *model.ClientRecord, ib *model.Inbound) error
		want []string
	}{
		{"renamed", func(svc *InboundService, clients *ClientService, record *model.ClientRecord, _ *model.Inbound) error {
			renamed := *record.ToClient()
			renamed.Email = "renamed"
			_, err := clients.Update(svc, record.Id, renamed, 0)
			return err
		}, []string{"renamed"}},
		{"deleted", func(svc *InboundService, clients *ClientService, record *model.ClientRecord, _ *model.Inbound) error {
			_, err := clients.Delete(svc, record.Id, false)
			return err
		}, nil},
		{"moved to another inbound", func(svc *InboundService, clients *ClientService, record *model.ClientRecord, ib *model.Inbound) error {
			local := &model.Inbound{UserId: 1, Tag: "local", Enable: true, Port: 41912, Protocol: model.VLESS, Settings: `{"clients":[{"email":"other","id":"` + second + `"}]}`}
			if err := database.GetDB().Create(local).Error; err != nil {
				return err
			}
			if _, err := clients.Attach(svc, record.Id, []int{local.Id}); err != nil {
				return err
			}
			_, err := clients.Detach(svc, record.Id, []int{ib.Id})
			return err
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodeID, rec, ib := setupRecordingNode(t, true)
			t.Cleanup(func() { withdrawClientTombstones("reset-lost") })
			svc, clients := &InboundService{}, &ClientService{}
			if _, err := svc.ResetClientTraffic(ib.Id, "reset-lost"); err != nil {
				t.Fatal(err)
			}
			record, err := clients.GetRecordByEmail(nil, "reset-lost")
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.then(svc, clients, record, ib); err != nil {
				t.Fatal(err)
			}
			rec.mu.Lock()
			rec.fail = false
			rec.mu.Unlock()
			if err := svc.DeliverNodeResets(t.Context(), nodeID, rec); err != nil {
				t.Fatal(err)
			}
			if got := rec.delivered(); !slices.Equal(got, tc.want) {
				t.Fatalf("the node was asked to reset %v, want %v", got, tc.want)
			}
			if left := pendingResetEmails(t, nodeID); len(left) != 0 {
				t.Fatalf("still owed: %v", left)
			}
		})
	}
}
