package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	webruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type stageFakeRuntime struct {
	webruntime.Runtime
	mu          sync.Mutex
	addHook     func(*model.Inbound) error
	updateHook  func(*model.Inbound, *model.Inbound) error
	delHook     func(*model.Inbound) error
	addUserHook func(*model.Inbound, map[string]any) error
	removeHook  func(*model.Inbound, string) error
	adds        atomic.Int32
	updates     atomic.Int32
	dels        atomic.Int32
	addUsers    atomic.Int32
	removeUsers atomic.Int32
}

func (f *stageFakeRuntime) Name() string { return "stage-fake" }

func (f *stageFakeRuntime) hooks() (func(*model.Inbound) error, func(*model.Inbound, *model.Inbound) error, func(*model.Inbound) error, func(*model.Inbound, map[string]any) error, func(*model.Inbound, string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addHook, f.updateHook, f.delHook, f.addUserHook, f.removeHook
}

func (f *stageFakeRuntime) setHooks(add, update, del func(*model.Inbound) error, addUser, removeUser func(*model.Inbound, string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addHook = add
	if update != nil {
		f.updateHook = func(_ *model.Inbound, ib *model.Inbound) error { return update(ib) }
	} else {
		f.updateHook = nil
	}
	f.delHook = del
	if addUser != nil {
		f.addUserHook = func(ib *model.Inbound, user map[string]any) error {
			email, _ := user["email"].(string)
			return addUser(ib, email)
		}
	} else {
		f.addUserHook = nil
	}
	if removeUser != nil {
		f.removeHook = func(ib *model.Inbound, email string) error { return removeUser(ib, email) }
	} else {
		f.removeHook = nil
	}
}

func (f *stageFakeRuntime) resetCounters() {
	f.adds.Store(0)
	f.updates.Store(0)
	f.dels.Store(0)
	f.addUsers.Store(0)
	f.removeUsers.Store(0)
}

func (f *stageFakeRuntime) AddInbound(_ context.Context, ib *model.Inbound) error {
	f.adds.Add(1)
	add, _, _, _, _ := f.hooks()
	if add != nil {
		return add(ib)
	}
	return nil
}

func (f *stageFakeRuntime) UpdateInbound(_ context.Context, oldIb, newIb *model.Inbound) error {
	f.updates.Add(1)
	_, update, _, _, _ := f.hooks()
	if update != nil {
		return update(oldIb, newIb)
	}
	return nil
}

func (f *stageFakeRuntime) DelInbound(_ context.Context, ib *model.Inbound) error {
	f.dels.Add(1)
	_, _, del, _, _ := f.hooks()
	if del != nil {
		return del(ib)
	}
	return nil
}

func (f *stageFakeRuntime) AddUser(_ context.Context, ib *model.Inbound, user map[string]any) error {
	f.addUsers.Add(1)
	_, _, _, addUser, _ := f.hooks()
	if addUser != nil {
		return addUser(ib, user)
	}
	return nil
}

func (f *stageFakeRuntime) RemoveUser(_ context.Context, ib *model.Inbound, email string) error {
	f.removeUsers.Add(1)
	_, _, _, _, removeUser := f.hooks()
	if removeUser != nil {
		return removeUser(ib, email)
	}
	return nil
}

func (f *stageFakeRuntime) UpdateUser(_ context.Context, ib *model.Inbound, _ string, _ model.Client) (webruntime.ClientApplyResult, error) {
	return webruntime.ClientApplyResult{}, nil
}

func (f *stageFakeRuntime) DeleteUser(_ context.Context, ib *model.Inbound, _ string) (webruntime.ClientApplyResult, error) {
	return webruntime.ClientApplyResult{}, nil
}

func (f *stageFakeRuntime) AddClient(_ context.Context, ib *model.Inbound, _ model.Client) (webruntime.ClientApplyResult, error) {
	return webruntime.ClientApplyResult{}, nil
}

func (f *stageFakeRuntime) DeleteClient(context.Context, string) (webruntime.ClientApplyResult, error) {
	return webruntime.ClientApplyResult{}, nil
}

func (f *stageFakeRuntime) RestartXray(context.Context) error { return nil }

func (f *stageFakeRuntime) ResetClientTraffic(context.Context, *model.Inbound, string) error {
	return nil
}

func (f *stageFakeRuntime) ResetInboundTraffic(context.Context, *model.Inbound) error { return nil }

func (f *stageFakeRuntime) ResetAllTraffics(context.Context) error { return nil }

type stageServiceFixture struct {
	t    *testing.T
	mgr  *InboundStageManager
	rt   *stageFakeRuntime
	arm  atomic.Int32
	next atomic.Int32
}

func newStageServiceFixture(t *testing.T) *stageServiceFixture {
	t.Helper()
	cleanupPG, err := testpg.IsolatePackage("inbound_stage_service")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanupPG)
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))

	prevManager := webruntime.GetManager()
	rt := &stageFakeRuntime{}
	mgr := webruntime.NewManager(webruntime.LocalDeps{SetNeedRestart: func() {}})
	mgr.SetLocalRuntimeOverride(rt)
	webruntime.SetManager(mgr)
	t.Cleanup(func() { webruntime.SetManager(prevManager) })

	prevPending := pendingXrayRestart.Swap(nil)
	prevReconcile := isNeedXrayReconcile.Swap(false)
	prevStopped := isManuallyStopped.Swap(false)
	prevLastSeq := xrayLastCompletedSeq.Swap(0)
	prevApplySeq := xrayApplySeq.Swap(0)
	prevProcess, prevResult := xrayState.snapshot()
	prevHeldBack := xrayState.snapshotHeldBack()
	xrayState.replace(nil)
	xrayState.restoreHeldBack(heldBackState{})
	xrayState.clearCandidateRejection()
	xrayState.setPendingRecovery(nil)
	t.Cleanup(func() {
		pendingXrayRestart.Store(prevPending)
		isNeedXrayReconcile.Store(prevReconcile)
		isManuallyStopped.Store(prevStopped)
		xrayLastCompletedSeq.Store(prevLastSeq)
		xrayApplySeq.Store(prevApplySeq)
		if p := currentXrayProcess(); p != nil && p != prevProcess {
			_ = p.Stop()
		}
		xrayState.mu.Lock()
		xrayState.process, xrayState.result = prevProcess, prevResult
		xrayState.mu.Unlock()
		xrayState.restoreHeldBack(prevHeldBack)
		nodePushReceipt.Range(func(key, _ any) bool {
			nodePushReceipt.Delete(key)
			return true
		})
	})

	limits := DefaultInboundStageLimits()
	limits.MaxTotalBytes = 1 << 20
	limits.MaxChunkBytes = 64 << 10
	limits.MaxChunks = 64
	limits.MaxMemberships = 128
	limits.MaxSpoolBytes = 2 << 20
	limits.TTL = 2 * time.Minute
	sm := NewInboundStageManager(t.TempDir(), limits)
	t.Cleanup(func() { sm.AbortAll() })
	return &stageServiceFixture{t: t, mgr: sm, rt: rt}
}

