package service

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestGroupedCreateOrdersLaterClientMutations(t *testing.T) {
	for _, change := range []string{"update", "rename", "detach", "delete", "delete and reattach"} {
		t.Run(change, func(t *testing.T) {
			peer, node, ibs, _ := setupGroupedCreatePeer(t)
			db := database.GetDB()
			svc, inboundSvc := &ClientService{}, &InboundService{}
			client := groupedRecoveryClient("ordered-group@x")
			updateEmail := client.Email
			if change == "rename" {
				updateEmail = "renamed-group@x"
			}
			blocked, release := make(chan struct{}), make(chan struct{})
			free := sync.OnceFunc(func() { close(release) })
			var workers sync.WaitGroup
			t.Cleanup(func() { free(); workers.Wait() })
			var requests atomic.Int32
			calls := make(chan string, 8)
			peer.respond = func(w http.ResponseWriter, r *http.Request, payload ClientCreatePayload, apply func(int)) {
				calls <- "add"
				if requests.Add(1) == 1 {
					close(blocked)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				apply(len(payload.InboundIds))
				_, _ = w.Write([]byte(`{"success":true}`))
			}
			peer.mutate = func(w http.ResponseWriter, r *http.Request) {
				calls <- r.URL.Path
				_, _ = w.Write([]byte(`{"success":true}`))
			}
			async := func(op func() (bool, error)) <-chan error {
				done := make(chan error, 1)
				workers.Go(func() { _, err := op(); done <- err })
				return done
			}
			created := async(func() (bool, error) {
				return svc.Create(inboundSvc, &ClientCreatePayload{Client: client, InboundIds: []int{ibs[0].Id, ibs[1].Id}})
			})
			waitTrafficWriterSignal(t, blocked, "grouped create never reached the node")
			original := lookupClientRecord(t, client.Email)
			before := groupedDirtyGeneration(t, node.Id)
			const callback = "test:observe-later-grouped-commit"
			marked := make(chan struct{}, 8)
			if err := db.Callback().Update().After("gorm:update").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table == "nodes" && strings.Contains(tx.Statement.SQL.String(), "config_dirty_at") {
					marked <- struct{}{}
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Update().Remove(callback) })
			waitCommit := func(previous int64) int64 {
				t.Helper()
				deadline := time.After(2 * time.Second)
				for {
					select {
					case <-marked:
					case <-deadline:
						t.Fatal("later local mutation did not advance the dirty generation")
					}
					if err := submitTrafficWrite(func() error { return nil }); err != nil {
						t.Fatal(err)
					}
					if generation := groupedDirtyGeneration(t, node.Id); generation > previous {
						return generation
					}
				}
			}
			mutated := async(func() (bool, error) {
				switch change {
				case "update", "rename":
					next := client
					next.Comment, next.Email = "committed later", updateEmail
					return svc.UpdateByEmail(inboundSvc, client.Email, next, 0, ibs[0].Id)
				case "detach":
					return svc.DetachByEmail(inboundSvc, ibs[0].Id, client.Email)
				default:
					return svc.DeleteByEmail(inboundSvc, client.Email, false)
				}
			})
			after := waitCommit(before)
			if change == "update" || change == "rename" {
				for {
					stored, ok := settingsClient(t, ibs[0].Id, updateEmail)
					if ok && stored.Comment == "committed later" {
						break
					}
					after = waitCommit(after)
				}
			}
			if strings.HasPrefix(change, "delete") {
				for {
					links, err := svc.GetInboundIdsForRecord(original.Id)
					if err != nil {
						t.Fatal(err)
					}
					if len(links) == 0 {
						break
					}
					after = waitCommit(after)
				}
			}
			deletes := func() int64 {
				t.Helper()
				var n int64
				if err := db.Model(&model.NodePendingClientDelete{}).Where("node_id = ? AND email = ?", node.Id, client.Email).Count(&n).Error; err != nil {
					t.Fatal(err)
				}
				return n
			}
			var reattached <-chan error
			if strings.HasPrefix(change, "delete") && deletes() != 1 {
				t.Fatal("queued full delete has no durable outbox entry")
			}
			if change == "delete and reattach" {
				reattached = async(func() (bool, error) {
					return svc.Create(inboundSvc, &ClientCreatePayload{Client: client, InboundIds: []int{ibs[0].Id}})
				})
				waitCommit(after)
			}
			if err := (&NodeService{}).ClearNodeDirty(node.Id, before); err != nil {
				t.Fatal(err)
			}
			groupedDirtyGeneration(t, node.Id)
			if len(calls) != 1 {
				t.Fatalf("later operation reached peer before grouped create acknowledgment (%d calls)", len(calls))
			}
			free()
			done := []<-chan error{created, mutated}
			if reattached != nil {
				done = append(done, reattached)
			}
			for i, settled := range done {
				if err := waitTrafficWriterErr(t, settled); err != nil {
					t.Fatalf("operation %d failed: %v", i+1, err)
				}
			}
			var got []string
			for len(calls) > 0 {
				got = append(got, <-calls)
			}
			second := "/panel/api/clients/update/" + client.Email
			switch change {
			case "detach":
				second = "/panel/api/clients/" + client.Email + "/detach"
			case "delete":
				second = "/panel/api/clients/del/" + client.Email
			case "delete and reattach":
				second = "add"
			}
			want := []string{"add", second}
			if change == "update" || change == "rename" {
				// The edit names one inbound, but a comment and a name are for both.
				want = append(want, second)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("remote order = %v, want %v", got, want)
			}
			if deletes() != 0 {
				t.Fatal("completed or superseded delete was retained")
			}
			if reattached != nil {
				rec := lookupClientRecord(t, client.Email)
				links, err := svc.GetInboundIdsForRecord(rec.Id)
				if err != nil || !slices.Equal(links, []int{ibs[0].Id}) {
					t.Fatalf("later attachment lost: %v, err=%v", links, err)
				}
			}
		})
	}
}

