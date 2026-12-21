package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const testedTargetedCutoffDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

type cutoffFakeAPI struct {
	command.UnimplementedHandlerServiceServer
	mu         sync.Mutex
	removals   []string
	removeErrs map[string]error
	onRemove   func(tag, email string)
}

func (a *cutoffFakeAPI) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.GetOperation().GetInstance()
	if err != nil {
		return nil, err
	}
	removal, ok := op.(*command.RemoveUserOperation)
	if !ok {
		return &command.AlterInboundResponse{}, nil
	}
	tag, email := req.GetTag(), removal.GetEmail()
	a.mu.Lock()
	a.removals = append(a.removals, tag+":"+email)
	removeErr := a.removeErrs[email]
	onRemove := a.onRemove
	a.mu.Unlock()
	if onRemove != nil {
		onRemove(tag, email)
	}
	if removeErr != nil {
		return nil, removeErr
	}
	return &command.AlterInboundResponse{}, nil
}

func (a *cutoffFakeAPI) removalsSnapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.removals...)
}

func (a *cutoffFakeAPI) setRemoveError(email string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.removeErrs == nil {
		a.removeErrs = make(map[string]error)
	}
	a.removeErrs[email] = err
}

func (a *cutoffFakeAPI) setOnRemove(fn func(tag, email string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onRemove = fn
}

type cutoffInboundSpec struct {
	tag      string
	protocol model.Protocol
	settings string
	stream   string
	emails   []string
}

type cutoffFixture struct {
	db       *gorm.DB
	process  *xray.Process
	api      *cutoffFakeAPI
	inbounds []*model.Inbound
}

func ssCutoffSettings(t *testing.T, method, network string, emails ...string) string {
	t.Helper()
	clients := make([]map[string]any, 0, len(emails))
	for _, email := range emails {
		clients = append(clients, map[string]any{
			"method": method, "password": "pw-" + email, "email": email, "enable": true,
		})
	}
	raw, err := json.Marshal(map[string]any{
		"method": method, "network": network, "clients": clients,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func vlessCutoffSettings(t *testing.T, emails ...string) string {
	t.Helper()
	clients := make([]map[string]any, 0, len(emails))
	for i, email := range emails {
		clients = append(clients, map[string]any{
			"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), "email": email, "enable": true,
		})
	}
	raw, err := json.Marshal(map[string]any{"decryption": "none", "clients": clients})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func setupCutoffFixture(t *testing.T, specs []cutoffInboundSpec) *cutoffFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	cleanupPG, err := testpg.IsolatePackage("targeted_cutoff")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanupPG)
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	sessionDropMu.Lock()
	alignedGen := max(sessionDropRequestedGen.Load(), sessionDropCoveredGen.Load())
	sessionDropRequestedGen.Store(alignedGen)
	sessionDropCoveredGen.Store(alignedGen)
	pendingXraySessionDrop.Store(false)
	pendingDropProcess.Store(nil)
	sessionDropMu.Unlock()
	xrayState.setPendingRecovery(nil)
	xrayState.setLaunching(nil)
	setRestartOnClientDisable(t, false)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := writeFakeCutoffCore(); err != nil {
		t.Fatal(err)
	}

	api := &cutoffFakeAPI{}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	command.RegisterHandlerServiceServer(srv, api)
	statsService.RegisterStatsServiceServer(srv, fakeProbeStatsServer{})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", ln.Addr().String())
	useFreeXrayAPIPort(t)

	db := database.GetDB()
	clientIDs := map[string]string{}
	clientPasswords := map[string]string{}
	var inbounds []*model.Inbound
	for i, spec := range specs {
		stream := spec.stream
		if stream == "" {
			stream = `{"network":"tcp","security":"none"}`
		}
		inbound := &model.Inbound{
			UserId: 1, Tag: spec.tag, Port: freeLoopbackPort(t), Enable: true,
			Protocol: spec.protocol, Settings: spec.settings, StreamSettings: stream,
		}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		var clients []model.Client
		for j, email := range spec.emails {
			id, ok := clientIDs[email]
			if !ok {
				id = fmt.Sprintf("10000000-0000-4000-8000-%012d", len(clientIDs)+1)
				clientIDs[email] = id
				clientPasswords[email] = "pw-" + email
			}
			clients = append(clients, model.Client{
				Email: email, ID: id, Password: clientPasswords[email],
				Enable: true, SubID: fmt.Sprintf("sub-%d-%d", i, j),
			})
		}
		if err := (&ClientService{}).SyncInbound(nil, inbound.Id, clients); err != nil {
			t.Fatal(err)
		}
		inbounds = append(inbounds, inbound)
	}

	process := startFakeCore(t)
	if pendingXraySessionDrop.Load() || sessionDropRequestedGen.Load() != sessionDropCoveredGen.Load() ||
		xrayState.hasUnreapedChild() || xrayState.hotStateUnconfirmed() || xrayState.isOwnershipUnverified() {
		t.Fatal("cutoff fixture did not start from clean lifecycle and session-drop baseline")
	}
	prevMgr := panelruntime.GetManager()
	panelruntime.SetManager(panelruntime.NewManager((&XrayService{}).LocalRuntimeDeps()))
	t.Cleanup(func() { panelruntime.SetManager(prevMgr) })
	return &cutoffFixture{db: db, process: process, api: api, inbounds: inbounds}
}

func writeFakeCutoffCore() error {
	return os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755)
}

func (f *cutoffFixture) markCapable(t *testing.T, processes ...*xray.Process) {
	t.Helper()
	if len(processes) == 0 {
		processes = []*xray.Process{f.process}
	}
	_, hadDigest := verifiedTargetedCutoffDigests[testedTargetedCutoffDigest]
	verifiedTargetedCutoffDigests[testedTargetedCutoffDigest] = struct{}{}
	prev := processExecutableIdentity
	processExecutableIdentity = func(process *xray.Process) string {
		for _, capable := range processes {
			if process == capable {
				return testedTargetedCutoffDigest
			}
		}
		return ""
	}
	t.Cleanup(func() {
		processExecutableIdentity = prev
		if !hadDigest {
			delete(verifiedTargetedCutoffDigests, testedTargetedCutoffDigest)
		}
	})
}

func cutoffRemovalBatch(inbound *model.Inbound, email string) *trafficMutationBatch {
	return &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{
		action: trafficRemoveUser, inbound: *inbound, email: email,
	}}}
}