func (f *stageServiceFixture) caller() InboundStageCaller {
	return InboundStageCaller{CredentialHash: strings.Repeat("a", 64), UserID: 1, MasterGuid: "stage-master"}
}

func (f *stageServiceFixture) nextPort() int {
	return 26000 + int(f.next.Add(1))
}

func stageTestInbound(t *testing.T, tag string, port int, remark string, clientCount int) *model.Inbound {
	t.Helper()
	clients := make([]map[string]any, clientCount)
	for i := range clientCount {
		clients[i] = map[string]any{
			"id":     fmt.Sprintf("0b6d5c2e-7c1a-4f4e-9d3b-%012d", i+1),
			"email":  fmt.Sprintf("%s-c%d@stage.test", tag, i+1),
			"enable": true,
			"flow":   "xtls-rprx-vision",
		}
	}
	raw, err := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	return &model.Inbound{
		UserId: 1, Tag: tag, Remark: remark, Enable: true, Port: port, Protocol: model.VLESS,
		Listen: "127.0.0.1", Settings: string(raw), StreamSettings: `{"network":"tcp","security":"none"}`,
		Sniffing: `{"enabled":false}`,
	}
}

func (f *stageServiceFixture) addInbound(ib *model.Inbound) *model.Inbound {
	f.t.Helper()
	created, _, err := (&InboundService{}).AddInboundContext(context.Background(), ib)
	if err != nil {
		f.t.Fatalf("seed AddInboundContext: %v", err)
	}
	return created
}

func (f *stageServiceFixture) apply(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
	svc := &InboundService{
		FromNodeSync:      true,
		MasterGuid:        "stage-master",
		ArmRestart:        func() { f.arm.Add(1); (&XrayService{}).SetToNeedRestart() },
		StagePrecondition: precond,
	}
	outcome := InboundApplyOutcome{}
	svc.StageOutcome = &outcome
	var applied *model.Inbound
	var err error
	switch op {
	case nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD:
		applied, _, err = svc.AddInboundContext(ctx, inbound)
	case nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE:
		applied, _, err = svc.UpdateInboundContext(ctx, inbound)
	default:
		err = ErrInboundStageInvalid
	}
	return applied, outcome, err
}

func (f *stageServiceFixture) installFakeXray() {
	f.t.Helper()
	binDir := f.t.TempDir()
	f.t.Setenv("XUI_BIN_FOLDER", binDir)
	f.t.Setenv("XUI_LOG_FOLDER", f.t.TempDir())
	fakeBin, err := testxray.FakeCoreBinary()
	if err != nil {
		f.t.Fatalf("build fake core: %v", err)
	}
	data, err := os.ReadFile(fakeBin)
	if err != nil {
		f.t.Fatalf("read fake core: %v", err)
	}
	if err := os.WriteFile(xray.GetBinaryPath(), data, 0o700); err != nil {
		f.t.Fatalf("install fake core: %v", err)
	}
	if err := os.WriteFile(xray.GetBinaryPath()+".exe", data, 0o700); err != nil {
		f.t.Fatalf("install fake core exe: %v", err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", minimalValidXrayTemplate); err != nil {
		f.t.Fatalf("save template: %v", err)
	}
	useFreeXrayAPIPort(f.t)
}

func (f *stageServiceFixture) startFakeXray() *xray.Process {
	f.t.Helper()
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		f.t.Fatalf("GetXrayConfig: %v", err)
	}
	proc := xray.NewProcess(cfg)
	if err := proc.Start(); err != nil {
		f.t.Fatalf("start fake core: %v", err)
	}
	waitForTestProcessAPIPort(f.t, proc, proc.GetAPIPort())
	xrayState.replace(proc)
	return proc
}

type stagedManifest struct {
	raw         []byte
	sum         string
	chunkSize   int
	chunkCount  int
	memberships int
}

func buildStageManifest(t *testing.T, ib *model.Inbound) stagedManifest {
	t.Helper()
	raw, err := proto.Marshal(webruntime.InboundConfigPushToProto(ib, 0))
	if err != nil {
		t.Fatal(err)
	}
	chunkSize := min(256, len(raw))
	if chunkSize <= 0 {
		t.Fatal("empty staged payload")
	}
	count, err := wirecodec.CountInboundSettingsMemberships(ib.Settings, wirecodec.StageMaxMemberships)
	if err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	return stagedManifest{
		raw:         raw,
		sum:         wirecodec.Sha256Hex(raw),
		chunkSize:   chunkSize,
		chunkCount:  (len(raw) + chunkSize - 1) / chunkSize,
		memberships: count,
	}
}

func (f *stageServiceFixture) beginStage(t *testing.T, caller InboundStageCaller, op nodepb.InboundStageOperation, targetID int, targetTag string, ib *model.Inbound, membershipOverride *int32) (string, stagedManifest) {
	t.Helper()
	manifest := buildStageManifest(t, ib)
	memberships := int32(manifest.memberships)
	if membershipOverride != nil {
		memberships = *membershipOverride
	}
	beginReq := &nodepb.InboundStageBeginRequest{
		Operation:           op,
		TargetId:            int64(targetID),
		TargetTag:           targetTag,
		RevisionFingerprint: "fp-" + manifest.sum[:56],
		CodecVersion:        wirecodec.StageCodecVersion,
		TotalBytes:          int64(len(manifest.raw)),
		ChunkSize:           int32(manifest.chunkSize),
		ChunkCount:          int32(manifest.chunkCount),
		PayloadSha256:       manifest.sum,
		MembershipCount:     memberships,
	}
	resp, err := f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if resp.AlreadyApplied {
		return "", manifest
	}
	handle := resp.Handle
	for idx := 0; idx < manifest.chunkCount; idx++ {
		offset := idx * manifest.chunkSize
		end := min(offset+manifest.chunkSize, len(manifest.raw))
		part := manifest.raw[offset:end]
		if _, err := f.mgr.Chunk(t.Context(), caller, &nodepb.InboundStageChunkRequest{
			Handle: handle, Index: int32(idx), Offset: int64(offset),
			ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
		}); err != nil {
			t.Fatalf("Chunk %d: %v", idx, err)
		}
	}
	return handle, manifest
}

