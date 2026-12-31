package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	rotationEmail = "rotation@example.test"
	rotationOldID = "11111111-1111-4111-8111-111111111111"
	rotationNewID = "22222222-2222-4222-8222-222222222222"
)

func startAuthorizationCore(t *testing.T, cfg *xray.Config) *xray.Process {
	t.Helper()
	setupConflictDB(t)
	stopped := isManuallyStopped.Swap(false)
	ordinary := pendingXrayRestart.Swap(nil)
	queued := pendingXraySessionDrop.Swap(false)
	requested := sessionDropRequestedGen.Load()
	covered := sessionDropCoveredGen.Load()
	sessionDropCoveredGen.Store(requested)
	t.Cleanup(func() {
		isManuallyStopped.Store(stopped)
		pendingXrayRestart.Store(ordinary)
		pendingXraySessionDrop.Store(queued)
		sessionDropRequestedGen.Store(requested)
		sessionDropCoveredGen.Store(covered)
	})
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	process := xray.NewProcess(cfg)
	if err := process.Start(); err != nil {
		t.Fatalf("start fake core: %v", err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	waitForTestProcessAPIPort(t, process, process.GetAPIPort())
	restore := SetXrayProcessForTest(process)
	t.Cleanup(func() {
		if current := XrayProcess(); current != nil {
			_ = current.Stop()
		}
		restore()
		xrayState.setMismatchCause("")
	})
	return process
}

// rotationCandidate changes the first handler and adds a listener another
// process holds, so only the bind guard can refuse the candidate.
func rotationCandidate(t *testing.T, prior *xray.Config, mutate func(*xray.InboundConfig)) *xray.Config {
	t.Helper()
	held, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	candidate := &xray.Config{
		LogConfig:       prior.LogConfig,
		DNSConfig:       []byte(`{"servers":["192.0.2.53"]}`),
		RouterConfig:    prior.RouterConfig,
		OutboundConfigs: prior.OutboundConfigs,
		InboundConfigs:  append([]xray.InboundConfig(nil), prior.InboundConfigs...),
	}
	mutate(&candidate.InboundConfigs[0])
	candidate.InboundConfigs = append(candidate.InboundConfigs, xray.InboundConfig{
		Tag: "busy", Port: held.Addr().(*net.TCPAddr).Port, Protocol: "vless",
		Listen: []byte(`"0.0.0.0"`), Settings: []byte(`{"clients":[],"decryption":"none"}`),
	})
	return candidate
}

func refuseCandidate(t *testing.T, candidate *xray.Config) error {
	t.Helper()
	svc := new(XrayService)
	lock.Lock()
	err := svc.restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, candidate)
	lock.Unlock()
	if err == nil || !strings.Contains(err.Error(), "config refused") {
		t.Fatalf("restart error = %v, want a bind refusal", err)
	}
	return err
}

func vlessRotationConfig(t *testing.T) *xray.Config {
	return &xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		DNSConfig:       []byte(`{"servers":["1.1.1.1"]}`),
		RouterConfig:    []byte(`{"rules":[]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs: []xray.InboundConfig{{
			Tag: "rot", Port: freeLoopbackPort(t), Protocol: "vless", Listen: []byte(`"0.0.0.0"`),
			Settings: fmt.Appendf(nil, `{"clients":[{"email":%q,"id":%q}],"decryption":"none"}`, rotationEmail, rotationOldID),
		}},
	}
}

// A same-email rotation the direct API did not confirm must not leave the old
// credential authenticating behind a refused cold candidate.
func TestRejectedCandidateStopsTheCoreForAnUnconfirmedCredentialRotation(t *testing.T) {
	prior := vlessRotationConfig(t)
	before := startAuthorizationCore(t, prior)
	candidate := rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Settings = fmt.Appendf(nil, `{"clients":[{"email":%q,"id":%q}],"decryption":"none"}`, rotationEmail, rotationNewID)
	})
	refuseCandidate(t, candidate)
	if before.IsRunning() || currentXrayProcess() != before {
		t.Fatal("an unconfirmed credential rotation kept the old core serving")
	}
}

// Once the direct API confirmed the removal, the old credential is gone and a
// refusal may keep the healthy process instead of disconnecting every client.
func TestRejectedCandidateKeepsTheCoreForAConfirmedCredentialRotation(t *testing.T) {
	prior := vlessRotationConfig(t)
	before := startAuthorizationCore(t, prior)
	before.ConfirmUserRemoval("rot", rotationEmail)()
	candidate := rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Settings = fmt.Appendf(nil, `{"clients":[{"email":%q,"id":%q}],"decryption":"none"}`, rotationEmail, rotationNewID)
	})
	refuseCandidate(t, candidate)
	if currentXrayProcess() != before || !before.IsRunning() {
		t.Fatal("a confirmed credential removal stopped the healthy core")
	}
}

// The password of the panel's own bridge admits no client, so clearing the panel outbound withdraws nobody's access.
func TestRejectedCandidateKeepsTheCoreWhenThePanelOutboundIsCleared(t *testing.T) {
	cleared := vlessRotationConfig(t)
	pinned := *cleared
	pinned.InboundConfigs = slices.Clone(cleared.InboundConfigs)
	injectPanelEgress(&pinned, "direct")
	if len(pinned.InboundConfigs) != 3 {
		t.Fatalf("the panel's bridges were not added: %+v", pinned.InboundConfigs)
	}
	before := startAuthorizationCore(t, &pinned)
	refuseCandidate(t, rotationCandidate(t, cleared, func(*xray.InboundConfig) {}))
	if currentXrayProcess() != before || !before.IsRunning() {
		t.Fatal("clearing the panel outbound stopped the healthy core")
	}
}

// Setting the panel outbound adds the bridges to the running core, where their password must admit no client either.
func TestPanelOutboundSetOnARunningCoreKeepsTheCore(t *testing.T) {
	cleared := vlessRotationConfig(t)
	pinned := *cleared
	pinned.InboundConfigs = slices.Clone(cleared.InboundConfigs)
	injectPanelEgress(&pinned, "direct")
	before := startAuthorizationCore(t, cleared)

	var adds atomic.Int32
	port := serveRemovalTestRPC(t, func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		if _, ok := req.(*command.AddInboundRequest); !ok {
			return nil, status.Error(codes.InvalidArgument, "unexpected handler operation")
		}
		adds.Add(1)
		return &command.AddInboundResponse{}, nil
	})
	var api xray.XrayAPI
	if err := api.Init(port); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	diff, ok := xray.ComputeHotDiff(cleared, &pinned)
	if !ok {
		t.Fatal("setting the panel outbound asks for a restart")
	}
	diff.RoutingConfig = nil // the stand-in core serves no routing API
	if failure := applyXrayHotDiffForProcess(before, &api, diff); failure.step != "" || adds.Load() != 2 {
		t.Fatalf("hot apply = %+v after %d adds, want both bridges added", failure, adds.Load())
	}
	before.SetConfig(&pinned)

	lock.Lock()
	err := new(XrayService).restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, &pinned)
	lock.Unlock()
	if err != nil || currentXrayProcess() != before || !before.IsRunning() {
		t.Fatalf("applying the same config again replaced the core: %v", err)
	}
	refuseCandidate(t, rotationCandidate(t, &pinned, func(*xray.InboundConfig) {}))
	if currentXrayProcess() != before || !before.IsRunning() {
		t.Fatal("a refused config stopped the healthy core")
	}
}

// WireGuard peers are rewritten out of settings.clients, so the peer key itself
// must decide whether an unconfirmed rekey still authenticates.
func TestRejectedCandidateStopsTheCoreForAnUnconfirmedPeerRekey(t *testing.T) {
	prior := &xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		DNSConfig:       []byte(`{"servers":["1.1.1.1"]}`),
		RouterConfig:    []byte(`{"rules":[]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs: []xray.InboundConfig{{
			Tag: "wg", Port: freeLoopbackPort(t), Protocol: "wireguard", Listen: []byte(`"0.0.0.0"`),
			Settings: fmt.Appendf(nil, `{"peers":[{"email":%q,"publicKey":"old-key"}]}`, rotationEmail),
		}},
	}
	before := startAuthorizationCore(t, prior)
	candidate := rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Settings = fmt.Appendf(nil, `{"peers":[{"email":%q,"publicKey":"new-key"}]}`, rotationEmail)
	})
	refuseCandidate(t, candidate)
	if before.IsRunning() || currentXrayProcess() != before {
		t.Fatal("an unconfirmed peer rekey kept the old core serving")
	}
}