func TestTargetedCutoffInboundConfigEligibility(t *testing.T) {
	const validSS = `{"method":"aes-256-gcm","network":"tcp,udp","clients":[{"method":"aes-256-gcm","password":"pw","email":"u@test"}]}`
	for _, tc := range []struct {
		name   string
		cfg    xray.InboundConfig
		wanted bool
	}{
		{name: "default stream", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(validSS),
		}, wanted: true},
		{name: "tcp stream", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none"}`),
		}, wanted: true},
		{name: "panel tcpSettings empty object", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none","tcpSettings":{}}`),
		}, wanted: true},
		{name: "panel tcpSettings explicit noop", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none","tcpSettings":{"acceptProxyProtocol":false,"header":{"type":"none"}}}`),
		}, wanted: true},
		{name: "raw stream with noop rawSettings", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"raw","security":"none","rawSettings":{"acceptProxyProtocol":false,"header":{"type":"none"}}}`),
		}, wanted: true},
		{name: "tcpSettings proxy protocol true", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none","tcpSettings":{"acceptProxyProtocol":true}}`),
		}},
		{name: "tcpSettings http header", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none","tcpSettings":{"acceptProxyProtocol":false,"header":{"type":"http"}}}`),
		}},
		{name: "tcpSettings extra option", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none","tcpSettings":{"unknown":1}}`),
		}},
		{name: "both tcpSettings and rawSettings", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","tcpSettings":{},"rawSettings":{}}`),
		}},
		{name: "network raw with tcpSettings conflict", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"raw","tcpSettings":{}}`),
		}},
		{name: "legacy single-user password", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp","password":"secret"}`),
		}},
		{name: "per-client alternate cipher", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp","clients":[{"method":"chacha20-ietf-poly1305","password":"pw","email":"u@test"}]}`),
		}},
		{name: "vless", cfg: xray.InboundConfig{
			Protocol: "vless",
			Settings: json_util.RawMessage(validSS),
		}},
		{name: "chacha", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"chacha20-ietf-poly1305","network":"tcp,udp","clients":[{"password":"pw","email":"u@test"}]}`),
		}},
		{name: "ss2022", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"2022-blake3-aes-256-gcm","network":"tcp,udp","clients":[{"password":"pw","email":"u@test"}]}`),
		}},
		{name: "tcp only", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp","clients":[{"password":"pw","email":"u@test"}]}`),
		}},
		{name: "ws transport", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"ws","security":"none"}`),
		}},
		{name: "tls security", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"tls"}`),
		}},
		{name: "extra stream option", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(validSS),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none","sockopt":{}}`),
		}},
		{name: "malformed settings", cfg: xray.InboundConfig{
			Protocol: "shadowsocks", Settings: json_util.RawMessage(`{`),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := inboundConfigSupportsTargetedCutoff(&tc.cfg); got != tc.wanted {
				t.Fatalf("inboundConfigSupportsTargetedCutoff = %v, want %v", got, tc.wanted)
			}
		})
	}
	if inboundConfigSupportsTargetedCutoff(nil) {
		t.Fatal("nil inbound must not be eligible")
	}

	t.Run("panel-saved inbound after GetXrayConfig", func(t *testing.T) {
		setupConflictDB(t)
		const panelStream = `{"network":"tcp","security":"none","externalProxy":[],"tcpSettings":{"acceptProxyProtocol":false,"header":{"type":"none"}}}`
		ib := &model.Inbound{
			UserId: 1, Tag: "panel-ss", Port: freeLoopbackPort(t), Enable: true,
			Protocol:       model.Shadowsocks,
			Settings:       `{"method":"aes-256-gcm","network":"tcp,udp","clients":[{"password":"pw-a","email":"a@panel","enable":true}]}`,
			StreamSettings: panelStream,
		}
		if err := database.GetDB().Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{{
			Email: "a@panel", Password: "pw-a", Enable: true, SubID: "sub-panel",
		}}); err != nil {
			t.Fatal(err)
		}
		cfg, err := (&XrayService{}).GetXrayConfig()
		if err != nil {
			t.Fatalf("GetXrayConfig: %v", err)
		}
		if !runningInboundSupportsTargetedCutoff(cfg, "panel-ss") {
			t.Fatal("panel-generated plain Shadowsocks TCP inbound failed targeted-cutoff eligibility")
		}
	})
}

