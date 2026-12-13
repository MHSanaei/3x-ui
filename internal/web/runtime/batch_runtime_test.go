package runtime

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type batchCaptureHandlerServer struct {
	command.UnimplementedHandlerServiceServer
	mu         sync.Mutex
	calls      []string
	delay      time.Duration
	inFlight   atomic.Int32
	peakFlight atomic.Int32
	respond    func(context.Context, *command.AlterInboundRequest) error
}

func (s *batchCaptureHandlerServer) AlterInbound(ctx context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	cur := s.inFlight.Add(1)
	for {
		prev := s.peakFlight.Load()
		if cur <= prev || s.peakFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer s.inFlight.Add(-1)

	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	s.calls = append(s.calls, req.Tag+":"+req.Operation.Type)
	s.mu.Unlock()
	if s.respond != nil {
		if err := s.respond(ctx, req); err != nil {
			return nil, err
		}
	}
	return &command.AlterInboundResponse{}, nil
}

func startBatchCaptureCore(t *testing.T, handler *batchCaptureHandlerServer) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	command.RegisterHandlerServiceServer(srv, handler)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)
	return listener.Addr().(*net.TCPAddr).Port
}

func TestLocalUserBatchRuntimeConcurrentAddRemoveAndReplaceFlag(t *testing.T) {
	handler := &batchCaptureHandlerServer{delay: 15 * time.Millisecond}
	port := startBatchCaptureCore(t, handler)
	local := NewLocal(LocalDeps{APIPort: func() int { return port }})

	var _ UserBatchRuntime = local

	// Concurrent VLESS adds must multiplex over HTTP/2 (>1 in flight).
	vlessIb := &model.Inbound{Tag: "vless-test", Protocol: model.VLESS}
	ops := []UserAddOp{
		{User: map[string]any{"email": "u1@x", "id": "11111111-1111-1111-1111-111111111111"}, Replace: false},
		{User: map[string]any{"email": "u2@x", "id": "22222222-2222-2222-2222-222222222222"}, Replace: false},
		{User: map[string]any{"email": "u3@x", "id": "33333333-3333-3333-3333-333333333333"}, Replace: false},
		{User: map[string]any{"email": "u4@x", "id": "44444444-4444-4444-4444-444444444444"}, Replace: true},
	}
	addErrs := local.AddUsers(context.Background(), vlessIb, ops)
	for i, e := range addErrs {
		if e != nil {
			t.Fatalf("AddUsers[%d]: %v", i, e)
		}
	}
	if peak := handler.peakFlight.Load(); peak < 2 {
		t.Fatalf("peak concurrent AlterInbound RPCs = %d, want >= 2", peak)
	}

	rmErrs := local.RemoveUsers(context.Background(), vlessIb, []string{"u1@x", "u2@x"})
	for i, e := range rmErrs {
		if e != nil {
			t.Fatalf("RemoveUsers[%d]: %v", i, e)
		}
	}

	// Legacy Shadowsocks Replace=false skips pre-emptive RemoveUser; Replace=true keeps it.
	handler.mu.Lock()
	handler.calls = nil
	handler.mu.Unlock()

	ssIb := &model.Inbound{Tag: "ss-test", Protocol: model.Shadowsocks}
	ssOps := []UserAddOp{
		{User: map[string]any{"email": "ss-new@x", "password": "pw1", "cipher": "chacha20-ietf-poly1305"}, Replace: false},
		{User: map[string]any{"email": "ss-upd@x", "password": "pw2", "cipher": "chacha20-ietf-poly1305"}, Replace: true},
	}
	ssErrs := local.AddUsers(context.Background(), ssIb, ssOps)
	for i, e := range ssErrs {
		if e != nil {
			t.Fatalf("ss AddUsers[%d]: %v", i, e)
		}
	}
	handler.mu.Lock()
	ssCalls := append([]string(nil), handler.calls...)
	handler.mu.Unlock()
	adds, removes := 0, 0
	for _, c := range ssCalls {
		if strings.Contains(c, "AddUserOperation") {
			adds++
		}
		if strings.Contains(c, "RemoveUserOperation") {
			removes++
		}
	}
	if adds != 2 || removes != 1 {
		t.Fatalf("legacy SS batch RPCs = (adds=%d, removes=%d), want (2, 1); calls=%v", adds, removes, ssCalls)
	}
}