// A confirmed peer removal is the same evidence as a confirmed client removal.
func TestRejectedCandidateKeepsTheCoreForAConfirmedPeerRemoval(t *testing.T) {
	prior := &xray.Config{
		LogConfig:       []byte(`{"loglevel":"warning"}`),
		DNSConfig:       []byte(`{"servers":["1.1.1.1"]}`),
		RouterConfig:    []byte(`{"rules":[]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs: []xray.InboundConfig{{
			Tag: "wg", Port: freeLoopbackPort(t), Protocol: "wireguard", Listen: []byte(`"0.0.0.0"`),
			Settings: fmt.Appendf(nil, `{"peers":[{"email":%q,"publicKey":"old-key"}]}`, rotationEmail),
		}},
	}
	before := startAuthorizationCore(t, prior)
	before.ConfirmUserRemoval("wg", rotationEmail)()
	candidate := rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Settings = []byte(`{"peers":[]}`)
	})
	refuseCandidate(t, candidate)
	if currentXrayProcess() != before || !before.IsRunning() {
		t.Fatal("a confirmed peer removal stopped the healthy core")
	}
}

func TestRefuseCandidateNamesTheHeldPort(t *testing.T) {
	prior := vlessRotationConfig(t)
	startAuthorizationCore(t, prior)
	candidate := rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Settings = fmt.Appendf(nil, `{"clients":[{"email":%q,"id":%q}],"decryption":"none"}`, rotationEmail, rotationNewID)
	})
	port := candidate.InboundConfigs[len(candidate.InboundConfigs)-1].Port
	err := refuseCandidate(t, candidate)
	if !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("refusal %q does not name port %d", err, port)
	}
}

func TestRejectedCandidateStopsCoreWithReaddedAuthorization(t *testing.T) {
	for _, proto := range []model.Protocol{model.VLESS, model.WireGuard} {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/changed_%t", proto, changed), func(t *testing.T) {
				prior := vlessRotationConfig(t)
				inbound := &prior.InboundConfigs[0]
				inbound.Protocol = string(proto)
				user := map[string]any{"email": rotationEmail, "id": rotationOldID}
				empty := []byte(`{"clients":[],"decryption":"none"}`)
				if proto == model.WireGuard {
					key := func(seed byte) string {
						return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32))
					}
					inbound.Settings = fmt.Appendf(nil, `{"peers":[{"email":%q,"publicKey":%q}]}`, rotationEmail, key(1))
					seed := byte(1)
					if changed {
						seed++
					}
					user = map[string]any{"email": rotationEmail, "publicKey": key(seed), "allowedIPs": []string{"10.0.0.2/32"}}
					empty = []byte(`{"peers":[]}`)
				} else if changed {
					user["id"] = rotationNewID
				}
				ib := &model.Inbound{Tag: inbound.Tag, Protocol: proto}
				prior.InboundConfigs = append(prior.InboundConfigs, xray.InboundConfig{Tag: "api", Port: startAuthorizationHandler(t, changed)})
				before := startAuthorizationCore(t, prior)
				if err := (&SettingService{}).SetRestartXrayOnClientDisable(false); err != nil {
					t.Fatal(err)
				}
				local := runtime.NewLocal((&XrayService{}).LocalRuntimeDeps())
				if err := local.RemoveUser(t.Context(), ib, rotationEmail); err != nil {
					t.Fatalf("initial confirmed removal: %v", err)
				}
				if changed {
					errs := local.AddUsers(t.Context(), ib, []runtime.UserAddOp{{User: user}})
					if status.Code(errs[0]) != codes.Unavailable {
						t.Fatalf("expected indeterminate add, got %v", errs[0])
					}
				} else if err := local.AddUser(t.Context(), ib, user); err != nil {
					t.Fatalf("confirmed re-add: %v", err)
				}
				if err := local.RemoveUser(t.Context(), ib, rotationEmail); status.Code(err) != codes.Unavailable {
					t.Fatalf("expected indeterminate second removal, got %v", err)
				}
				refuseCandidate(t, rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
					inbound.Settings = empty
				}))
				if before.IsRunning() {
					t.Fatal("the refused candidate left re-added authorization live")
				}
			})
		}
	}
}

func startAuthorizationHandler(t *testing.T, ambiguousAdd bool) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var removals atomic.Int32
	core := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		switch request := req.(type) {
		case *command.GetInboundUserRequest:
			return &command.GetInboundUserResponse{Users: []*protocol.User{{Email: rotationEmail}}}, nil
		case *command.AlterInboundRequest:
			mutation, err := request.Operation.GetInstance()
			if err != nil {
				return nil, err
			}
			switch mutation.(type) {
			case *command.RemoveUserOperation:
				if removals.Add(1) == 1 {
					return &command.AlterInboundResponse{}, nil
				}
			case *command.AddUserOperation:
				if !ambiguousAdd {
					return &command.AlterInboundResponse{}, nil
				}
			}
			return nil, status.Error(codes.Unavailable, "fixture did not confirm mutation")
		default:
			return nil, fmt.Errorf("unexpected request %T", req)
		}
	}))
	command.RegisterHandlerServiceServer(core, command.UnimplementedHandlerServiceServer{})
	go func() { _ = core.Serve(listener) }()
	t.Cleanup(core.Stop)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", listener.Addr().String())
	return freeLoopbackPort(t)
}

func TestRejectedCandidateKeepsCoreForAnEquivalentHandlerRename(t *testing.T) {
	prior := vlessRotationConfig(t)
	before := startAuthorizationCore(t, prior)
	refuseCandidate(t, rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Tag = "renamed"
	}))
	if currentXrayProcess() != before || !before.IsRunning() {
		t.Fatal("an equivalent rename stopped the healthy core")
	}
}
