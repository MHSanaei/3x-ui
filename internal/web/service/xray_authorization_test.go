package service

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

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
	restore := SetXrayProcessForTest(process)
	t.Cleanup(func() {
		if current := XrayProcess(); current != nil {
			_ = current.Stop()
		}
		_ = process.Stop()
		restore()
		xrayState.holdBack("")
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
	before.MarkInboundAuthorizationRevoked("rot", rotationEmail)
	candidate := rotationCandidate(t, prior, func(inbound *xray.InboundConfig) {
		inbound.Settings = fmt.Appendf(nil, `{"clients":[{"email":%q,"id":%q}],"decryption":"none"}`, rotationEmail, rotationNewID)
	})
	refuseCandidate(t, candidate)
	if currentXrayProcess() != before || !before.IsRunning() {
		t.Fatal("a confirmed credential removal stopped the healthy core")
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
	before.MarkInboundAuthorizationRevoked("wg", rotationEmail)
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