func (f *stageServiceFixture) beginStageRequest(t *testing.T, caller InboundStageCaller, op nodepb.InboundStageOperation, targetID int, targetTag string, ib *model.Inbound, membershipOverride *int32) (*nodepb.InboundStageBeginRequest, stagedManifest) {
	t.Helper()
	manifest := buildStageManifest(t, ib)
	memberships := int32(manifest.memberships)
	if membershipOverride != nil {
		memberships = *membershipOverride
	}
	req := &nodepb.InboundStageBeginRequest{
		Operation:           op,
		TargetId:            int64(targetID),
		TargetTag:           targetTag,
		RevisionFingerprint: "fp-" + manifest.sum[:56],
		CodecVersion:        wirecodec.StageCodecVersion,
		TotalBytes:          int64(len(manifest.raw)),
		ChunkSize:           int32(manifest.chunkSize),
		ChunkCount:          int32(manifest.chunkCount),
		PayloadSha256:       manifest.sum,
		MembershipCount:     memberships,
	}
	return req, manifest
}

func (f *stageServiceFixture) commitStaged(t *testing.T, caller InboundStageCaller, handle string, manifest stagedManifest) (*nodepb.InboundStageCommitResponse, error) {
	t.Helper()
	return f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
		Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
	}, f.apply)
}

func countStageInboundWrites(t *testing.T) *atomic.Int32 {
	t.Helper()
	db := database.GetDB()
	var writes atomic.Int32
	const hook = "test:count_stage_receiver_writes"
	fn := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		switch tx.Statement.Table {
		case "inbounds", "clients", "client_inbounds", "client_traffics":
			writes.Add(1)
		}
	}
	for _, register := range []func(string, func(*gorm.DB)) error{
		db.Callback().Create().Before("gorm:create").Register,
		db.Callback().Update().Before("gorm:update").Register,
		db.Callback().Delete().Before("gorm:delete").Register,
	} {
		if err := register(hook, fn); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = db.Callback().Create().Remove(hook)
		_ = db.Callback().Update().Remove(hook)
		_ = db.Callback().Delete().Remove(hook)
	})
	return &writes
}

func TestStageReceiptReplayAfterExpiryAndRestart(t *testing.T) {
	f := newStageServiceFixture(t)
	writes := countStageInboundWrites(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-replay", port, "before", 1))
	makeUpdated := func() *model.Inbound {
		updated := stageTestInbound(t, seed.Tag, port, "after", 1)
		updated.Id = seed.Id
		return updated
	}
	updated := makeUpdated()

	writes.Store(0)
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	resp, err := f.commitStaged(t, caller, handle, manifest)
	if err != nil {
		t.Fatalf("initial staged update: %v", err)
	}
	if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED || !resp.Committed {
		t.Fatalf("initial staged outcome = (%v, committed=%t), want APPLIED", resp.RuntimeOutcome, resp.Committed)
	}
	if writes.Load() == 0 {
		t.Fatal("initial staged update performed no writes")
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("active slots after commit = (%d, %d), want 0", active, reserved)
	}
	spoolDir := f.mgr.SpoolDir()
	if spoolDir != "" {
		if matches, _ := filepath.Glob(filepath.Join(spoolDir, "stage-*.bin")); len(matches) != 0 {
			t.Fatalf("spool files leaked after commit: %v", matches)
		}
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, seed.Id).Error; err != nil || stored.Remark != "after" {
		t.Fatalf("committed remark = %q err=%v, want after", stored.Remark, err)
	}

	// Lost reply: replaying Commit with the same handle returns the verified receipt.
	f.rt.resetCounters()
	writes.Store(0)
	replay, err := f.commitStaged(t, caller, handle, manifest)
	if err != nil || replay.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("lost-reply replay = (%v, %v), want APPLIED", replay, err)
	}
	if writes.Load() != 0 || f.rt.adds.Load() != 0 || f.rt.updates.Load() != 0 || f.rt.dels.Load() != 0 {
		t.Fatalf("lost-reply replay wrote or re-applied: writes=%d runtime=%d/%d/%d",
			writes.Load(), f.rt.adds.Load(), f.rt.updates.Load(), f.rt.dels.Load())
	}

	// Receipt expiry and master restart: no staged receipt survives, but an
	// unchanged replay still returns APPLIED without a forced restart.
	now := time.Now()
	f.mgr.SetClockForTest(func() time.Time { return now })
	now = now.Add(24 * time.Hour)
	armBefore := f.arm.Load()
	f.rt.resetCounters()
	writes.Store(0)
	handle2, manifest2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, makeUpdated(), nil)
	if handle2 == "" {
		t.Fatal("receipt should have expired before fast-confirm")
	}
	resp2, err := f.commitStaged(t, caller, handle2, manifest2)
	if err != nil {
		t.Fatalf("replay after receipt expiry: %v", err)
	}
	if resp2.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("expired receipt replay outcome = %v, want APPLIED", resp2.RuntimeOutcome)
	}
	if f.arm.Load() != armBefore {
		t.Fatalf("unchanged replay forced a restart: arm %d -> %d", armBefore, f.arm.Load())
	}
	if writes.Load() != 0 {
		t.Fatalf("unchanged replay after receipt expiry skipped the node push receipt: writes=%d", writes.Load())
	}

	// Process restart drops the in-memory node push receipt as well.
	nodePushReceipt.Delete(seed.Id)
	now = now.Add(24 * time.Hour)
	writes.Store(0)
	handle3, manifest3 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, makeUpdated(), nil)
	if handle3 == "" {
		t.Fatal("receipt should not fast-confirm after node restart")
	}
	resp3, err := f.commitStaged(t, caller, handle3, manifest3)
	if err != nil {
		t.Fatalf("replay after node restart: %v", err)
	}
	if resp3.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("node restart replay outcome = %v, want APPLIED", resp3.RuntimeOutcome)
	}
	if f.arm.Load() != armBefore {
		t.Fatalf("node restart replay forced a restart: arm %d -> %d", armBefore, f.arm.Load())
	}
	if writes.Load() == 0 {
		t.Fatal("replay after node restart skipped reconciliation writes")
	}

	// Traffic/depletion drift invalidates the receipt so reconciliation work is not skipped.
	if err := database.GetDB().Model(&xray.ClientTraffic{}).
		Where("email = ?", "stage-replay-c1@stage.test").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	writes.Store(0)
	handle4, manifest4 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, makeUpdated(), nil)
	if _, err := f.commitStaged(t, caller, handle4, manifest4); err != nil {
		t.Fatalf("replay after traffic drift: %v", err)
	}
	var ct xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "stage-replay-c1@stage.test").First(&ct).Error; err != nil || !ct.Enable {
		t.Fatalf("traffic drift skipped reconciliation: enable=%v err=%v, want true", ct.Enable, err)
	}
}