func TestLocalUserBatchUnavailableDoesNotReplay(t *testing.T) {
	for _, operation := range []string{"add", "remove"} {
		t.Run(operation, func(t *testing.T) {
			var successCalls, unavailableCalls, rejectedCalls atomic.Int32
			successReached := make(chan struct{})
			handler := &batchCaptureHandlerServer{respond: func(ctx context.Context, req *command.AlterInboundRequest) error {
				op, err := req.Operation.GetInstance()
				if err != nil {
					return err
				}
				var email string
				switch mutation := op.(type) {
				case *command.AddUserOperation:
					email = mutation.User.Email
				case *command.RemoveUserOperation:
					email = mutation.Email
				}
				switch email {
				case "ok@x":
					if successCalls.Add(1) == 1 {
						close(successReached)
					}
					return nil
				case "unavailable@x":
					if unavailableCalls.Add(1) == 1 {
						select {
						case <-successReached:
							return status.Error(codes.Unavailable, "reply lost")
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				case "rejected@x":
					rejectedCalls.Add(1)
					return status.Error(codes.InvalidArgument, "invalid client")
				default:
					return nil
				}
			}}
			port := startBatchCaptureCore(t, handler)
			process := xray.NewProcess(&xray.Config{})
			local := NewLocal(LocalDeps{
				APIPort:             func() int { return port },
				UserMutationProcess: func(int) *xray.Process { return process },
			})
			oldAPI, err := localAPIForPort(port)
			if err != nil {
				t.Fatal(err)
			}
			ib := &model.Inbound{Tag: "partial-batch", Protocol: model.VLESS}
			emails := []string{"ok@x", "unavailable@x", "rejected@x"}
			var errs []error
			if operation == "add" {
				ops := make([]UserAddOp, 0, len(emails))
				for _, email := range emails {
					ops = append(ops, UserAddOp{User: map[string]any{"email": email, "id": "11111111-1111-1111-1111-111111111111"}})
				}
				errs = local.AddUsers(t.Context(), ib, ops)
				for i, email := range emails {
					if got := process.HasServedInactiveEmail(nil, []string{email}); got != (i < 2) {
						t.Errorf("recorded possibly served client %s = %t, want %t", email, got, i < 2)
					}
				}
			} else {
				errs = local.RemoveUsers(t.Context(), ib, emails)
			}
			if ok, unavailable, rejected := successCalls.Load(), unavailableCalls.Load(), rejectedCalls.Load(); ok != 1 || unavailable != 1 || rejected != 1 {
				t.Errorf("mutation attempts: success=%d unavailable=%d rejected=%d, want one each", ok, unavailable, rejected)
			}
			if len(errs) != 3 || errs[0] != nil || status.Code(errs[1]) != codes.Unavailable || status.Code(errs[2]) != codes.InvalidArgument {
				t.Errorf("batch results = %v, want [success, Unavailable, InvalidArgument]", errs)
			}
			if err := local.RemoveUser(t.Context(), ib, "next@x"); err != nil {
				t.Fatalf("next write after channel eviction: %v", err)
			}
			newAPI, err := localAPIForPort(port)
			if err != nil || newAPI == oldAPI {
				t.Fatalf("next write did not get a fresh pooled channel: %v", err)
			}
		})
	}
}

func TestLocalUserMutationAcrossSamePortReplacement(t *testing.T) {
	const email, tag = "client@x", "handler"
	user := map[string]any{"email": email, "id": "11111111-1111-4111-8111-111111111111"}
	inbound := &model.Inbound{Tag: tag, Protocol: model.VLESS}
	for _, add := range []bool{true, false} {
		name := "removal"
		if add {
			name = "lost_add_reply"
		}
		t.Run(name, func(t *testing.T) {
			before, after := xray.NewProcess(&xray.Config{}), xray.NewProcess(&xray.Config{})
			if !add {
				before.RecordServedUser(tag, "vless", user)
				after.RecordServedUser(tag, "vless", user)
			}
			var current atomic.Pointer[xray.Process]
			current.Store(before)
			handler := &batchCaptureHandlerServer{respond: func(context.Context, *command.AlterInboundRequest) error {
				current.Store(after)
				if add {
					return status.Error(codes.Unavailable, "fixture lost reply")
				}
				return nil
			}}
			port := startBatchCaptureCore(t, handler)
			local := NewLocal(LocalDeps{
				APIPort:             func() int { return port },
				UserMutationProcess: func(int) *xray.Process { return current.Load() },
			})
			if add {
				if err := local.AddUser(t.Context(), inbound, user); status.Code(err) != codes.Unavailable {
					t.Fatalf("expected one ambiguous reply, got %v", err)
				}
			} else if err := local.RemoveUser(t.Context(), inbound, email); err != nil {
				t.Fatal(err)
			}
			current.Store(nil)
			if err := local.AddUser(t.Context(), inbound, user); !errors.Is(err, xray.ErrXrayNotRunning) {
				t.Fatalf("unattributed endpoint returned %v", err)
			}
			handler.mu.Lock()
			calls := len(handler.calls)
			handler.mu.Unlock()
			if calls != 1 {
				t.Fatalf("expected one RPC, got %d", calls)
			}
			for _, process := range []*xray.Process{before, after} {
				if lost, _ := process.AuthorizationLoss(&xray.Config{}, true); !lost ||
					!process.HasServedInactiveEmail(nil, []string{email}) {
					t.Fatal("same-port replacement discarded possible authorization or session history")
				}
			}
		})
	}
}

func TestLocalCredentialEpochStaysOddAcrossConcurrentUserOps(t *testing.T) {
	local := NewLocal(LocalDeps{})
	initial := local.ClientCredentialEpoch()[0]
	if initial%2 != 0 {
		t.Fatalf("initial epoch = %d, want even", initial)
	}
	local.beginCredentialMutation()
	e1 := local.ClientCredentialEpoch()[0]
	if e1%2 != 1 || e1 <= initial {
		t.Fatalf("after 1st begin epoch = %d, want odd > %d", e1, initial)
	}
	local.beginCredentialMutation()
	e2 := local.ClientCredentialEpoch()[0]
	if e2%2 != 1 || e2 <= e1 {
		t.Fatalf("after concurrent 2nd begin epoch = %d, want odd > %d", e2, e1)
	}
	local.endCredentialMutation()
	e3 := local.ClientCredentialEpoch()[0]
	if e3%2 != 1 || e3 <= e2 {
		t.Fatalf("after 1st end (2nd still active) epoch = %d, want odd > %d", e3, e2)
	}
	local.endCredentialMutation()
	e4 := local.ClientCredentialEpoch()[0]
	if e4%2 != 0 || e4 <= e3 {
		t.Fatalf("after 2nd end (quiescent) epoch = %d, want even > %d", e4, e3)
	}
}