func TestGroupedCreateKeepsFifthNodeDurablyPendingWhenBudgetExpires(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	setupClientNodeOrderDB(t)
	mgr := useTestRuntimeManager(t)
	const nodes = inboundFanoutConcurrency + 1
	var peers []*fakeNodeHTTP
	var ids []int
	var healthy *model.Inbound
	for i := range nodes {
		fake := newFakeNodeHTTP(t)
		fake.setHold(i < inboundFanoutConcurrency)
		peers = append(peers, fake)
		healthy = realNodeInbound(t, fake, 46231+i, nil)
		ids = append(ids, healthy.Id)
	}
	svc := (&ClientService{}).TrackNodeApplies()
	inboundSvc := &InboundService{}
	started := time.Now()
	client := groupedRecoveryClient("fifth-destination@x")
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{Client: client, InboundIds: ids}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if elapsed >= 2*nodeClientPushTimeout {
		t.Fatalf("create took %v, want one delivery window", elapsed)
	}
	status := svc.NodeApplyResponse()
	if status == nil || !status.NodePending || len(status.NodeResults) != nodes {
		t.Fatalf("node outcomes = %+v, want %d pending", status, nodes)
	}
	for i, p := range peers {
		want := 1
		if i == inboundFanoutConcurrency {
			want = 0
		}
		if got := p.hitCount("/clients/add"); got != want {
			t.Fatalf("peer %d received %d adds, want %d with shared timeout", i, got, want)
		}
		if outcome := status.NodeResults[i]; outcome.Status != "pending" || outcome.Reason != "timeout" {
			t.Fatalf("peer %d outcome = %+v, want timeout", i, outcome)
		}
	}
	inboundID := *healthy.NodeID
	groupedDirtyGeneration(t, inboundID)
	if got := settingsClientEmails(t, healthy.Id); !slices.Equal(got, []string{client.Email}) {
		t.Fatalf("healthy peer membership was dropped: %v", got)
	}
	var node model.Node
	if err := database.GetDB().First(&node, inboundID).Error; err != nil {
		t.Fatal(err)
	}
	rt, err := mgr.RuntimeFor(&inboundID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := inboundSvc.ReconcileNode(ctx, rt.(*runtime.Remote), &node); err != nil {
		t.Fatal(err)
	}
	if got := peers[nodes-1].hitCount("/inbounds/update/"); got != 1 {
		t.Fatalf("healthy peer received %d recovery updates, want 1", got)
	}
	t.Logf("four slow deliveries used %v and the fifth peer converged on reconciliation", elapsed)
}

func TestGroupedCreateReconcileBarrierDrainsAfterAcknowledgment(t *testing.T) {
	peer, node, ibs, remote := setupGroupedCreatePeer(t)
	blocked, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	t.Cleanup(func() { free(); workers.Wait() })
	peer.respond = func(w http.ResponseWriter, r *http.Request, payload ClientCreatePayload, apply func(int)) {
		close(blocked)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		apply(len(payload.InboundIds))
		_, _ = w.Write([]byte(`{"success":true}`))
	}
	created, reconciled := make(chan error, 1), make(chan error, 1)
	inboundSvc := &InboundService{}
	workers.Go(func() {
		_, err := (&ClientService{}).Create(inboundSvc, &ClientCreatePayload{
			Client: groupedRecoveryClient("reconcile-barrier@x"), InboundIds: []int{ibs[0].Id, ibs[1].Id},
		})
		created <- err
	})
	waitTrafficWriterSignal(t, blocked, "grouped add never reached peer")
	workers.Go(func() { reconciled <- inboundSvc.ReconcileNode(t.Context(), remote, node) })
	deadline := time.Now().Add(2 * time.Second)
	for {
		nodeConfigDispatchMu.Lock()
		q := nodeConfigDispatch[node.Id]
		waiting := q != nil && q.reconciles == 1
		nodeConfigDispatchMu.Unlock()
		if waiting {
			break
		}
		select {
		case err := <-reconciled:
			t.Fatalf("reconcile overtook the blocked grouped create, err=%v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("reconciliation never reached the node-wide barrier")
		}
		time.Sleep(time.Millisecond)
	}
	free()
	for _, done := range []<-chan error{created, reconciled} {
		if err := waitTrafficWriterErr(t, done); err != nil {
			t.Fatal(err)
		}
	}
	assertGroupedRecovery(t, peer, node, remote, ibs, 1, nil)
}