func TestStagePendingRestartConvergesOnlyAfterSubsequentLifecycle(t *testing.T) {
	f := newStageServiceFixture(t)
	f.installFakeXray()
	now := time.Unix(2000, 0)
	var clockMu sync.Mutex
	f.mgr.SetClockForTest(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	caller := f.caller()
	port := freeLoopbackPort(t)
	seed := f.addInbound(stageTestInbound(t, "stage-pending", port, "before", 1))
	updated := stageTestInbound(t, seed.Tag, port, "after-pending", 2)
	updated.Id = seed.Id

	// The runtime call fails because the local core is not running: committed DB
	// revision is durable while the runtime apply requires reconciliation.
	f.rt.setHooks(
		func(*model.Inbound) error { return xray.ErrXrayNotRunning },
		nil, nil,
		func(*model.Inbound, string) error { return xray.ErrXrayNotRunning },
		nil,
	)
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	resp, err := f.commitStaged(t, caller, handle, manifest)
	if err != nil {
		t.Fatalf("pending commit: %v", err)
	}
	if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("pending outcome = %v, want RESTART_PENDING", resp.RuntimeOutcome)
	}
	if !(&XrayService{}).IsNeedRestartAndSetFalse() {
		t.Fatal("pending commit did not arm first pending restart")
	}
	if (&XrayService{}).IsNeedRestartAndSetFalse() {
		t.Fatal("pending restart flag remained set after consumption")
	}
	rawRec, ok := nodePushReceipt.Load(seed.Id)
	if !ok {
		t.Fatal("pending commit did not publish its node push receipt")
	}
	pushRec := rawRec.(*inboundPushReceipt)
	select {
	case <-pushRec.done:
	default:
		t.Fatal("pending commit returned before closing its node push receipt")
	}
	pushOutcome := pushRec.outcome.Load()
	if pushOutcome == nil || !pushOutcome.HasXrayFence {
		t.Fatalf("pending outcome lacks a post-commit Xray fence: %+v", pushOutcome)
	}
	fence := pushOutcome.XrayApplyFence

	// A pending receipt must not claim APPLIED or re-arm restart while core is pending.
	beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	again, err := f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil {
		t.Fatalf("pending replay Begin: %v", err)
	}
	if !again.AlreadyApplied || again.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("pending replay Begin = (already=%t outcome=%v), want AlreadyApplied RESTART_PENDING", again.AlreadyApplied, again.RuntimeOutcome)
	}

	// Expire the stage receipt and repeat full re-upload while core stays pending:
	// matched nodePushReceipt must keep RESTART_PENDING with zero writes/apply/restarts.
	advanceClock(3 * time.Minute)
	db := database.GetDB()
	var writes atomic.Int32
	const hookName = "test:stage_pending_replay_writes"
	for _, reg := range []func(string, func(*gorm.DB)) error{
		db.Callback().Create().Before("gorm:create").Register,
		db.Callback().Update().Before("gorm:update").Register,
		db.Callback().Delete().Before("gorm:delete").Register,
	} {
		if err := reg(hookName, func(tx *gorm.DB) {
			if tx.Statement != nil {
				writes.Add(1)
			}
		}); err != nil {
			t.Fatalf("register write count hook: %v", err)
		}
	}
	defer func() {
		_ = db.Callback().Create().Remove(hookName)
		_ = db.Callback().Update().Remove(hookName)
		_ = db.Callback().Delete().Remove(hookName)
	}()

	f.rt.resetCounters()
	armBefore := f.arm.Load()
	handle2, manifest2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	resp2, err := f.commitStaged(t, caller, handle2, manifest2)
	if err != nil {
		t.Fatalf("expired-receipt pending re-upload commit: %v", err)
	}
	if resp2.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("expired-receipt pending outcome = %v, want RESTART_PENDING", resp2.RuntimeOutcome)
	}
	if writes.Load() != 0 || f.rt.adds.Load() != 0 || f.rt.updates.Load() != 0 || f.arm.Load() != armBefore || (&XrayService{}).IsNeedRestartAndSetFalse() {
		t.Fatalf("pending replay mutated state or re-armed restart: writes=%d adds=%d updates=%d arm=%d->%d",
			writes.Load(), f.rt.adds.Load(), f.rt.updates.Load(), armBefore, f.arm.Load())
	}

	// A pre-commit build only reaches the fence and cannot acknowledge the revision.
	f.startFakeXray()
	xrayLastCompletedSeq.Store(fence)
	again, err = f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil {
		t.Fatalf("pre-commit build replay Begin: %v", err)
	}
	if !again.AlreadyApplied || again.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("pre-commit build replay = (already=%t outcome=%v), want pending", again.AlreadyApplied, again.RuntimeOutcome)
	}

	// Manual stop and held-back causes both block convergence even past the fence.
	xrayLastCompletedSeq.Store(fence + 1)
	isManuallyStopped.Store(true)
	again, err = f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil || again.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("manual-stop replay = (%v, %v), want pending", again, err)
	}
	isManuallyStopped.Store(false)

	xrayState.setMismatchCause("held back")
	again, err = f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil || again.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("held-back replay = (%v, %v), want pending", again, err)
	}
	xrayState.clearMismatchCause()

	// Verified convergence resolves both Begin and lost-reply Commit handles to APPLIED.
	again, err = f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil {
		t.Fatalf("converged replay Begin: %v", err)
	}
	if !again.AlreadyApplied || again.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("converged replay = (already=%t outcome=%v), want AlreadyApplied APPLIED", again.AlreadyApplied, again.RuntimeOutcome)
	}
	replayed, err := f.commitStaged(t, caller, handle2, manifest2)
	if err != nil || replayed.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("converged lost-reply commit = (%v, %v), want APPLIED", replayed, err)
	}
	// Post-expiry full re-upload after convergence also resolves to APPLIED with zero writes.
	advanceClock(3 * time.Minute)
	handle3, manifest3 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	resp3, err := f.commitStaged(t, caller, handle3, manifest3)
	if err != nil || resp3.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("post-expiry converged commit = (%v, %v), want APPLIED", resp3, err)
	}
	if writes.Load() != 0 || f.rt.adds.Load() != 0 || f.rt.updates.Load() != 0 || f.arm.Load() != armBefore {
		t.Fatalf("converged replay re-applied or re-armed runtime: writes=%d adds=%d updates=%d arm=%d->%d",
			writes.Load(), f.rt.adds.Load(), f.rt.updates.Load(), armBefore, f.arm.Load())
	}

	// Cancelled caller waiting on an in-flight matched receipt returns context.Canceled.
	blockingRec := &inboundPushReceipt{
		pushSum:        pushRec.pushSum,
		committedState: pushRec.committedState,
		done:           make(chan struct{}),
	}
	nodePushReceipt.Store(seed.Id, blockingRec)
	defer close(blockingRec.done)
	advanceClock(3 * time.Minute)
	handle4, manifest4 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = f.mgr.Commit(cancelCtx, caller, &nodepb.InboundStageCommitRequest{
		Handle: handle4, PayloadSha256: manifest4.sum, TotalBytes: int64(len(manifest4.raw)),
	}, f.apply)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled matched receipt commit = %v, want context.Canceled", err)
	}
}