func TestTargetedCutoffVerifiedBatchSkipsLocalRestart(t *testing.T) {
	const emailA, emailB = "cutoff-a@test", "cutoff-b@test"
	fx := setupCutoffFixture(t, []cutoffInboundSpec{{
		tag: "targeted-ss", protocol: model.Shadowsocks,
		settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", emailA, emailB),
		emails:   []string{emailA, emailB},
	}})
	for _, row := range []xray.ClientTraffic{
		{Email: emailA, InboundId: fx.inbounds[0].Id, Enable: true, Total: 10, Up: 10},
		{Email: emailB, InboundId: fx.inbounds[0].Id, Enable: true, Total: 1000},
	} {
		if err := fx.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if processSupportsTargetedCutoff(fx.process) {
		t.Fatal("fixture process unexpectedly claims capability before verification")
	}
	fx.markCapable(t)
	requestedBefore := sessionDropRequestedGen.Load()
	coveredBefore := sessionDropCoveredGen.Load()

	needRestart, disabled, err := (&InboundService{}).AddTraffic(nil, nil)
	if err != nil || !disabled || needRestart {
		t.Fatalf("AddTraffic = (restart=%v, disabled=%v, err=%v), want (false, true, nil)", needRestart, disabled, err)
	}
	if got := fx.api.removalsSnapshot(); len(got) != 1 || got[0] != "targeted-ss:"+emailA {
		t.Fatalf("removals = %v, want [targeted-ss:%s]", got, emailA)
	}
	if pendingXraySessionDrop.Load() {
		t.Fatal("verified targeted cutoff queued a full core replacement")
	}
	if sessionDropRequestedGen.Load() != requestedBefore || sessionDropCoveredGen.Load() != coveredBefore {
		t.Fatal("verified targeted cutoff changed the generation coordinator")
	}
	if XrayProcess() != fx.process || !fx.process.IsRunning() {
		t.Fatal("verified targeted cutoff replaced the serving core")
	}
	remaining := xray.ClientEmails(fx.process.GetConfig())
	if _, ok := remaining[emailA]; ok {
		t.Fatal("removed client remained in the applied snapshot")
	}
	if _, ok := remaining[emailB]; !ok {
		t.Fatal("healthy control client left the applied snapshot")
	}
	(&XrayService{}).ApplyPendingDepletionRestart()
	if XrayProcess() != fx.process {
		t.Fatal("unexpected replacement after verified batch")
	}
	var trafficA, trafficB xray.ClientTraffic
	if err := fx.db.Where("email = ?", emailA).First(&trafficA).Error; err != nil {
		t.Fatal(err)
	}
	if err := fx.db.Where("email = ?", emailB).First(&trafficB).Error; err != nil {
		t.Fatal(err)
	}
	if trafficA.Enable || trafficA.Up != 10 || trafficA.Total != 10 {
		t.Fatalf("depleted client accounting changed: %+v", trafficA)
	}
	if !trafficB.Enable {
		t.Fatal("healthy control client was disabled")
	}
}

func TestTargetedCutoffExistingPendingGenerationIsPreserved(t *testing.T) {
	const email = "pending@test"
	fx := setupCutoffFixture(t, []cutoffInboundSpec{{
		tag: "pending-ss", protocol: model.Shadowsocks,
		settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", email),
		emails:   []string{email},
	}})
	fx.markCapable(t)
	markSessionDropPending()
	requested := sessionDropRequestedGen.Load()
	covered := sessionDropCoveredGen.Load()
	if !pendingXraySessionDrop.Load() {
		t.Fatal("fixture did not arm an earlier pending generation")
	}

	batch := cutoffRemovalBatch(fx.inbounds[0], email)
	if restart := (&InboundService{}).applyTrafficMutationBatch(batch); restart {
		t.Fatal("supported removal unexpectedly required restart")
	}
	if !batch.localOutcome.removalsConfirmed || batch.localOutcome.process != fx.process {
		t.Fatal("verified removal did not record process-bound confirmation")
	}
	queueLocalDepletionRestart(batch)
	if !pendingXraySessionDrop.Load() {
		t.Fatal("verified batch cleared an earlier pending generation")
	}
	if sessionDropRequestedGen.Load() != requested || sessionDropCoveredGen.Load() != covered {
		t.Fatal("verified batch advanced or replaced the earlier generation")
	}
	if pendingDropProcess.Load() != fx.process {
		t.Fatal("verified batch changed the process of the pending generation")
	}
}

func TestTargetedCutoffFallbackCases(t *testing.T) {
	notFoundErr := status.Error(codes.NotFound, "User not found.")
	unavailableErr := status.Error(codes.Unavailable, "transport lost")

	for _, tc := range []struct {
		name         string
		specs        []cutoffInboundSpec
		emails       []string
		capable      bool
		errorsByMail map[string]error
		retire       bool
		manualStop   bool
		databaseHold bool
		wantRestart  bool
		wantPending  bool
		wantOutcome  bool
		wantRemovals int
	}{
		{
			name: "unknown build identity",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "unknown@test"),
				emails:   []string{"unknown@test"},
			}},
			emails: []string{"unknown@test"}, capable: false,
			wantPending: true, wantRemovals: 1,
		},
		{
			name: "unsupported protocol",
			specs: []cutoffInboundSpec{{
				tag: "vless", protocol: model.VLESS,
				settings: vlessCutoffSettings(t, "vless@test"), emails: []string{"vless@test"},
			}},
			emails: []string{"vless@test"}, capable: true,
			wantPending: true, wantRemovals: 1,
		},
		{
			name: "mixed supported and unsupported",
			specs: []cutoffInboundSpec{
				{
					tag: "ss", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "mixed-ss@test"),
					emails:   []string{"mixed-ss@test"},
				},
				{
					tag: "vless", protocol: model.VLESS,
					settings: vlessCutoffSettings(t, "mixed-vless@test"), emails: []string{"mixed-vless@test"},
				},
			},
			emails: []string{"mixed-ss@test", "mixed-vless@test"}, capable: true,
			wantPending: true, wantRemovals: 2,
		},
		{
			name: "raw not found normalized",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "absent@test"),
				emails:   []string{"absent@test"},
			}},
			emails: []string{"absent@test"}, capable: true,
			errorsByMail: map[string]error{"absent@test": notFoundErr},
			wantPending:  true, wantRemovals: 1,
		},
		{
			name: "ambiguous transport error",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "lost@test"),
				emails:   []string{"lost@test"},
			}},
			emails: []string{"lost@test"}, capable: true,
			errorsByMail: map[string]error{"lost@test": unavailableErr},
			wantRestart:  true, wantPending: true, wantRemovals: 1,
		},
		{
			name: "shared client all removals succeed",
			specs: []cutoffInboundSpec{
				{
					tag: "ss-one", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared@test"),
					emails:   []string{"shared@test"},
				},
				{
					tag: "ss-two", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared@test"),
					emails:   []string{"shared@test"},
				},
			},
			emails: []string{"shared@test"}, capable: true,
			wantPending: false, wantOutcome: true, wantRemovals: 2,
		},
		{
			name: "shared client partial failure",
			specs: []cutoffInboundSpec{
				{
					tag: "ss-one", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared-fail@test"),
					emails:   []string{"shared-fail@test"},
				},
				{
					tag: "ss-two", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared-fail@test"),
					emails:   []string{"shared-fail@test"},
				},
			},
			emails: []string{"shared-fail@test"}, capable: true,
			errorsByMail: map[string]error{"shared-fail@test": unavailableErr},
			wantRestart:  true, wantPending: true, wantRemovals: 2,
		},
		{
			name: "process retired during removal",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "retired@test"),
				emails:   []string{"retired@test"},
			}},
			emails: []string{"retired@test"}, capable: true, retire: true,
			wantRestart: true, wantPending: true, wantRemovals: 1,
		},
		{
			name: "manual stop active",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "manual@test"),
				emails:   []string{"manual@test"},
			}},
			emails: []string{"manual@test"}, capable: true, manualStop: true,
			wantPending: true, wantOutcome: false, wantRemovals: 1,
		},
		{
			name: "database restore fencing",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "restore@test"),
				emails:   []string{"restore@test"},
			}},
			emails: []string{"restore@test"}, capable: true, databaseHold: true,
			wantPending: true, wantOutcome: false, wantRemovals: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupCutoffFixture(t, tc.specs)
			if tc.capable {
				fx.markCapable(t)
			}
			for email, err := range tc.errorsByMail {
				fx.api.setRemoveError(email, err)
			}
			if tc.retire {
				fx.api.setOnRemove(func(_, _ string) { fx.process.Retire() })
			}
			batch := &trafficMutationBatch{}
			for _, inbound := range fx.inbounds {
				for _, email := range tc.emails {
					inboundHasEmail := false
					for _, spec := range tc.specs {
						if spec.tag == inbound.Tag {
							for _, candidate := range spec.emails {
								if candidate == email {
									inboundHasEmail = true
								}
							}
						}
					}
					if inboundHasEmail {
						batch.localPlans = append(batch.localPlans, trafficLocalApplyPlan{
							action: trafficRemoveUser, inbound: *inbound, email: email,
						})
					}
				}
			}
			if tc.manualStop {
				isManuallyStopped.Store(true)
			}
			if tc.databaseHold {
				databaseWork.Lock()
				databaseWork.drained = make(chan struct{})
				databaseWork.Unlock()
				t.Cleanup(resumeDatabaseWork)
			}
			restart := (&InboundService{}).applyTrafficMutationBatch(batch)
			if restart != tc.wantRestart {
				t.Fatalf("applyTrafficMutationBatch restart = %v, want %v", restart, tc.wantRestart)
			}
			if got := len(fx.api.removalsSnapshot()); got != tc.wantRemovals {
				t.Fatalf("removal RPCs = %d, want %d (%v)", got, tc.wantRemovals, fx.api.removalsSnapshot())
			}
			if batch.localOutcome.removalsConfirmed != tc.wantOutcome {
				t.Fatalf("batch outcome confirmed = %v, want %v", batch.localOutcome.removalsConfirmed, tc.wantOutcome)
			}
			queueLocalDepletionRestart(batch)
			if got := pendingXraySessionDrop.Load(); got != tc.wantPending {
				t.Fatalf("pending session drop = %v, want %v", got, tc.wantPending)
			}
			if tc.wantPending {
				if pendingDropProcess.Load() != fx.process {
					t.Fatal("fallback did not retain the serving process reference")
				}
			}
		})
	}
}

