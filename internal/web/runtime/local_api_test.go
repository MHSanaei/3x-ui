package runtime

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xtls/xray-core/app/proxyman/command"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/mtproto"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A client per operation made a bulk delete pay a TCP + HTTP/2 handshake per client, so the local
// runtime's client must stay open and be reused between calls.
func TestLocalWithAPIKeepsTheClientOpen(t *testing.T) {
	port := 63211
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	var api *xray.XrayAPI
	if err := local.withAPI(func(a *xray.XrayAPI) error { api = a; return nil }); err != nil {
		t.Fatalf("withAPI: %v", err)
	}
	if api.HandlerServiceClient == nil {
		t.Fatal("the client was closed when the call returned; a pooled client must stay open")
	}
}

func TestLocalWithAPIReusesOneClient(t *testing.T) {
	port := 63212
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	clients := make([]*xray.XrayAPI, 0, 3)
	for range 3 {
		if err := local.withAPI(func(a *xray.XrayAPI) error {
			clients = append(clients, a)
			return nil
		}); err != nil {
			t.Fatalf("withAPI: %v", err)
		}
	}
	for i, c := range clients {
		if c != clients[0] {
			t.Fatalf("call %d got a different client; the local gRPC connection must be pooled", i)
		}
	}
}

// A core restart can move the API port, so the pool has to follow it and close
// the client it replaces instead of leaking it.
func TestLocalWithAPIEvictsTheClientWhenThePortChanges(t *testing.T) {
	port := 63213
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	var first *xray.XrayAPI
	if err := local.withAPI(func(a *xray.XrayAPI) error { first = a; return nil }); err != nil {
		t.Fatalf("withAPI: %v", err)
	}
	port = 63214
	var second *xray.XrayAPI
	if err := local.withAPI(func(a *xray.XrayAPI) error { second = a; return nil }); err != nil {
		t.Fatalf("withAPI after the port change: %v", err)
	}
	if first == second {
		t.Fatal("a changed API port must not reuse the old client")
	}
	if first.HandlerServiceClient != nil {
		t.Fatal("the evicted client must be closed, not leaked")
	}
}

type fakeHandlerServer struct {
	command.UnimplementedHandlerServiceServer
}

func (fakeHandlerServer) RemoveInbound(context.Context, *command.RemoveInboundRequest) (*command.RemoveInboundResponse, error) {
	return &command.RemoveInboundResponse{}, nil
}

// startFakeCore serves the core's handler service on port (0 picks a free one).
func startFakeCore(t *testing.T, port int) (int, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("listen on %d: %v", port, err)
	}
	server := grpc.NewServer()
	command.RegisterHandlerServiceServer(server, fakeHandlerServer{})
	go func() { _ = server.Serve(listener) }()
	return listener.Addr().(*net.TCPAddr).Port, server.Stop
}

// A pooled channel kept grpc-go's reconnect backoff after a core restart and failed fast for
// seconds; the first call after the restart must succeed, as it did with a client per call.
func TestLocalWithAPIRecoversAfterTheCoreRestarts(t *testing.T) {
	port, stop := startFakeCore(t, 0)
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})
	delInbound := func(api *xray.XrayAPI) error { return api.DelInbound("tag") }

	if err := local.withAPI(delInbound); err != nil {
		t.Fatalf("first call: %v", err)
	}
	stop()
	if err := local.withAPI(delInbound); status.Code(err) != codes.Unavailable {
		t.Fatalf("a call while the core is down: got %v, want Unavailable", err)
	}

	_, stopRestarted := startFakeCore(t, port)
	t.Cleanup(stopRestarted)
	if err := local.withAPI(delInbound); err != nil {
		t.Fatalf("the first call after the core restarted must succeed: %v", err)
	}
}