func TestStageAbortBeforeAdmissionPreventsMutation(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-abort-pre", port, "before", 1))
	updated := stageTestInbound(t, seed.Tag, port, "after-abort", 1)
	updated.Id = seed.Id
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	svc := &InboundService{FromNodeSync: true, MasterGuid: "stage-master"}
	outcome := InboundApplyOutcome{}
	svc.StageOutcome = &outcome
	// Wrap applyFn to block before serialized write admission.
	apply := func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
		close(entered)
		<-release
		svc.StagePrecondition = precond
		applied, _, err := svc.UpdateInboundContext(ctx, inbound)
		return applied, outcome, err
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}, apply)
		done <- err
	}()
	<-entered
	if err := f.mgr.Abort(caller, handle); err != nil {
		t.Fatalf("Abort before admission: %v", err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrInboundStageStale) {
		t.Fatalf("Commit after pre-admission abort = %v, want stale", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, seed.Id).Error; err != nil || stored.Remark != "before" {
		t.Fatalf("aborted stage mutated row: remark=%q err=%v", stored.Remark, err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("after pre-admission abort cleanup = (%d, %d), want 0", active, reserved)
	}
	if matches, _ := filepath.Glob(filepath.Join(f.mgr.SpoolDir(), "stage-*.bin")); len(matches) != 0 {
		t.Fatalf("spool files leaked: %v", matches)
	}
}

func TestStageAbortAfterAdmissionReturnsBusyAndKeepsOutcome(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-abort-post", port, "before", 1))
	updated := stageTestInbound(t, seed.Tag, port, "after-admitted", 1)
	updated.Id = seed.Id
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

	admitted := make(chan struct{})
	release := make(chan struct{})
	svc := &InboundService{FromNodeSync: true, MasterGuid: "stage-master"}
	outcome := InboundApplyOutcome{}
	svc.StageOutcome = &outcome
	apply := func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
		// Run the real precondition inside a transaction, then pause after writer admission.
		var applied *model.Inbound
		err := database.GetDB().Transaction(func(tx *gorm.DB) error {
			svc.StagePrecondition = precond
			if err := precond(tx); err != nil {
				return err
			}
			close(admitted)
			<-release
			return nil
		})
		if err != nil {
			return nil, outcome, err
		}
		svc.StagePrecondition = nil
		var err2 error
		applied, _, err2 = svc.UpdateInboundContext(ctx, inbound)
		return applied, outcome, err2
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}, apply)
		done <- err
	}()
	<-admitted
	if err := f.mgr.Abort(caller, handle); !errors.Is(err, ErrInboundStageBusy) {
		t.Fatalf("Abort after admission = %v, want busy", err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 1 || reserved != int64(len(manifest.raw)) {
		t.Fatalf("reservation not retained during commit: active=%d reserved=%d", active, reserved)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("admitting commit failed: %v", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, seed.Id).Error; err != nil || stored.Remark != "after-admitted" {
		t.Fatalf("admitting commit outcome lost: remark=%q err=%v", stored.Remark, err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("after commit cleanup = (%d, %d), want 0", active, reserved)
	}
}

func TestStageInUseExpiryRetainsReservationUntilCleanup(t *testing.T) {
	f := newStageServiceFixture(t)
	limits := f.mgr.Limits()
	limits.TTL = 300 * time.Millisecond
	f.mgr.SetLimitsForTest(limits)
	caller := f.caller()
	ib := stageTestInbound(t, "stage-inuse-expire", 27002, "expire", 1)
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	apply := func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
		close(entered)
		<-release
		err := database.GetDB().Transaction(func(tx *gorm.DB) error { return precond(tx) })
		return nil, InboundApplyOutcome{}, err
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}, apply)
		done <- err
	}()
	<-entered
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mgr.mu.Lock()
		entry := f.mgr.stages[handle]
		aborted := entry != nil && entry.aborted
		f.mgr.mu.Unlock()
		if aborted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("in-use stage did not expire")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 1 || reserved != int64(len(manifest.raw)) {
		t.Fatalf("in-use expiry released reservation early: active=%d reserved=%d", active, reserved)
	}
	if _, err := os.Stat(filepath.Join(f.mgr.SpoolDir(), "stage-"+handle+".bin")); err != nil {
		t.Fatalf("in-use expiry removed spool file early: %v", err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrInboundStageStale) {
		t.Fatalf("expired commit = %v, want stale", err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("expired in-use cleanup = (%d, %d), want 0", active, reserved)
	}
}

func TestStageLimitsMaintainedAndReleaseOnce(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	ib1 := stageTestInbound(t, "stage-limit-1", 27003, "one", 1)
	ib2 := stageTestInbound(t, "stage-limit-2", 27004, "two", 1)
	req1, manifest1 := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib1.Tag, ib1, nil)
	req2, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib2.Tag, ib2, nil)

	limits := f.mgr.Limits()
	limits.MaxActivePerSender = 1
	limits.MaxActiveGlobal = 1
	limits.MaxSpoolBytes = int64(len(manifest1.raw)) - 1
	f.mgr.SetLimitsForTest(limits)
	if _, err := f.mgr.Begin(t.Context(), caller, req1); !errors.Is(err, ErrInboundStageBusy) {
		t.Fatalf("Begin over spool budget = %v, want busy", err)
	}
	limits.MaxSpoolBytes = int64(len(manifest1.raw))
	f.mgr.SetLimitsForTest(limits)
	first, err := f.mgr.Begin(t.Context(), caller, req1)
	if err != nil || first.Handle == "" {
		t.Fatalf("Begin first = (%v, %v)", first, err)
	}
	if _, err := f.mgr.Begin(t.Context(), caller, req2); !errors.Is(err, ErrInboundStageBusy) {
		t.Fatalf("Begin second over active cap = %v, want busy", err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 1 || reserved != int64(len(manifest1.raw)) {
		t.Fatalf("active/reserved = (%d, %d)", active, reserved)
	}
	otherCaller := InboundStageCaller{CredentialHash: strings.Repeat("b", 64), UserID: 2, MasterGuid: "stage-master-2"}
	if err := f.mgr.Abort(otherCaller, first.Handle); !errors.Is(err, ErrInboundStageForbidden) {
		t.Fatalf("foreign abort = %v, want forbidden", err)
	}
	if err := f.mgr.Abort(caller, first.Handle); err != nil {
		t.Fatalf("abort first: %v", err)
	}
	if err := f.mgr.Abort(caller, first.Handle); err != nil {
		t.Fatalf("idempotent abort second call: %v", err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("double abort released incorrectly: active=%d reserved=%d", active, reserved)
	}
	second, err := f.mgr.Begin(t.Context(), caller, req2)
	if err != nil || second.Handle == "" {
		t.Fatalf("Begin second after release = (%v, %v)", second, err)
	}
	if err := f.mgr.Abort(caller, second.Handle); err != nil {
		t.Fatal(err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("after second abort = (%d, %d)", active, reserved)
	}
}

func TestStageIdleExpiryRemovesSpoolWithoutRPC(t *testing.T) {
	f := newStageServiceFixture(t)
	limits := f.mgr.Limits()
	limits.TTL = 500 * time.Millisecond
	f.mgr.SetLimitsForTest(limits)
	caller := f.caller()
	ib := stageTestInbound(t, "stage-idle-ttl", 27001, "idle", 1)
	request, manifest := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)
	resp, err := f.mgr.Begin(t.Context(), caller, request)
	if err != nil {
		t.Fatal(err)
	}
	handle := resp.Handle
	for idx := 0; idx < manifest.chunkCount; idx++ {
		offset := idx * manifest.chunkSize
		end := min(offset+manifest.chunkSize, len(manifest.raw))
		part := manifest.raw[offset:end]
		if _, err := f.mgr.Chunk(t.Context(), caller, &nodepb.InboundStageChunkRequest{
			Handle: handle, Index: int32(idx), Offset: int64(offset),
			ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
		}); err != nil {
			t.Fatal(err)
		}
	}
	spoolFile := filepath.Join(f.mgr.SpoolDir(), "stage-"+handle+".bin")
	if _, err := os.Stat(spoolFile); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var active int
	var reserved int64
	for {
		active, reserved = f.mgr.ActiveCount()
		if active == 0 && reserved == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle stage did not expire: active=%d reserved=%d", active, reserved)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(spoolFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idle expiry left spool file: %v", err)
	}
	if _, err := f.mgr.Chunk(t.Context(), caller, &nodepb.InboundStageChunkRequest{
		Handle: handle, Index: 0, Offset: 0, ChunkSha256: manifest.sum, Data: manifest.raw[:1],
	}); !errors.Is(err, ErrInboundStageStale) {
		t.Fatalf("chunk after idle expiry = %v, want stale", err)
	}
}

func TestStageInUseExpiryAndRestoreRetainReservationUntilCleanup(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-inuse", port, "before", 1))
	updated := stageTestInbound(t, seed.Tag, port, "after-inuse", 1)
	updated.Id = seed.Id
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	apply := func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
		close(entered)
		<-release
		return nil, InboundApplyOutcome{}, ErrInboundStageStale
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}, apply)
	}()
	<-entered
	spoolFile := filepath.Join(f.mgr.SpoolDir(), "stage-"+handle+".bin")
	f.mgr.AbortAll()
	if active, reserved := f.mgr.ActiveCount(); active != 1 || reserved != int64(len(manifest.raw)) {
		t.Fatalf("restore inside use released reservation early: active=%d reserved=%d", active, reserved)
	}
	if _, err := os.Stat(spoolFile); err != nil {
		t.Fatalf("restore inside use removed spool file: %v", err)
	}
	close(release)
	<-done
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("cleanup after in-use restore = (%d, %d), want 0", active, reserved)
	}
	if _, err := os.Stat(spoolFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spool file survived cleanup: %v", err)
	}
}

