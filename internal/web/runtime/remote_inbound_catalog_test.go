package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type observedCatalogContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *observedCatalogContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestRemoteInboundCatalogCoalescesMissesAcrossCallerCancellation(t *testing.T) {
	var modern, legacy atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var first, cleanup sync.Once
	unblock := func() { cleanup.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/panel/api/inbounds/catalog":
			modern.Add(1)
		case "/panel/api/inbounds/list":
			legacy.Add(1)
		default:
			http.NotFound(w, req)
			return
		}
		first.Do(func() { close(started) })
		select {
		case <-release:
			fmt.Fprint(w, `{"success":true,"obj":[{"id":43,"tag":"in-443"}]}`)
		case <-req.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ctx, finish := context.WithTimeout(context.Background(), 4*time.Second)
	defer finish()
	leaderCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	leader := make(chan error, 1)
	go func() {
		_, err := r.resolveRemoteID(leaderCtx, &model.Inbound{Tag: "in-443"})
		leader <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("catalog request never started")
	}
	const followers = 6
	results := make(chan error, followers)
	tag := fmt.Sprintf("n%d-in-443", r.node.Id)
	for range followers {
		waiter := &observedCatalogContext{Context: ctx, waiting: make(chan struct{})}
		go func() {
			id, err := r.resolveRemoteID(waiter, &model.Inbound{Tag: tag})
			if err == nil && id != 43 {
				err = fmt.Errorf("resolved ID = %d, want 43", id)
			}
			results <- err
		}()
		select {
		case <-waiter.waiting:
		case <-ctx.Done():
			t.Fatal("follower did not join the lookup")
		}
	}
	cancel()
	select {
	case err := <-leader:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("canceled caller still waits on the catalog")
	}
	unblock()
	for range followers {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("follower never received the catalog")
		}
	}
	if id, err := r.resolveRemoteID(ctx, &model.Inbound{Tag: tag}); err != nil || id != 43 {
		t.Fatalf("warm cache = (%d, %v), want 43", id, err)
	}
	if modern.Load() != 1 || legacy.Load() != 0 {
		t.Fatalf("catalog requests = %d, full list requests = %d; want 1 and 0", modern.Load(), legacy.Load())
	}
}

func TestRemoteInboundCatalogLegacyFallbackSeedsCache(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var modern, legacy atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/panel/api/inbounds/catalog":
					modern.Add(1)
					w.WriteHeader(status)
				case "/panel/api/inbounds/list":
					legacy.Add(1)
					fmt.Fprint(w, `{"success":true,"obj":[{"id":7,"tag":"test","port":443,"settings":"large"}]}`)
				default:
					http.NotFound(w, req)
				}
			}))
			t.Cleanup(srv.Close)
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			ctx := context.Background()
			options, err := r.ListInboundOptions(ctx)
			if err != nil || len(options) != 1 || options[0].Port != 443 {
				t.Fatalf("legacy options=%+v err=%v", options, err)
			}
			if id, err := r.resolveRemoteID(ctx, &model.Inbound{Tag: "test"}); err != nil || id != 7 {
				t.Fatalf("legacy ID = %d, err=%v", id, err)
			}
			if modern.Load() != 1 || legacy.Load() != 1 {
				t.Fatalf("catalog requests=%d full list requests=%d, want 1 each", modern.Load(), legacy.Load())
			}
		})
	}
}

