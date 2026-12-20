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

const testedTargetedCutoffBuild = "linux/amd64:git:d19d06ffaeff5fba72efdbbae80f9f4f0311453b"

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
	setRestartOnClientDisable(t, false)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
		t.Fatal(err)
	}
	wasStopped := isManuallyStopped.Swap(false)
	ordinaryPending := pendingXrayRestart.Swap(nil)
	t.Cleanup(func() {
		isManuallyStopped.Store(wasStopped)
		pendingXrayRestart.Store(ordinaryPending)
	})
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
	prev := processBuildIdentity
	processBuildIdentity = func(process *xray.Process) string {
		for _, capable := range processes {
			if process == capable {
				return testedTargetedCutoffBuild
			}
		}
		return ""
	}
	t.Cleanup(func() { processBuildIdentity = prev })
}

func cutoffRemovalBatch(inbound *model.Inbound, email string) *trafficMutationBatch {
	return &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{
		action: trafficRemoveUser, inbound: *inbound, email: email,
	}}}
}

func TestTargetedCutoffInboundConfigEligibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    xray.InboundConfig
		wanted bool
	}{
		{name: "default stream", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
		}, wanted: true},
		{name: "tcp stream", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"none"}`),
		}, wanted: true},
		{name: "raw stream", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
			StreamSettings: json_util.RawMessage(`{"network":"raw"}`),
		}, wanted: true},
		{name: "vless", cfg: xray.InboundConfig{
			Protocol: "vless",
			Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
		}},
		{name: "chacha", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"chacha20-ietf-poly1305","network":"tcp,udp"}`),
		}},
		{name: "ss2022", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"2022-blake3-aes-256-gcm","network":"tcp,udp"}`),
		}},
		{name: "tcp only", cfg: xray.InboundConfig{
			Protocol: "shadowsocks",
			Settings: json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp"}`),
		}},
		{name: "ws transport", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
			StreamSettings: json_util.RawMessage(`{"network":"ws","security":"none"}`),
		}},
		{name: "tls security", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
			StreamSettings: json_util.RawMessage(`{"network":"tcp","security":"tls"}`),
		}},
		{name: "extra stream option", cfg: xray.InboundConfig{
			Protocol:       "shadowsocks",
			Settings:       json_util.RawMessage(`{"method":"aes-256-gcm","network":"tcp,udp"}`),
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
				{tag: "ss", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "mixed-ss@test"),
					emails:   []string{"mixed-ss@test"}},
				{tag: "vless", protocol: model.VLESS,
					settings: vlessCutoffSettings(t, "mixed-vless@test"), emails: []string{"mixed-vless@test"}},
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
				{tag: "ss-one", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared@test"),
					emails:   []string{"shared@test"}},
				{tag: "ss-two", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared@test"),
					emails:   []string{"shared@test"}},
			},
			emails: []string{"shared@test"}, capable: true,
			wantPending: false, wantOutcome: true, wantRemovals: 2,
		},
		{
			name: "shared client partial failure",
			specs: []cutoffInboundSpec{
				{tag: "ss-one", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared-fail@test"),
					emails:   []string{"shared-fail@test"}},
				{tag: "ss-two", protocol: model.Shadowsocks,
					settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "shared-fail@test"),
					emails:   []string{"shared-fail@test"}},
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
			wantPending: true, wantOutcome: true, wantRemovals: 1,
		},
		{
			name: "database restore fencing",
			specs: []cutoffInboundSpec{{
				tag: "ss", protocol: model.Shadowsocks,
				settings: ssCutoffSettings(t, "aes-256-gcm", "tcp,udp", "restore@test"),
				emails:   []string{"restore@test"},
			}},
			emails: []string{"restore@test"}, capable: true, databaseHold: true,
			wantPending: true, wantOutcome: true, wantRemovals: 1,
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

func TestVerifiedTargetedCutoffBuildsRemainNarrow(t *testing.T) {
	// Only explicitly real-core tested upstream builds may enable the optimization.
	if _, ok := verifiedTargetedCutoffBuilds[testedTargetedCutoffBuild]; !ok {
		t.Fatal("tested upstream build identity missing from verified builds")
	}
	if len(verifiedTargetedCutoffBuilds) != 1 {
		t.Fatalf("verified builds = %v, want only the tested upstream build", verifiedTargetedCutoffBuilds)
	}
}