func TestStageRejectsUnderstatedMembershipAndPreservesPreviousRevision(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-members", port, "previous", 2))
	updated := stageTestInbound(t, seed.Tag, port, "understated", 3)
	updated.Id = seed.Id
	// Client keys are matched case-insensitively downstream; use an uppercase key
	// whose membership count must still be covered by the manifest bound.
	updated.Settings = strings.Replace(updated.Settings, `"clients"`, `"CLIENTS"`, 1)
	zero := int32(0)
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, &zero)
	if _, err := f.commitStaged(t, caller, handle, manifest); !errors.Is(err, ErrInboundStageIntegrity) {
		t.Fatalf("understated membership commit = %v, want integrity error", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, seed.Id).Error; err != nil || stored.Remark != "previous" {
		t.Fatalf("understated commit mutated previous revision: remark=%q err=%v", stored.Remark, err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("failed commit left stage active: active=%d reserved=%d", active, reserved)
	}
	if matches, _ := filepath.Glob(filepath.Join(f.mgr.SpoolDir(), "stage-*.bin")); len(matches) != 0 {
		t.Fatalf("failed commit left spool file: %v", matches)
	}
}

func TestStageFailedDisableAndSidecarFailureStayPending(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()

	t.Run("failed disable is not applied", func(t *testing.T) {
		port := f.nextPort()
		seed := f.addInbound(stageTestInbound(t, "stage-disable", port, "enabled", 1))
		disabled := *seed
		disabled.Enable = false
		disabled.Remark = "disabled-commit"
		f.rt.setHooks(nil, nil, func(*model.Inbound) error { return errors.New("delete failed") }, nil, nil)
		handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &disabled, nil)
		resp, err := f.commitStaged(t, caller, handle, manifest)
		if err != nil {
			t.Fatalf("failed disable commit: %v", err)
		}
		if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("failed disable outcome = %v, want RESTART_PENDING", resp.RuntimeOutcome)
		}
		// No receipt may claim the failed runtime removal; retry must re-stage.
		beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &disabled, nil)
		again, err := f.mgr.Begin(t.Context(), caller, beginReq)
		if err != nil {
			t.Fatalf("failed disable retry Begin: %v", err)
		}
		if again.AlreadyApplied {
			t.Fatal("failed disable was falsely fast-confirmed")
		}
		if err := f.mgr.Abort(caller, again.Handle); err != nil {
			t.Fatalf("abort failed disable retry: %v", err)
		}
		// Once removal succeeds, the retry reaches APPLIED.
		f.rt.setHooks(nil, nil, nil, nil, nil)
		handle2, manifest2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &disabled, nil)
		resp2, err := f.commitStaged(t, caller, handle2, manifest2)
		if err != nil || resp2.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("verified disable retry = (%v, %v), want APPLIED", resp2, err)
		}
	})

	t.Run("unsupported sidecar protocols and transitions are rejected without mutation", func(t *testing.T) {
		// Staged Update Begin against a stored sidecar inbound is rejected before spooling.
		tuicSeed := &model.Inbound{
			UserId: 1, Tag: "stage-tuic", Remark: "before", Enable: true, Port: f.nextPort(),
			Protocol: model.TUIC, Listen: "127.0.0.1",
			Settings:       `{"clients":[{"email":"t@stage.test","id":"0b6d5c2e-7c1a-4f4e-9d3b-000000009001","password":"secret","enable":true}],"certificate":"","private_key":""}`,
			StreamSettings: `{"network":"udp","security":"none"}`, Sniffing: `{"enabled":false}`,
		}
		if err := database.GetDB().Create(tuicSeed).Error; err != nil {
			t.Fatal(err)
		}
		tuicUpdate := *tuicSeed
		tuicUpdate.Remark = "after-blocked"
		beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, tuicSeed.Id, tuicSeed.Tag, &tuicUpdate, nil)
		if _, err := f.mgr.Begin(t.Context(), caller, beginReq); !errors.Is(err, ErrInboundStageInvalid) {
			t.Fatalf("Begin update on stored TUIC = %v, want ErrInboundStageInvalid", err)
		}

		// Staged Add for a non-VLESS protocol is rejected on Commit without DB/runtime mutation.
		f.rt.resetCounters()
		mtAdd := &model.Inbound{
			UserId: 1, Tag: "stage-mt-add", Remark: "blocked-add", Enable: true, Port: f.nextPort(),
			Protocol: model.MTProto, Listen: "127.0.0.1",
			Settings: `{"clients":[{"email":"m@stage.test","secret":"` + mtprotoTestSecretA + `","enable":true}]}`,
		}
		addHandle, addManifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, mtAdd.Tag, mtAdd, nil)
		if _, err := f.commitStaged(t, caller, addHandle, addManifest); !errors.Is(err, ErrInboundStageInvalid) {
			t.Fatalf("Commit add MTProto = %v, want ErrInboundStageInvalid", err)
		}
		var count int64
		if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", mtAdd.Tag).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("rejected MTProto staged add wrote row: count=%d err=%v", count, err)
		}

		// Staged Update transitioning VLESS -> MTProto is rejected without mutating the stored VLESS row.
		vlessSeed := f.addInbound(stageTestInbound(t, "stage-vless-keep", f.nextPort(), "stay-vless", 1))
		f.rt.resetCounters()
		transition := *vlessSeed
		transition.Protocol = model.MTProto
		transition.Remark = "converted-bad"
		transition.Settings = `{"clients":[{"email":"m2@stage.test","secret":"` + mtprotoTestSecretA + `","enable":true}]}`
		trHandle, trManifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, vlessSeed.Id, vlessSeed.Tag, &transition, nil)
		if _, err := f.commitStaged(t, caller, trHandle, trManifest); !errors.Is(err, ErrInboundStageInvalid) {
			t.Fatalf("Commit VLESS->MTProto = %v, want ErrInboundStageInvalid", err)
		}

		// Concurrent stored protocol drift to a sidecar before Commit is rejected inside precond(tx).
		vlessEdit := stageTestInbound(t, vlessSeed.Tag, vlessSeed.Port, "edited-vless", 1)
		vlessEdit.Id = vlessSeed.Id
		driftHandle, driftManifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, vlessSeed.Id, vlessSeed.Tag, vlessEdit, nil)
		if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", vlessSeed.Id).Update("protocol", model.MTProto).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := f.commitStaged(t, caller, driftHandle, driftManifest); !errors.Is(err, ErrInboundStageInvalid) {
			t.Fatalf("Commit after stored protocol drift to MTProto = %v, want ErrInboundStageInvalid", err)
		}
		var stored model.Inbound
		if err := database.GetDB().First(&stored, vlessSeed.Id).Error; err != nil || stored.Remark != "stay-vless" {
			t.Fatalf("rejected transition mutated row: remark=%q err=%v", stored.Remark, err)
		}
		if f.rt.adds.Load() != 0 || f.rt.updates.Load() != 0 || f.rt.dels.Load() != 0 {
			t.Fatalf("rejected protocols invoked runtime: adds=%d updates=%d dels=%d", f.rt.adds.Load(), f.rt.updates.Load(), f.rt.dels.Load())
		}
		if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
			t.Fatalf("rejected stages leaked reservations: active=%d reserved=%d", active, reserved)
		}
	})
}