func TestTargetedCutoffSkippedApplyHasNoProof(t *testing.T) {
	const email = "skipped@test"
	fx := setupCutoffFixture(t, []cutoffInboundSpec{{
		tag: "skipped-ss", protocol: model.Shadowsocks,
		settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", email),
		emails:   []string{email},
	}})
	fx.markCapable(t)
	batch := cutoffRemovalBatch(fx.inbounds[0], email)
	if batch.localOutcome.removalsConfirmed {
		t.Fatal("new batch outcome defaulted to confirmed")
	}
	queueLocalDepletionRestart(batch)
	if !pendingXraySessionDrop.Load() {
		t.Fatal("batch without an apply outcome did not retain fallback")
	}
}

func TestLocalRemoveUserCutoffEvidenceRequiresRawSuccessAndStableOwner(t *testing.T) {
	const email = "evidence@test"
	fx := setupCutoffFixture(t, []cutoffInboundSpec{{
		tag: "evidence-ss", protocol: model.Shadowsocks,
		settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", email),
		emails:   []string{email},
	}})
	inbound := fx.inbounds[0]
	port := fx.process.GetAPIPort()

	t.Run("success on expected owner", func(t *testing.T) {
		local := panelruntime.NewLocal(panelruntime.LocalDeps{
			APIPort:             func() int { return port },
			UserMutationProcess: func(int) *xray.Process { return fx.process },
		})
		confirmed, err := local.RemoveUserWithCutoffEvidence(t.Context(), inbound, email, fx.process)
		if err != nil || !confirmed {
			t.Fatalf("confirmed=%v err=%v, want true nil", confirmed, err)
		}
	})
	t.Run("nil expected process", func(t *testing.T) {
		local := panelruntime.NewLocal(panelruntime.LocalDeps{
			APIPort:             func() int { return port },
			UserMutationProcess: func(int) *xray.Process { return fx.process },
		})
		confirmed, err := local.RemoveUserWithCutoffEvidence(t.Context(), inbound, email, nil)
		if err != nil || confirmed {
			t.Fatalf("confirmed=%v err=%v, want false nil", confirmed, err)
		}
	})
	t.Run("missing resolver", func(t *testing.T) {
		local := panelruntime.NewLocal(panelruntime.LocalDeps{APIPort: func() int { return port }})
		confirmed, err := local.RemoveUserWithCutoffEvidence(t.Context(), inbound, email, fx.process)
		if err != nil || confirmed {
			t.Fatalf("confirmed=%v err=%v, want false nil", confirmed, err)
		}
	})
	t.Run("raw not found is not confirmed", func(t *testing.T) {
		fx.api.setRemoveError(email, status.Error(codes.NotFound, "User not found."))
		t.Cleanup(func() { fx.api.setRemoveError(email, nil) })
		local := panelruntime.NewLocal(panelruntime.LocalDeps{
			APIPort:             func() int { return port },
			UserMutationProcess: func(int) *xray.Process { return fx.process },
		})
		confirmed, err := local.RemoveUserWithCutoffEvidence(t.Context(), inbound, email, fx.process)
		if err == nil || confirmed {
			t.Fatalf("confirmed=%v err=%v, want false and the raw RPC error", confirmed, err)
		}
	})
	t.Run("owner changed during RPC", func(t *testing.T) {
		other := &xray.Process{}
		resolveCalls := 0
		local := panelruntime.NewLocal(panelruntime.LocalDeps{
			APIPort: func() int { return port },
			UserMutationProcess: func(int) *xray.Process {
				resolveCalls++
				if resolveCalls <= 1 {
					return fx.process
				}
				return other
			},
		})
		confirmed, err := local.RemoveUserWithCutoffEvidence(t.Context(), inbound, email, fx.process)
		if err != nil || confirmed {
			t.Fatalf("confirmed=%v err=%v, want false nil after owner change", confirmed, err)
		}
	})
}