func TestRemoteInboundCatalogSurvivesSettingsOnlyPushes(t *testing.T) {
	var reads atomic.Int32
	started := make(chan chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/panel/api/inbounds/catalog":
			reads.Add(1)
			resume := make(chan struct{})
			select {
			case started <- resume:
			case <-req.Context().Done():
				return
			}
			select {
			case <-resume:
				fmt.Fprint(w, `{"success":true,"obj":[{"id":7,"tag":"warm"},{"id":8,"tag":"cold"}]}`)
			case <-req.Context().Done():
			}
		case "/panel/api/inbounds/update/7":
			fmt.Fprint(w, `{"success":true}`)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	r.noteHeld("warm", 7)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		id, err := r.resolveRemoteID(ctx, &model.Inbound{Tag: "cold"})
		if err == nil && id != 8 {
			err = fmt.Errorf("cold lookup resolved ID %d, want 8", id)
		}
		done <- err
	}()

	for {
		select {
		case resume := <-started:
			before := &model.Inbound{Tag: "warm", Protocol: model.VLESS, Settings: `{"clients":[]}`}
			after := *before
			after.Settings = fmt.Sprintf(`{"clients":[{"email":"client-%d@example.test"}]}`, reads.Load())
			err := r.UpdateInbound(ctx, before, &after)
			close(resume)
			if err != nil {
				t.Fatal(err)
			}
		case err := <-done:
			if err != nil || reads.Load() != 1 {
				t.Fatalf("lookup during settings-only updates: reads=%d, err=%v", reads.Load(), err)
			}
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestRemoteInboundCatalogDoesNotRestoreDeletedAlias(t *testing.T) {
	var gets atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/panel/api/inbounds/catalog", "/panel/api/inbounds/list":
			if gets.Add(1) == 1 {
				close(started)
				<-release
				fmt.Fprint(w, `{"success":true,"obj":[{"id":7,"tag":"adopted"}]}`)
			} else {
				fmt.Fprint(w, `{"success":true,"obj":[]}`)
			}
		case "/panel/api/inbounds/del/7":
			fmt.Fprint(w, `{"success":true}`)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Tag: "central", Protocol: model.VLESS}
	r.AdoptInboundAlias(ib, RemoteInboundOption{Id: 7, Tag: "adopted"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		options, err := r.ListInboundOptions(ctx)
		if err == nil && len(options) != 0 {
			err = fmt.Errorf("stale catalog returned: %+v", options)
		}
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("catalog never started")
	}
	if err := r.DelInbound(ctx, &model.Inbound{Tag: "adopted"}); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := r.InboundID(ib); ok || gets.Load() != 2 {
		t.Fatalf("deleted alias still cached or stale read was not retried: gets=%d", gets.Load())
	}
}

func TestRemoteInboundCatalogRefreshDetectsRecreatedInbound(t *testing.T) {
	var remoteID, pushedID atomic.Int32
	remoteID.Store(7)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/panel/api/inbounds/catalog":
			fmt.Fprintf(w, `{"success":true,"obj":[{"id":%d,"tag":"in-443"}]}`, remoteID.Load())
		case "/panel/api/inbounds/update/7":
			pushedID.Store(7)
			fmt.Fprint(w, `{"success":true}`)
		case "/panel/api/inbounds/update/8":
			pushedID.Store(8)
			fmt.Fprint(w, `{"success":true}`)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Tag: "in-443", Protocol: model.VLESS, Port: 443}
	ctx := context.Background()
	if err := r.UpdateInbound(ctx, ib, ib); err != nil || pushedID.Load() != 7 {
		t.Fatalf("first update used ID %d, err=%v", pushedID.Load(), err)
	}
	remoteID.Store(8)
	if _, err := r.ListInboundOptions(ctx); err != nil {
		t.Fatal(err)
	}
	if pushed, err := r.ReconcileInbound(ctx, ib, true); err != nil || !pushed || pushedID.Load() != 8 {
		t.Fatalf("reconcile after recreation: pushed=%t, ID=%d, err=%v", pushed, pushedID.Load(), err)
	}
}

func TestRemoteInboundCatalogCancelsRPCWhenLastWaiterLeaves(t *testing.T) {
	var calls atomic.Int32
	started, canceled := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-req.Context().Done()
			close(canceled)
			return
		}
		fmt.Fprint(w, `{"success":true,"obj":[{"id":7,"tag":"valid"}]}`)
	}))
	t.Cleanup(srv.Close)
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ctx, finish := context.WithTimeout(context.Background(), 3*time.Second)
	defer finish()
	lookup, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.resolveRemoteID(lookup, &model.Inbound{Tag: "valid"})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("catalog never started")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup error=%v, want canceled", err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("abandoned catalog request was not canceled")
	}
	if id, err := r.resolveRemoteID(ctx, &model.Inbound{Tag: "valid"}); err != nil || id != 7 || calls.Load() != 2 {
		t.Fatalf("fresh lookup ID=%d err=%v calls=%d", id, err, calls.Load())
	}
}

// Added by the node, the inbound of a server below it would run on the node itself.
func TestUpdateInboundDoesNotAddOneOfAServerBelowTheNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/panel/api/inbounds/catalog" {
			t.Errorf("the node was asked for %s", req.URL.Path)
		}
		fmt.Fprint(w, `{"success":true,"obj":[{"id":7,"tag":"n1-in-443","originNodeGuid":"node-guid"}]}`)
	}))
	t.Cleanup(srv.Close)
	node := nodeForPlainServer(t, srv, "verify", "tok")
	node.Guid = "node-guid"
	ib := &model.Inbound{Tag: "in-443", OriginNodeGuid: "below-guid", Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := NewRemote(node, nil).UpdateInbound(t.Context(), ib, ib); !IsInboundNotOnNode(err) {
		t.Fatalf("UpdateInbound = %v, want the inbound reported as missing", err)
	}
}