func TestStageReceiptDoesNotBindConcurrentWriterState(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-race", port, "before", 1))
	updated := stageTestInbound(t, seed.Tag, port, "after-race", 2)
	updated.Id = seed.Id

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	f.rt.setHooks(nil, nil, nil, func(*model.Inbound, string) error {
		enterOnce.Do(func() { close(entered) })
		<-release
		return nil
	}, nil)
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	type commitResult struct {
		resp *nodepb.InboundStageCommitResponse
		err  error
	}
	commitDone := make(chan commitResult, 1)
	go func() {
		resp, err := f.commitStaged(t, caller, handle, manifest)
		commitDone <- commitResult{resp: resp, err: err}
	}()
	<-entered
	// Writer B commits after A's transaction and before A publishes its stage receipt.
	bDone := make(chan error, 1)
	go func() {
		bDone <- runSerializedTx(func(tx *gorm.DB) error {
			return tx.Model(&xray.ClientTraffic{}).
				Where("email = ?", "stage-race-c1@stage.test").
				Update("total", int64(987654321)).Error
		})
	}()
	if err := <-bDone; err != nil {
		t.Fatalf("concurrent writer B: %v", err)
	}
	close(release)
	res := <-commitDone
	if res.err != nil {
		t.Fatalf("A commit after concurrent B: %v", res.err)
	}
	if res.resp == nil || !res.resp.Committed ||
		res.resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
		t.Fatalf("A outcome after B = %+v, want committed RESTART_PENDING", res.resp)
	}
	var ct xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "stage-race-c1@stage.test").First(&ct).Error; err != nil || ct.Total != 987654321 {
		t.Fatalf("concurrent writer B lost: total=%d err=%v", ct.Total, err)
	}
	beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	again, err := f.mgr.Begin(t.Context(), caller, beginReq)
	if err != nil {
		t.Fatalf("Begin after superseded A: %v", err)
	}
	if again.AlreadyApplied {
		t.Fatal("superseded A falsely fast-confirmed against B state")
	}
	if again.Handle == "" {
		t.Fatal("Begin after superseded A returned no new stage handle")
	}
	if err := f.mgr.Abort(caller, again.Handle); err != nil {
		t.Fatal(err)
	}
	// A's handle receipt was not stored, so replaying its Commit is stale.
	if _, err := f.commitStaged(t, caller, handle, manifest); !errors.Is(err, ErrInboundStageStale) {
		t.Fatalf("superseded A commit replay = %v, want stale", err)
	}
}