func TestTargetedCutoffDefaultProductionFailClosedAndAddOnlySkipsIdentity(t *testing.T) {
	const email = "default@test"
	fx := setupCutoffFixture(t, []cutoffInboundSpec{{
		tag: "default-ss", protocol: model.Shadowsocks,
		settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", email),
		emails:   []string{email},
	}})

	var identityCalls int
	prev := processExecutableIdentity
	processExecutableIdentity = func(*xray.Process) string {
		identityCalls++
		return testedTargetedCutoffDigest
	}
	t.Cleanup(func() { processExecutableIdentity = prev })

	// Add-only batches must not probe executable identity at all.
	addBatch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{
		action: trafficAddUser, inbound: *fx.inbounds[0],
		client: map[string]any{"email": "new@test", "password": "pw", "method": "aes-256-gcm"},
	}}}
	(&InboundService{}).applyTrafficMutationBatch(addBatch)
	if identityCalls != 0 {
		t.Fatalf("add-only batch probed executable identity %d times, want 0", identityCalls)
	}

	// Default empty production allowlist must fail closed without probing identity.
	batch := cutoffRemovalBatch(fx.inbounds[0], email)
	if restart := (&InboundService{}).applyTrafficMutationBatch(batch); restart {
		t.Fatal("default fallback removal unexpectedly set needRestart")
	}
	if batch.localOutcome.removalsConfirmed {
		t.Fatal("unverified digest confirmed targeted cutoff on default allowlist")
	}
	queueLocalDepletionRestart(batch)
	if !pendingXraySessionDrop.Load() {
		t.Fatal("default allowlist did not retain fallback restart")
	}
	if identityCalls != 0 {
		t.Fatalf("empty default allowlist probed executable identity %d times, want 0", identityCalls)
	}

	// Nonempty allowlist probes identity and still rejects unknown digests.
	const otherDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	verifiedTargetedCutoffDigests[otherDigest] = struct{}{}
	t.Cleanup(func() { delete(verifiedTargetedCutoffDigests, otherDigest) })
	batch2 := cutoffRemovalBatch(fx.inbounds[0], email)
	if restart := (&InboundService{}).applyTrafficMutationBatch(batch2); restart {
		t.Fatal("unknown digest fallback removal unexpectedly set needRestart")
	}
	if batch2.localOutcome.removalsConfirmed {
		t.Fatal("unknown digest confirmed targeted cutoff against nonempty allowlist")
	}
	if identityCalls != 1 {
		t.Fatalf("nonempty allowlist probed executable identity %d times, want 1", identityCalls)
	}
}