func TestLocalInboundRemovalFencedAcrossSamePortReplacement(t *testing.T) {
	for _, code := range []codes.Code{codes.OK, codes.Unknown, codes.Unavailable} {
		t.Run(code.String(), func(t *testing.T) {
			cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{Tag: "reused"}}}
			old, replacement := xray.NewProcess(cfg), xray.NewProcess(cfg)
			var current atomic.Pointer[xray.Process]
			current.Store(old)
			var calls atomic.Int32
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
				del, ok := req.(*command.RemoveInboundRequest)
				if !ok || del.Tag != "reused" {
					return nil, status.Error(codes.InvalidArgument, "unexpected removal")
				}
				calls.Add(1)
				current.Store(replacement)
				if code == codes.OK {
					return &command.RemoveInboundResponse{}, nil
				}
				return nil, status.Error(code, "common: not enough information for making a decision")
			}))
			command.RegisterHandlerServiceServer(server, fakeHandlerServer{})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			local := NewLocal(LocalDeps{
				APIPort:             func() int { return listener.Addr().(*net.TCPAddr).Port },
				UserMutationProcess: func(int) *xray.Process { return current.Load() },
			})
			err = local.DelInbound(t.Context(), &model.Inbound{Tag: "reused", Protocol: model.VLESS})
			if !errors.Is(err, xray.ErrXrayNotRunning) || calls.Load() != 1 {
				t.Fatalf("removal calls=%d err=%v, want one call and an owner-change error", calls.Load(), err)
			}
			if old.GetConfig() != cfg || replacement.GetConfig() != cfg {
				t.Fatal("a reply crossing a process change mutated an applied snapshot")
			}
		})
	}
}

func TestLocalSamePortReplacementBlocksPooledChannelReconnect(t *testing.T) {
	cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{Tag: "reused"}}}
	oldProc, newProc := xray.NewProcess(cfg), xray.NewProcess(cfg)
	var current atomic.Pointer[xray.Process]
	current.Store(oldProc)

	// Start server 1 on a free loopback port and warm the pooled channel.
	var s1Calls, s2Calls atomic.Int32
	ln1, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln1.Addr().(*net.TCPAddr).Port
	s1 := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		s1Calls.Add(1)
		return &command.RemoveInboundResponse{}, nil
	}))
	command.RegisterHandlerServiceServer(s1, fakeHandlerServer{})
	go func() { _ = s1.Serve(ln1) }()

	local := NewLocal(LocalDeps{
		APIPort:             func() int { return port },
		UserMutationProcess: func(int) *xray.Process { return current.Load() },
	})
	if err := local.DelInbound(t.Context(), &model.Inbound{Tag: "reused", Protocol: model.VLESS}); err != nil {
		t.Fatalf("warm call on server 1: %v", err)
	}
	if s1Calls.Load() != 1 {
		t.Fatalf("server 1 calls = %d, want 1", s1Calls.Load())
	}

	// Simulate check-to-send replacement: caller resolved oldProc while pooled channel exists,
	// then server 1 stops and replacement server 2 binds the exact same port.
	s1.Stop()
	ln2, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	s2 := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		s2Calls.Add(1)
		return &command.RemoveInboundResponse{}, nil
	}))
	command.RegisterHandlerServiceServer(s2, fakeHandlerServer{})
	go func() { _ = s2.Serve(ln2) }()
	t.Cleanup(s2.Stop)

	// Caller holds the pooled channel obtained for oldProc; oldProc retires before server 2 binds.
	oldAPI, err := localAPIForProcess(port, oldProc)
	if err != nil {
		t.Fatalf("get pooled client for oldProc: %v", err)
	}
	oldProc.Retire()
	RetireLocalAPI(oldProc)
	current.Store(newProc)
	// Process-bound transport retirement blocks silent reconnection into s2.
	if err := oldAPI.DelInbound("reused"); err == nil {
		t.Fatal("retired pooled client unexpectedly succeeded against replacement server")
	}
	if s2Calls.Load() != 0 {
		t.Fatalf("pooled channel for old process reconnected and delivered %d RPC(s) to replacement server on same port", s2Calls.Load())
	}
	// A fresh call for the new owner succeeds against s2 on the same port.
	if err := local.DelInbound(t.Context(), &model.Inbound{Tag: "reused", Protocol: model.VLESS}); err != nil {
		t.Fatalf("new owner call on replacement server: %v", err)
	}
	if s2Calls.Load() != 1 {
		t.Fatalf("server 2 calls = %d, want 1", s2Calls.Load())
	}
}