func TestStageConcurrentCommitAbortAndAdmissionRace(t *testing.T) {
	t.Run("duplicate commit races with pre-admission abort", func(t *testing.T) {
		f := newStageServiceFixture(t)
		caller := f.caller()
		port := f.nextPort()
		seed := f.addInbound(stageTestInbound(t, "stage-dup-abort", port, "before", 1))
		updated := stageTestInbound(t, seed.Tag, port, "after", 1)
		updated.Id = seed.Id
		handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

		entered := make(chan struct{})
		release := make(chan struct{})
		commitReq := &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}
		primaryDone := make(chan error, 1)
		go func() {
			_, err := f.mgr.Commit(t.Context(), caller, commitReq, func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
				close(entered)
				<-release
				return f.apply(ctx, op, inbound, precond)
			})
			primaryDone <- err
		}()
		<-entered

		// Release Abort and duplicate Commit workers together against the locked in-use entry.
		start := make(chan struct{})
		var wg sync.WaitGroup
		abortErr := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			abortErr <- f.mgr.Abort(caller, handle)
		}()
		dupErrs := make(chan error, 4)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := f.mgr.Commit(t.Context(), caller, commitReq, f.apply)
				dupErrs <- err
			}()
		}
		close(start)
		wg.Wait()
		close(release)

		if err := <-abortErr; err != nil {
			t.Fatalf("concurrent Abort = %v, want nil", err)
		}
		if err := <-primaryDone; !errors.Is(err, ErrInboundStageStale) {
			t.Fatalf("primary Commit after concurrent abort = %v, want stale", err)
		}
		close(dupErrs)
		for err := range dupErrs {
			if !errors.Is(err, ErrInboundStageBusy) && !errors.Is(err, ErrInboundStageStale) {
				t.Fatalf("duplicate Commit error = %v, want busy or stale", err)
			}
		}
		var stored model.Inbound
		if err := database.GetDB().First(&stored, seed.Id).Error; err != nil || stored.Remark != "before" {
			t.Fatalf("aborted commit mutated row: remark=%q err=%v", stored.Remark, err)
		}
		if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
			t.Fatalf("leaked reservation after race: active=%d reserved=%d", active, reserved)
		}
	})

	t.Run("duplicate commit races with admission", func(t *testing.T) {
		f := newStageServiceFixture(t)
		caller := f.caller()
		port := f.nextPort()
		seed := f.addInbound(stageTestInbound(t, "stage-dup-admit", port, "before", 1))
		updated := stageTestInbound(t, seed.Tag, port, "after-admit", 1)
		updated.Id = seed.Id
		handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

		ready := make(chan struct{})
		admitStart := make(chan struct{})
		holdPostAdmit := make(chan struct{})
		commitReq := &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}
		type res struct {
			resp *nodepb.InboundStageCommitResponse
			err  error
		}
		primaryDone := make(chan res, 1)
		go func() {
			resp, err := f.mgr.Commit(t.Context(), caller, commitReq, func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
				close(ready)
				<-admitStart
				applied, out, err := f.apply(ctx, op, inbound, precond)
				<-holdPostAdmit
				return applied, out, err
			})
			primaryDone <- res{resp: resp, err: err}
		}()
		<-ready

		// Race duplicate Commit checks directly against confirmStageAdmission mutating entry.admitted.
		var wg sync.WaitGroup
		dupErrs := make(chan error, 4)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-admitStart
				_, err := f.mgr.Commit(t.Context(), caller, commitReq, f.apply)
				dupErrs <- err
			}()
		}
		close(admitStart)
		wg.Wait()
		close(holdPostAdmit)

		primary := <-primaryDone
		if primary.err != nil || primary.resp == nil || primary.resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("primary admitted commit = (%+v, %v), want APPLIED", primary.resp, primary.err)
		}
		close(dupErrs)
		for err := range dupErrs {
			if !errors.Is(err, ErrInboundStageBusy) {
				t.Fatalf("duplicate Commit during in-flight admission = %v, want busy", err)
			}
		}
		if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
			t.Fatalf("leaked reservation after admission race: active=%d reserved=%d", active, reserved)
		}
	})
}