func TestTargetedCutoffLifecycleFences(t *testing.T) {
	const targetEmail, healthyEmail = "fence-target@test", "fence-healthy@test"

	t.Run("same-owner stale hot config publication during removal rejects proof", func(t *testing.T) {
		fx := setupCutoffFixture(t, []cutoffInboundSpec{{
			tag: "hot-ss", protocol: model.Shadowsocks,
			settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", targetEmail, healthyEmail),
			emails:   []string{targetEmail, healthyEmail},
		}})
		for _, row := range []xray.ClientTraffic{
			{Email: targetEmail, InboundId: fx.inbounds[0].Id, Enable: true, Total: 10, Up: 10},
			{Email: healthyEmail, InboundId: fx.inbounds[0].Id, Enable: true, Total: 1000},
		} {
			if err := fx.db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
		}
		fx.markCapable(t)

		// Capture a stale candidate built before the disable commits.
		staleCandidate, err := (&XrayService{}).GetXrayConfig()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := xray.ClientEmails(staleCandidate)[targetEmail]; !ok {
			t.Fatal("stale candidate did not include target before disable")
		}

		removeEntered := make(chan struct{})
		releaseRemove := make(chan struct{})
		fx.api.setOnRemove(func(_, _ string) {
			close(removeEntered)
			<-releaseRemove
		})

		type addResult struct {
			restart  bool
			disabled bool
			err      error
		}
		done := make(chan addResult, 1)
		go func() {
			restart, disabled, addErr := (&InboundService{}).AddTraffic(nil, nil)
			done <- addResult{restart: restart, disabled: disabled, err: addErr}
		}()

		<-removeEntered
		// Simulate a same-owner hot apply replacing the running snapshot with the stale candidate.
		lock.Lock()
		fx.process.SetConfig(staleCandidate)
		lock.Unlock()
		close(releaseRemove)

		res := <-done
		fx.api.setOnRemove(nil)
		if res.err != nil || !res.disabled || res.restart {
			t.Fatalf("AddTraffic = %+v, want disabled=true restart=false err=nil", res)
		}
		if !pendingXraySessionDrop.Load() {
			t.Fatal("same-owner hot config race did not fall back to session drop")
		}
		(&XrayService{}).ApplyPendingDepletionRestart()
		replaced := XrayProcess()
		if replaced == nil || replaced == fx.process || !replaced.IsRunning() {
			t.Fatal("fallback ApplyPendingDepletionRestart did not replace the serving core")
		}
		roster := xray.ClientEmails(replaced.GetConfig())
		if _, leaked := roster[targetEmail]; leaked {
			t.Fatal("depleted client survived in replaced core roster after stale hot-config race")
		}
		if _, kept := roster[healthyEmail]; !kept {
			t.Fatal("healthy client missing from replaced core roster")
		}
	})

	t.Run("cold core replacement during removal rejects proof", func(t *testing.T) {
		fx := setupCutoffFixture(t, []cutoffInboundSpec{{
			tag: "cold-ss", protocol: model.Shadowsocks,
			settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", targetEmail, healthyEmail),
			emails:   []string{targetEmail, healthyEmail},
		}})
		fx.markCapable(t)

		removeEntered := make(chan struct{})
		releaseRemove := make(chan struct{})
		fx.api.setOnRemove(func(_, _ string) {
			close(removeEntered)
			<-releaseRemove
		})

		batch := cutoffRemovalBatch(fx.inbounds[0], targetEmail)
		done := make(chan bool, 1)
		go func() {
			done <- (&InboundService{}).applyTrafficMutationBatch(batch)
		}()

		<-removeEntered
		replacement := startFakeCore(t)
		fx.markCapable(t, fx.process, replacement)
		close(releaseRemove)
		<-done
		fx.api.setOnRemove(nil)

		if batch.localOutcome.removalsConfirmed {
			t.Fatal("cold replacement during removal still confirmed cutoff proof")
		}
		queueLocalDepletionRestart(batch)
		if !pendingXraySessionDrop.Load() || pendingDropProcess.Load() != replacement {
			t.Fatal("cold replacement race did not queue fallback for the new serving core")
		}
	})

	t.Run("config change between apply and queue rejects proof", func(t *testing.T) {
		fx := setupCutoffFixture(t, []cutoffInboundSpec{{
			tag: "between-ss", protocol: model.Shadowsocks,
			settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", targetEmail, healthyEmail),
			emails:   []string{targetEmail, healthyEmail},
		}})
		fx.markCapable(t)
		batch := cutoffRemovalBatch(fx.inbounds[0], targetEmail)
		if (&InboundService{}).applyTrafficMutationBatch(batch) {
			t.Fatal("applyTrafficMutationBatch unexpectedly flagged restart")
		}
		if !batch.localOutcome.removalsConfirmed || batch.localOutcome.config == nil {
			t.Fatal("stable apply did not bind proof to amended config")
		}
		nextCfg := *batch.localOutcome.config
		lock.Lock()
		fx.process.SetConfig(&nextCfg)
		lock.Unlock()

		queueLocalDepletionRestart(batch)
		if !pendingXraySessionDrop.Load() {
			t.Fatal("config swap between apply and queue did not fall back to session drop")
		}
	})

	t.Run("contended lifecycle lock at queue falls back without blocking", func(t *testing.T) {
		fx := setupCutoffFixture(t, []cutoffInboundSpec{{
			tag: "busy-ss", protocol: model.Shadowsocks,
			settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", targetEmail, healthyEmail),
			emails:   []string{targetEmail, healthyEmail},
		}})
		fx.markCapable(t)
		batch := cutoffRemovalBatch(fx.inbounds[0], targetEmail)
		if (&InboundService{}).applyTrafficMutationBatch(batch) || !batch.localOutcome.removalsConfirmed {
			t.Fatal("expected clean confirmed batch before lock contention")
		}

		lock.Lock()
		queueLocalDepletionRestart(batch)
		lock.Unlock()

		if !pendingXraySessionDrop.Load() {
			t.Fatal("contended lifecycle lock did not trigger fallback session drop")
		}
	})

	t.Run("unconfirmed hot state or pending recovery rejects proof", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			arm   func(t *testing.T, fx *cutoffFixture)
			after bool
		}{
			{
				name: "unconfirmed hot state during apply",
				arm: func(t *testing.T, _ *cutoffFixture) {
					xrayState.markHotStateUnconfirmed()
					t.Cleanup(func() {
						xrayState.mu.Lock()
						xrayState.unconfirmed = false
						xrayState.causes.unconfirmed = ""
						xrayState.mu.Unlock()
					})
				},
			},
			{
				name: "pending recovery between apply and queue",
				arm: func(t *testing.T, fx *cutoffFixture) {
					xrayState.setPendingRecovery(&xrayRecoveryCandidate{config: fx.process.GetConfig()})
					t.Cleanup(func() { xrayState.setPendingRecovery(nil) })
				},
				after: true,
			},
			{
				name: "manual stop between apply and queue",
				arm: func(t *testing.T, _ *cutoffFixture) {
					isManuallyStopped.Store(true)
					t.Cleanup(func() { isManuallyStopped.Store(false) })
				},
				after: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fx := setupCutoffFixture(t, []cutoffInboundSpec{{
					tag: "state-ss", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", targetEmail, healthyEmail),
					emails:   []string{targetEmail, healthyEmail},
				}})
				fx.markCapable(t)
				if !tc.after {
					tc.arm(t, fx)
				}
				batch := cutoffRemovalBatch(fx.inbounds[0], targetEmail)
				(&InboundService{}).applyTrafficMutationBatch(batch)
				if tc.after {
					if !batch.localOutcome.removalsConfirmed {
						t.Fatal("expected confirmed batch prior to late state transition")
					}
					tc.arm(t, fx)
				} else if batch.localOutcome.removalsConfirmed {
					t.Fatal("invalid lifecycle state still produced confirmed proof")
				}
				queueLocalDepletionRestart(batch)
				if !pendingXraySessionDrop.Load() {
					t.Fatal("invalid lifecycle state did not retain fallback session drop")
				}
			})
		}
	})
}