func TestLocalUserAndInboundMutationsFenceSamePortReplacement(t *testing.T) {
	t.Run("PrepareAddInbound does not replay Unavailable into replacement and retains possible grant", func(t *testing.T) {
		baseCfg := &xray.Config{}
		oldProc, newProc := xray.NewProcess(baseCfg), xray.NewProcess(baseCfg)
		var current atomic.Pointer[xray.Process]
		current.Store(oldProc)
		var calls atomic.Int32
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
			if _, ok := req.(*command.AddInboundRequest); ok {
				calls.Add(1)
				current.Store(newProc)
				oldProc.Retire()
				return nil, status.Error(codes.Unavailable, "transport closing after apply")
			}
			return nil, status.Error(codes.Unimplemented, "unexpected")
		}))
		command.RegisterHandlerServiceServer(srv, fakeHandlerServer{})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)

		local := NewLocal(LocalDeps{
			APIPort:             func() int { return ln.Addr().(*net.TCPAddr).Port },
			UserMutationProcess: func(int) *xray.Process { return current.Load() },
		})
		ib := &model.Inbound{
			Tag:      "added-ib",
			Port:     12345,
			Protocol: model.VLESS,
			Settings: `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"grant@test"}],"decryption":"none"}`,
		}
		add, err := local.PrepareAddInbound(ib)
		if err != nil {
			t.Fatalf("PrepareAddInbound: %v", err)
		}
		if err := add(); err == nil || (!errors.Is(err, xray.ErrXrayNotRunning) && status.Code(err) != codes.Unavailable && status.Code(err) != codes.Canceled) {
			t.Fatalf("add() = %v, want ErrXrayNotRunning, Unavailable, or Canceled", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("AddInbound calls = %d, want 1 (no blind replay)", calls.Load())
		}
		if lost, _ := oldProc.AuthorizationLoss(baseCfg, true); !lost {
			t.Fatal("old process dropped possible grant after uncertain AddInbound")
		}
		if lost, _ := newProc.AuthorizationLoss(baseCfg, true); !lost {
			t.Fatal("replacement process did not conservatively retain possible grant")
		}
	})

	t.Run("RemoveUser across owner change refuses false confirmation and retains grant", func(t *testing.T) {
		ibCfg := xray.InboundConfig{
			Tag:      "vless-tag",
			Port:     12346,
			Protocol: "vless",
			Settings: []byte(`{"clients":[{"id":"22222222-2222-4222-8222-222222222222","email":"keep@test"}],"decryption":"none"}`),
		}
		cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{ibCfg}}
		emptyCfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{
			Tag: "vless-tag", Port: 12346, Protocol: "vless",
			Settings: []byte(`{"clients":[],"decryption":"none"}`),
		}}}
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "ok", err: nil},
			{name: "not_found", err: status.Error(codes.Unknown, "User keep@test not found.")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				oldProc, newProc := xray.NewProcess(cfg), xray.NewProcess(cfg)
				var current atomic.Pointer[xray.Process]
				current.Store(oldProc)
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				srv := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
					if _, ok := req.(*command.AlterInboundRequest); ok {
						current.Store(newProc)
						oldProc.Retire()
						if tc.err != nil {
							return nil, tc.err
						}
						return &command.AlterInboundResponse{}, nil
					}
					return nil, status.Error(codes.Unimplemented, "unexpected")
				}))
				command.RegisterHandlerServiceServer(srv, fakeHandlerServer{})
				go func() { _ = srv.Serve(ln) }()
				t.Cleanup(srv.Stop)

				local := NewLocal(LocalDeps{
					APIPort:             func() int { return ln.Addr().(*net.TCPAddr).Port },
					UserMutationProcess: func(int) *xray.Process { return current.Load() },
				})
				err = local.RemoveUser(t.Context(), &model.Inbound{Tag: "vless-tag", Protocol: model.VLESS}, "keep@test")
				if err == nil || xray.UserRemovalConfirmed(err) {
					t.Fatalf("RemoveUser across retirement = %v, want non-confirming failure", err)
				}
				if lost, _ := oldProc.AuthorizationLoss(emptyCfg, false); !lost {
					t.Fatal("stale-owner RemoveUser falsely confirmed removal on old process")
				}
			})
		}
	})

	t.Run("AddUser across owner change fails closed and keeps possible grant on both processes", func(t *testing.T) {
		emptyCfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{
			Tag: "vless-tag", Port: 12347, Protocol: "vless",
			Settings: []byte(`{"clients":[],"decryption":"none"}`),
		}}}
		oldProc, newProc := xray.NewProcess(emptyCfg), xray.NewProcess(emptyCfg)
		var current atomic.Pointer[xray.Process]
		current.Store(oldProc)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
			if _, ok := req.(*command.AlterInboundRequest); ok {
				current.Store(newProc)
				oldProc.Retire()
				return &command.AlterInboundResponse{}, nil
			}
			return nil, status.Error(codes.Unimplemented, "unexpected")
		}))
		command.RegisterHandlerServiceServer(srv, fakeHandlerServer{})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)

		local := NewLocal(LocalDeps{
			APIPort:             func() int { return ln.Addr().(*net.TCPAddr).Port },
			UserMutationProcess: func(int) *xray.Process { return current.Load() },
		})
		err = local.AddUser(t.Context(), &model.Inbound{Tag: "vless-tag", Protocol: model.VLESS}, map[string]any{
			"email": "ambig@test",
			"id":    "33333333-3333-4333-8333-333333333333",
		})
		if err == nil {
			t.Fatal("AddUser across retirement unexpectedly succeeded")
		}
		if lost, _ := oldProc.AuthorizationLoss(emptyCfg, true); !lost {
			t.Fatal("old process lost possible grant after owner-changing AddUser")
		}
		if lost, _ := newProc.AuthorizationLoss(emptyCfg, true); !lost {
			t.Fatal("replacement process did not retain possible grant after owner-changing AddUser")
		}
	})

	t.Run("VerifyClientAbsent fails closed when process changes mid-RPC", func(t *testing.T) {
		mtproto.GetManager().Reconcile(nil)
		cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{Tag: "vless-tag", Port: 12348, Protocol: "vless"}}}
		oldProc, newProc := xray.NewProcess(cfg), xray.NewProcess(cfg)
		var current atomic.Pointer[xray.Process]
		current.Store(oldProc)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
			current.Store(newProc)
			switch req.(type) {
			case *command.ListInboundsRequest:
				return &command.ListInboundsResponse{}, nil
			default:
				return nil, status.Error(codes.Unimplemented, "unexpected")
			}
		}))
		command.RegisterHandlerServiceServer(srv, fakeHandlerServer{})
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)

		local := NewLocal(LocalDeps{
			APIPort:             func() int { return ln.Addr().(*net.TCPAddr).Port },
			UserMutationProcess: func(int) *xray.Process { return current.Load() },
		})
		absent, err := local.VerifyClientAbsent(t.Context(), "ghost@test")
		if absent || !errors.Is(err, xray.ErrXrayNotRunning) {
			t.Fatalf("VerifyClientAbsent = (absent=%v, err=%v), want (false, ErrXrayNotRunning)", absent, err)
		}
	})
}

func TestLocalConcurrentEvictionAndReadRaceFree(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := grpc.NewServer()
	command.RegisterHandlerServiceServer(srv, fakeHandlerServer{})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	proc := xray.NewProcess(&xray.Config{InboundConfigs: []xray.InboundConfig{{Tag: "vless-tag", Port: 12349, Protocol: "vless"}}})
	local := NewLocal(LocalDeps{
		APIPort:             func() int { return port },
		UserMutationProcess: func(int) *xray.Process { return proc },
	})
	ib := &model.Inbound{Tag: "vless-tag", Protocol: model.VLESS}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 15 {
				_ = local.RemoveUser(t.Context(), ib, "u@test")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 15 {
			if api, err := localAPIForProcess(port, proc); err == nil {
				evictLocalAPIClient(api)
			}
		}
	}()
	wg.Wait()
	RetireLocalAPI(proc)
}
