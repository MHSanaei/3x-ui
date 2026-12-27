package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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
	mu            sync.Mutex
	addHook       func(*model.Inbound) error
	updateHook    func(*model.Inbound, *model.Inbound) error
	delHook       func(*model.Inbound) error
	addUserHook   func(*model.Inbound, map[string]any) error
	removeHook    func(*model.Inbound, string) error
	liveMatchHook func()
	served        map[string]*xray.InboundConfig
	adds          atomic.Int32
	updates       atomic.Int32
	dels          atomic.Int32
	addUsers      atomic.Int32
	removeUsers   atomic.Int32
}

func (f *stageFakeRuntime) setServedLocked(ib *model.Inbound) {
	if f.served == nil {
		f.served = make(map[string]*xray.InboundConfig)
	}
	if ib != nil && ib.Tag != "" {
		f.served[ib.Tag] = ib.GenXrayInboundConfig()
	}
}

func (f *stageFakeRuntime) LiveInboundMatches(expected *xray.InboundConfig) bool {
	if expected == nil || xrayLifecycleUnsettled() {
		return false
	}
	f.mu.Lock()
	hook := f.liveMatchHook
	cur := f.served[expected.Tag]
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if cur == nil {
		return false
	}
	diff, ok := xray.InboundUserOps(cur, expected)
	return ok && diff.Empty()
}

func (f *stageFakeRuntime) LiveInboundAbsent(tag string) bool {
	return !xrayLifecycleUnsettled() && !f.hasServed(tag)
}

func (f *stageFakeRuntime) servedClientEmails(tag string) map[string]struct{} {
	f.mu.Lock()
	cur := f.served[tag]
	f.mu.Unlock()
	if cur == nil {
		return nil
	}
	return xray.InboundClientEmails(cur)
}

func (f *stageFakeRuntime) hasServed(tag string) bool {
	f.mu.Lock()
	_, ok := f.served[tag]
	f.mu.Unlock()
	return ok
}

func (f *stageFakeRuntime) applyServedUserAddLocked(tag string, user map[string]any) {
	cur := f.served[tag]
	if cur == nil {
		return
	}
	var settings map[string]any
	if json.Unmarshal(cur.Settings, &settings) != nil {
		return
	}
	rawClients, _ := settings["clients"].([]any)
	email, _ := user["email"].(string)
	kept := make([]any, 0, len(rawClients)+1)
	for _, entry := range rawClients {
		if m, ok := entry.(map[string]any); ok && m["email"] == email {
			continue
		}
		kept = append(kept, entry)
	}
	kept = append(kept, user)
	settings["clients"] = kept
	encoded, err := json.Marshal(settings)
	if err != nil {
		return
	}
	cloned := *cur
	cloned.Settings = encoded
	f.served[tag] = &cloned
}

func (f *stageFakeRuntime) applyServedUserRemoveLocked(tag, email string) {
	cur := f.served[tag]
	if cur == nil {
		return
	}
	var settings map[string]any
	if json.Unmarshal(cur.Settings, &settings) != nil {
		return
	}
	rawClients, _ := settings["clients"].([]any)
	kept := make([]any, 0, len(rawClients))
	for _, entry := range rawClients {
		if m, ok := entry.(map[string]any); ok && m["email"] == email {
			continue
		}
		kept = append(kept, entry)
	}
	settings["clients"] = kept
	encoded, err := json.Marshal(settings)
	if err != nil {
		return
	}
	cloned := *cur
	cloned.Settings = encoded
	f.served[tag] = &cloned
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
		if err := add(ib); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.setServedLocked(ib)
	f.mu.Unlock()
	return nil
}

func (f *stageFakeRuntime) UpdateInbound(_ context.Context, oldIb, newIb *model.Inbound) error {
	f.updates.Add(1)
	_, update, _, _, _ := f.hooks()
	if update != nil {
		if err := update(oldIb, newIb); err != nil {
			return err
		}
	}
	f.mu.Lock()
	if oldIb != nil && oldIb.Tag != "" && (newIb == nil || newIb.Tag != oldIb.Tag) {
		delete(f.served, oldIb.Tag)
	}
	if newIb != nil && newIb.Enable {
		f.setServedLocked(newIb)
	} else if newIb != nil {
		delete(f.served, newIb.Tag)
	}
	f.mu.Unlock()
	return nil
}

func (f *stageFakeRuntime) DelInbound(_ context.Context, ib *model.Inbound) error {
	f.dels.Add(1)
	_, _, del, _, _ := f.hooks()
	if del != nil {
		if err := del(ib); err != nil {
			return err
		}
	}
	f.mu.Lock()
	if ib != nil {
		delete(f.served, ib.Tag)
	}
	f.mu.Unlock()
	return nil
}

func (f *stageFakeRuntime) AddUser(_ context.Context, ib *model.Inbound, user map[string]any) error {
	f.addUsers.Add(1)
	_, _, _, addUser, _ := f.hooks()
	if addUser != nil {
		if err := addUser(ib, user); err != nil {
			return err
		}
	}
	f.mu.Lock()
	if ib != nil {
		f.applyServedUserAddLocked(ib.Tag, user)
	}
	f.mu.Unlock()
	return nil
}

func (f *stageFakeRuntime) RemoveUser(_ context.Context, ib *model.Inbound, email string) error {
	f.removeUsers.Add(1)
	_, _, _, _, removeUser := f.hooks()
	if removeUser != nil {
		if err := removeUser(ib, email); err != nil {
			return err
		}
	}
	f.mu.Lock()
	if ib != nil {
		f.applyServedUserRemoveLocked(ib.Tag, email)
	}
	f.mu.Unlock()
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

	// Understated canonical clients manifest fails integrity without mutating SQL or leaking spool.
	updated := stageTestInbound(t, seed.Tag, port, "understated", 3)
	updated.Id = seed.Id
	zero := int32(0)
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, &zero)
	if _, err := f.commitStaged(t, caller, handle, manifest); !errors.Is(err, ErrInboundStageIntegrity) {
		t.Fatalf("understated membership commit = %v, want integrity error", err)
	}

	// Non-canonical roster variants (CLIENTS, users, null/missing clients) fail validation cleanly.
	for _, tc := range []struct {
		name     string
		settings string
	}{
		{name: "uppercase CLIENTS", settings: strings.Replace(updated.Settings, `"clients"`, `"CLIENTS"`, 1)},
		{name: "users alias", settings: strings.Replace(updated.Settings, `"clients"`, `"users"`, 1)},
		{name: "null clients", settings: `{"clients":null,"decryption":"none"}`},
		{name: "missing clients", settings: `{"decryption":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := *updated
			bad.Settings = tc.settings
			raw, err := proto.Marshal(webruntime.InboundConfigPushToProto(&bad, 0))
			if err != nil {
				t.Fatal(err)
			}
			sum := wirecodec.Sha256Hex(raw)
			chunkSize := min(256, len(raw))
			chunkCount := (len(raw) + chunkSize - 1) / chunkSize
			resp, err := f.mgr.Begin(t.Context(), caller, &nodepb.InboundStageBeginRequest{
				Operation: nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, TargetId: int64(seed.Id), TargetTag: seed.Tag,
				RevisionFingerprint: "fp-" + sum[:56], CodecVersion: wirecodec.StageCodecVersion,
				TotalBytes: int64(len(raw)), ChunkSize: int32(chunkSize), ChunkCount: int32(chunkCount),
				PayloadSha256: sum, MembershipCount: 0,
			})
			if err != nil {
				t.Fatalf("Begin %s: %v", tc.name, err)
			}
			for idx := range chunkCount {
				off := idx * chunkSize
				part := raw[off:min(off+chunkSize, len(raw))]
				if _, err := f.mgr.Chunk(t.Context(), caller, &nodepb.InboundStageChunkRequest{
					Handle: resp.Handle, Index: int32(idx), Offset: int64(off),
					ChunkSha256: wirecodec.Sha256Hex(part), Data: part,
				}); err != nil {
					t.Fatalf("Chunk %s[%d]: %v", tc.name, idx, err)
				}
			}
			if _, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
				Handle: resp.Handle, PayloadSha256: sum, TotalBytes: int64(len(raw)),
			}, f.apply); !errors.Is(err, ErrInboundStageInvalid) {
				t.Fatalf("Commit %s = %v, want ErrInboundStageInvalid", tc.name, err)
			}
		})
	}

	var stored model.Inbound
	if err := database.GetDB().First(&stored, seed.Id).Error; err != nil || stored.Remark != "previous" {
		t.Fatalf("rejected commit mutated previous revision: remark=%q err=%v", stored.Remark, err)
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
		// Once pending restart and transient fault clear, the retry reaches APPLIED.
		pendingXrayRestart.Store(nil)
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

func TestStageFailedRuntimeApplyReplayCannotClaimApplied(t *testing.T) {
	t.Run("failed initial add followed by unchanged update stays pending then recovers", func(t *testing.T) {
		f := newStageServiceFixture(t)
		caller := f.caller()
		port := f.nextPort()
		revB := stageTestInbound(t, "stage-fail-add", port, "rev-b", 2)

		// Initial staged Add commits SQL but runtime AddInbound fails; served runtime has nothing.
		f.rt.setHooks(func(*model.Inbound) error { return errors.New("add handler failed") }, nil, nil, nil, nil)
		hAdd, mAdd := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, revB.Tag, revB, nil)
		addResp, err := f.commitStaged(t, caller, hAdd, mAdd)
		if err != nil {
			t.Fatalf("initial failed staged add: %v", err)
		}
		if addResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("initial failed add outcome = %v, want RESTART_PENDING", addResp.RuntimeOutcome)
		}
		if f.rt.hasServed(revB.Tag) {
			t.Fatal("failed Add must not appear in fake runtime served state")
		}
		armAfterFail := f.arm.Load()
		if armAfterFail != 1 {
			t.Fatalf("initial failed add armed restart %d times, want 1", armAfterFail)
		}

		// Lifecycle stays blocked (pendingXrayRestart armed). Replay exact revision B via Update.
		revBUpdate := *revB
		revBUpdate.Id = int(addResp.InboundId)
		f.rt.resetCounters()
		hRep, mRep := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, revBUpdate.Id, revBUpdate.Tag, &revBUpdate, nil)
		repResp, err := f.commitStaged(t, caller, hRep, mRep)
		if err != nil {
			t.Fatalf("blocked replay after failed add: %v", err)
		}
		if repResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("replay after failed add = %v, want RESTART_PENDING", repResp.RuntimeOutcome)
		}
		if f.arm.Load() != armAfterFail {
			t.Fatalf("unchanged replay armed second restart: %d -> %d", armAfterFail, f.arm.Load())
		}
		if f.rt.hasServed(revB.Tag) {
			t.Fatal("fake runtime falsely serves handler after blocked replay")
		}

		// Clear transient fault and pending flag: unchanged retry must actually install handler and converge.
		pendingXrayRestart.Store(nil)
		f.rt.setHooks(nil, nil, nil, nil, nil)
		f.rt.resetCounters()
		hRec, mRec := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, revBUpdate.Id, revBUpdate.Tag, &revBUpdate, nil)
		recResp, err := f.commitStaged(t, caller, hRec, mRec)
		if err != nil {
			t.Fatalf("recovery unchanged retry: %v", err)
		}
		if recResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("recovery retry outcome = %v, want APPLIED", recResp.RuntimeOutcome)
		}
		if f.rt.adds.Load() != 1 || len(f.rt.servedClientEmails(revB.Tag)) != 2 {
			t.Fatalf("recovery retry did not install handler: adds=%d served=%v", f.rt.adds.Load(), f.rt.servedClientEmails(revB.Tag))
		}
	})

	t.Run("failed enabled update followed by identical update and subsequent delta", func(t *testing.T) {
		f := newStageServiceFixture(t)
		now := time.Unix(3000, 0)
		var clockMu sync.Mutex
		f.mgr.SetClockForTest(func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		})
		caller := f.caller()
		port := f.nextPort()
		seedA := f.addInbound(stageTestInbound(t, "stage-fail-upd", port, "rev-a", 1))
		if len(f.rt.servedClientEmails(seedA.Tag)) != 1 {
			t.Fatalf("seed A served = %v, want 1 client", f.rt.servedClientEmails(seedA.Tag))
		}

		// Staged Update A -> B fails on user ops and fallback replacement; SQL has B while runtime keeps A.
		revB := stageTestInbound(t, seedA.Tag, port, "rev-b", 2)
		revB.Id = seedA.Id
		f.rt.setHooks(
			func(*model.Inbound) error { return errors.New("replace add failed") },
			nil,
			func(*model.Inbound) error { return errors.New("del failed") },
			func(*model.Inbound, string) error { return errors.New("add user failed") },
			func(*model.Inbound, string) error { return errors.New("remove user failed") },
		)
		hFail, mFail := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seedA.Id, seedA.Tag, revB, nil)
		failResp, err := f.commitStaged(t, caller, hFail, mFail)
		if err != nil {
			t.Fatalf("failed update A->B: %v", err)
		}
		if failResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("failed update A->B outcome = %v, want RESTART_PENDING", failResp.RuntimeOutcome)
		}
		if got := f.rt.servedClientEmails(seedA.Tag); len(got) != 1 {
			t.Fatalf("failed update mutated served state: %v", got)
		}
		armAfterFail := f.arm.Load()
		if armAfterFail != 1 {
			t.Fatalf("failed update armed restart %d times, want 1", armAfterFail)
		}

		// Replay identical B while lifecycle blocked: must not report APPLIED or arm another restart.
		f.rt.resetCounters()
		hRep, mRep := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seedA.Id, seedA.Tag, revB, nil)
		repResp, err := f.commitStaged(t, caller, hRep, mRep)
		if err != nil {
			t.Fatalf("replay B after failed update: %v", err)
		}
		if repResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("replay B after failed update = %v, want RESTART_PENDING", repResp.RuntimeOutcome)
		}
		if f.arm.Load() != armAfterFail {
			t.Fatalf("replay B armed second restart: %d -> %d", armAfterFail, f.arm.Load())
		}
		if got := f.rt.servedClientEmails(seedA.Tag); len(got) != 1 {
			t.Fatalf("blocked replay unexpectedly altered served clients: %v", got)
		}

		// New revision C (3 clients) while runtime still only serves A (1 client) and SQL has B (2 clients):
		// must NOT apply partial delta B->C (missing client 2); must replace handler so runtime serves all 3 clients.
		pendingXrayRestart.Store(nil)
		f.rt.setHooks(nil, nil, nil, nil, nil)
		f.rt.resetCounters()
		revC := stageTestInbound(t, seedA.Tag, port, "rev-c", 3)
		revC.Id = seedA.Id
		hC, mC := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seedA.Id, seedA.Tag, revC, nil)
		cResp, err := f.commitStaged(t, caller, hC, mC)
		if err != nil {
			t.Fatalf("update C after failed B: %v", err)
		}
		if cResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("update C outcome = %v, want APPLIED", cResp.RuntimeOutcome)
		}
		if f.rt.adds.Load() != 1 || f.rt.addUsers.Load() != 0 {
			t.Fatalf("update C against unverified base did not replace handler: adds=%d addUsers=%d", f.rt.adds.Load(), f.rt.addUsers.Load())
		}
		if got := f.rt.servedClientEmails(seedA.Tag); len(got) != 3 {
			t.Fatalf("update C served %d clients (%v), want all 3", len(got), got)
		}

		// Expire both stage and push receipts, then replay unchanged C on healthy verified runtime:
		// must confirm APPLIED via live match with 0 Del/Add RPCs and 0 restarts.
		clockMu.Lock()
		now = now.Add(3 * time.Minute)
		clockMu.Unlock()
		nodePushReceipt.Delete(seedA.Id)
		f.rt.resetCounters()
		armBefore := f.arm.Load()
		hSame, mSame := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seedA.Id, seedA.Tag, revC, nil)
		sameResp, err := f.commitStaged(t, caller, hSame, mSame)
		if err != nil {
			t.Fatalf("verified unchanged retry C: %v", err)
		}
		if sameResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("verified unchanged retry C = %v, want APPLIED", sameResp.RuntimeOutcome)
		}
		if f.rt.adds.Load() != 0 || f.rt.dels.Load() != 0 || f.arm.Load() != armBefore {
			t.Fatalf("verified unchanged retry replaced handler or restarted: adds=%d dels=%d arm=%d->%d",
				f.rt.adds.Load(), f.rt.dels.Load(), armBefore, f.arm.Load())
		}
	})

	t.Run("real process live proof rejects drifted config and authorization", func(t *testing.T) {
		f := newStageServiceFixture(t)
		f.installFakeXray()
		port := freeLoopbackPort(t)
		revA := stageTestInbound(t, "stage-proc-proof", port, "rev-a", 1)
		revB := stageTestInbound(t, "stage-proc-proof", port, "rev-b", 2)
		proc := f.startFakeXray()
		local := webruntime.NewLocal(webruntime.LocalDeps{
			APIPort: func() int { return proc.GetAPIPort() },
		})

		cfgA := revA.GenXrayInboundConfig()
		cfgB := revB.GenXrayInboundConfig()
		// Handler missing from running config must not match.
		if proveLiveXrayInbound(local, cfgA).matched {
			t.Fatal("missing handler falsely matched live process")
		}
		proc.PutInbound(cfgA)
		if !proveLiveXrayInbound(local, cfgA).matched {
			t.Fatal("exact applied handler did not match live process")
		}
		if proveLiveXrayInbound(local, cfgB).matched {
			t.Fatal("stale handler A falsely matched desired revision B")
		}
		// Hot-state-unconfirmed process must never be treated as live proof.
		xrayState.markHotStateUnconfirmed()
		if proveLiveXrayInbound(local, cfgA).matched {
			t.Fatal("hot-state-unconfirmed process falsely matched live proof")
		}
		xrayState.replace(proc)
		// Unrecorded dynamic grant drift invalidates live match even when p.config still says A.
		proc.RecordServedUser(cfgA.Tag, "vless", map[string]any{"email": "rogue@stage.test", "id": "0b6d5c2e-7c1a-4f4e-9d3b-000000009999"})
		if proveLiveXrayInbound(local, cfgA).matched {
			t.Fatal("divergent liveAuthorization falsely matched A")
		}
		// Authoritative PutInbound of B restores exact match for B.
		proc.PutInbound(cfgB)
		if !proveLiveXrayInbound(local, cfgB).matched {
			t.Fatal("authoritative PutInbound B did not match live process")
		}
		// UpdateInboundConfigSnapshot advances snapshot only while config pointer matches.
		prevCfg := proc.GetConfig()
		if !proc.UpdateInboundConfigSnapshot(prevCfg, cfgB) {
			t.Fatal("UpdateInboundConfigSnapshot failed for current config pointer")
		}
		if proc.UpdateInboundConfigSnapshot(prevCfg, cfgB) {
			t.Fatal("UpdateInboundConfigSnapshot succeeded for stale config pointer")
		}
	})
}

func TestOrdinaryUpdateMustNotOverwriteProcessConfigSnapshot(t *testing.T) {
	for _, proto := range []model.Protocol{model.VLESS, model.VMESS} {
		t.Run(string(proto), func(t *testing.T) {
			f := newStageServiceFixture(t)
			f.installFakeXray()
			core := &trafficFakeCore{seeds: make(map[string][]uint32)}
			local := startTrafficFakeLocal(t, core, nil)
			mgr := webruntime.NewManager(webruntime.LocalDeps{SetNeedRestart: func() {}})
			mgr.SetLocalRuntimeOverride(local)
			webruntime.SetManager(mgr)

			port := freeLoopbackPort(t)
			tag := fmt.Sprintf("ord-snap-%s", proto)
			c1 := map[string]any{"id": "11111111-1111-4111-8111-111111111111", "email": tag + "-c1@test", "enable": true}
			c2 := map[string]any{"id": "22222222-2222-4222-8222-222222222222", "email": tag + "-c2@test", "enable": true}
			mkSettings := func(clients ...map[string]any) string {
				m := map[string]any{"clients": clients}
				if proto == model.VLESS {
					m["decryption"] = "none"
				}
				raw, _ := json.Marshal(m)
				return string(raw)
			}

			// Applied handler A in running Xray uses TCP; SQL row B has unapplied WS transport.
			revA := &model.Inbound{
				UserId: 1, Tag: tag, Remark: "rev-a", Enable: true, Port: port, Protocol: proto,
				Listen: "127.0.0.1", Settings: mkSettings(c1),
				StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":false}`,
			}
			proc := f.startFakeXray()
			proc.PutInbound(revA.GenXrayInboundConfig())

			revB := *revA
			revB.Remark = "rev-b"
			revB.StreamSettings = `{"network":"ws","security":"none","wsSettings":{"path":"/unapplied"}}`
			if err := database.GetDB().Create(&revB).Error; err != nil {
				t.Fatal(err)
			}
			if err := (&ClientService{}).SyncInbound(database.GetDB(), revB.Id, []model.Client{{ID: c1["id"].(string), Email: c1["email"].(string), Enable: true}}); err != nil {
				t.Fatal(err)
			}

			// Ordinary membership-only update B -> C adds c2 while transport in SQL remains WS.
			revC := revB
			revC.Remark = "rev-c"
			revC.Settings = mkSettings(c1, c2)
			if _, _, err := (&InboundService{}).UpdateInboundContext(t.Context(), &revC); err != nil {
				t.Fatalf("ordinary UpdateInboundContext B->C: %v", err)
			}

			// Running process snapshot must still show A's TCP transport, never the unapplied WS transport.
			snap := proc.GetConfig()
			var got *xray.InboundConfig
			for i := range snap.InboundConfigs {
				if snap.InboundConfigs[i].Tag == tag {
					got = &snap.InboundConfigs[i]
					break
				}
			}
			if got == nil {
				t.Fatal("applied inbound vanished from process snapshot")
			}
			if strings.Contains(string(got.StreamSettings), `"ws"`) || !strings.Contains(string(got.StreamSettings), `"tcp"`) {
				t.Fatalf("ordinary update manufactured unapplied transport snapshot: %s", string(got.StreamSettings))
			}
			if _, ok := xray.InboundUserOps(got, revC.GenXrayInboundConfig()); ok {
				t.Fatal("reconcile diff against snapshot would falsely skip transport repair")
			}
		})
	}
}

func TestStageDisabledMembershipChangeKeepsHealthyHandlerWithoutReplacement(t *testing.T) {
	f := newStageServiceFixture(t)
	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-disabled-noop", port, "v1", 2))
	if len(f.rt.servedClientEmails(seed.Tag)) != 2 {
		t.Fatalf("seed served = %v, want 2 enabled clients", f.rt.servedClientEmails(seed.Tag))
	}

	// Add a manually disabled 3rd client: SQL membership count changes, active runtime config does not.
	withDisabled := *seed
	withDisabled.Remark = "v2-add-disabled"
	var settings map[string]any
	if err := json.Unmarshal([]byte(seed.Settings), &settings); err != nil {
		t.Fatal(err)
	}
	clients := settings["clients"].([]any)
	clients = append(clients, map[string]any{
		"id":     "0b6d5c2e-7c1a-4f4e-9d3b-000000000099",
		"email":  "stage-disabled-noop-off@stage.test",
		"enable": false,
		"flow":   "xtls-rprx-vision",
	})
	settings["clients"] = clients
	rawWithDisabled, _ := json.Marshal(settings)
	withDisabled.Settings = string(rawWithDisabled)

	f.rt.resetCounters()
	armBefore := f.arm.Load()
	h1, m1 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &withDisabled, nil)
	resp1, err := f.commitStaged(t, caller, h1, m1)
	if err != nil {
		t.Fatalf("add disabled client commit: %v", err)
	}
	if resp1.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("add disabled client outcome = %v, want APPLIED", resp1.RuntimeOutcome)
	}
	if f.rt.adds.Load() != 0 || f.rt.dels.Load() != 0 || f.rt.addUsers.Load() != 0 || f.rt.removeUsers.Load() != 0 || f.arm.Load() != armBefore {
		t.Fatalf("disabled client add triggered runtime work: adds=%d dels=%d addUsers=%d remUsers=%d arm=%d->%d",
			f.rt.adds.Load(), f.rt.dels.Load(), f.rt.addUsers.Load(), f.rt.removeUsers.Load(), armBefore, f.arm.Load())
	}
	var stored1 model.Inbound
	if err := database.GetDB().First(&stored1, seed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if storedClients, err := (&InboundService{}).GetClients(&stored1); err != nil || len(storedClients) != 3 {
		t.Fatalf("stored SQL clients after disabled add = (%d, %v), want 3", len(storedClients), err)
	}

	// Remove the disabled client and reorder streamSettings keys: still an effective empty diff -> APPLIED with 0 RPCs.
	removedDisabled := *seed
	removedDisabled.Remark = "v3-drop-disabled"
	removedDisabled.StreamSettings = `{"security":"none","network":"tcp"}`
	h2, m2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &removedDisabled, nil)
	resp2, err := f.commitStaged(t, caller, h2, m2)
	if err != nil {
		t.Fatalf("remove disabled client commit: %v", err)
	}
	if resp2.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
		t.Fatalf("remove disabled client outcome = %v, want APPLIED", resp2.RuntimeOutcome)
	}
	if f.rt.adds.Load() != 0 || f.rt.dels.Load() != 0 || f.rt.addUsers.Load() != 0 || f.rt.removeUsers.Load() != 0 || f.arm.Load() != armBefore {
		t.Fatalf("disabled client removal triggered runtime work: adds=%d dels=%d addUsers=%d remUsers=%d arm=%d->%d",
			f.rt.adds.Load(), f.rt.dels.Load(), f.rt.addUsers.Load(), f.rt.removeUsers.Load(), armBefore, f.arm.Load())
	}
	var stored2 model.Inbound
	if err := database.GetDB().First(&stored2, seed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if storedClients, err := (&InboundService{}).GetClients(&stored2); err != nil || len(storedClients) != 2 {
		t.Fatalf("stored SQL clients after disabled remove = (%d, %v), want 2", len(storedClients), err)
	}
}

func TestStageSnapshotOwnershipCASAndHotStateUnconfirmed(t *testing.T) {
	setupLocalStage := func(t *testing.T, tag string, port int) (*stageServiceFixture, *trafficFakeCore, *webruntime.Local, *xray.Process, *model.Inbound) {
		t.Helper()
		f := newStageServiceFixture(t)
		f.installFakeXray()
		core := &trafficFakeCore{seeds: make(map[string][]uint32), failAdd: make(map[string]error)}
		local := startTrafficFakeLocal(t, core, nil)
		mgr := webruntime.NewManager(webruntime.LocalDeps{SetNeedRestart: func() {}})
		mgr.SetLocalRuntimeOverride(local)
		webruntime.SetManager(mgr)
		proc := f.startFakeXray()
		seed := stageTestInbound(t, tag, port, "v1", 1)
		if err := database.GetDB().Create(seed).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&ClientService{}).SyncInbound(database.GetDB(), seed.Id, []model.Client{
			{ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000001", Email: tag + "-c1@stage.test", Enable: true, Flow: "xtls-rprx-vision"},
		}); err != nil {
			t.Fatal(err)
		}
		rtSeed, err := buildRuntimeInboundFromSnapshot(seed, nil)
		if err != nil {
			t.Fatal(err)
		}
		proc.PutInbound(rtSeed.GenXrayInboundConfig())
		return f, core, local, proc, seed
	}

	t.Run("snapshot CAS failure between proof and publication stays pending then converges", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, core, _, proc, seed := setupLocalStage(t, "stage-cas-fail", port)
		caller := f.caller()
		updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
		updated.Id = seed.Id

		// Replace proc.config mid-AddUser so the final snapshot CAS fails deterministically.
		concurrentCfg := *proc.GetConfig()
		concurrentCfg.RouterConfig = []byte(`{"rules":[{"type":"field","outboundTag":"direct"}]}`)
		var swapped atomic.Bool
		core.onAlter = func(_ string, op, _ string) {
			if op == "add" && swapped.CompareAndSwap(false, true) {
				proc.SetConfig(&concurrentCfg)
			}
		}

		armBefore := f.arm.Load()
		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil {
			t.Fatalf("staged commit with CAS conflict: %v", err)
		}
		if !swapped.Load() {
			t.Fatal("test did not trigger mid-RPC config swap")
		}
		if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("CAS conflict outcome = %v, want RESTART_PENDING", resp.RuntimeOutcome)
		}
		if proc.GetConfig() != &concurrentCfg {
			t.Fatal("failed CAS overwrote concurrent process config snapshot")
		}
		if f.arm.Load() != armBefore {
			t.Fatalf("CAS conflict armed unexpected restart: %d -> %d", armBefore, f.arm.Load())
		}

		// After lifecycle converges with the updated config, unchanged replay confirms APPLIED cleanly.
		core.onAlter = nil
		rtUpdated, err := buildRuntimeInboundFromSnapshot(updated, nil)
		if err != nil {
			t.Fatal(err)
		}
		proc.PutInbound(rtUpdated.GenXrayInboundConfig())
		h2, m2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp2, err := f.commitStaged(t, caller, h2, m2)
		if err != nil || resp2.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("post-convergence replay = (%+v, %v), want APPLIED", resp2, err)
		}
	})

	t.Run("process owner replacement between proof and publication stays pending", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, core, _, proc1, seed := setupLocalStage(t, "stage-owner-swap", port)
		caller := f.caller()
		updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
		updated.Id = seed.Id

		cfg1Before := proc1.GetConfig()
		proc2 := xray.NewProcess(&xray.Config{})
		var swapped atomic.Bool
		core.onAlter = func(_ string, op, _ string) {
			if op == "add" && swapped.CompareAndSwap(false, true) {
				xrayState.replace(proc2)
			}
		}

		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil {
			t.Fatalf("staged commit with owner swap: %v", err)
		}
		if !swapped.Load() {
			t.Fatal("test did not swap currentXrayProcess mid-RPC")
		}
		if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("owner swap outcome = %v, want RESTART_PENDING", resp.RuntimeOutcome)
		}
		if proc1.GetConfig() != cfg1Before {
			t.Fatal("replaced owner snapshot was unexpectedly mutated")
		}
		if len(proc2.GetConfig().InboundConfigs) != 0 {
			t.Fatal("new owner snapshot was unexpectedly populated without proof")
		}
	})

	t.Run("partial delta failure leaves snapshot untouched and stays pending", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, core, _, proc, seed := setupLocalStage(t, "stage-partial-fail", port)
		caller := f.caller()
		updated := stageTestInbound(t, seed.Tag, port, "v3", 3)
		updated.Id = seed.Id

		// Fail the 3rd user add; fallback AddInbound on UnimplementedHandlerServiceServer also fails.
		core.failAdd[seed.Tag+"-c3@stage.test"] = errors.New("injected partial failure")
		cfgBefore := proc.GetConfig()
		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil {
			t.Fatalf("partial failure staged commit: %v", err)
		}
		if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("partial failure outcome = %v, want RESTART_PENDING", resp.RuntimeOutcome)
		}
		if proc.GetConfig() != cfgBefore {
			t.Fatal("partial delta failure unexpectedly advanced process snapshot")
		}
	})

	t.Run("runtime flow gating matches GetXrayConfig for hot user ops", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, core, _, _, seed := setupLocalStage(t, "stage-flow-gate", port)
		core.flows = make(map[string]string)
		caller := f.caller()
		updated := stageTestInbound(t, seed.Tag, port, "flow-v2", 2)
		updated.Id = seed.Id
		// Attach ineligible Vision flow on security:none TCP; runtime must strip it while SQL retains it.
		var parsed map[string]any
		if err := json.Unmarshal([]byte(updated.Settings), &parsed); err != nil {
			t.Fatalf("unmarshal settings: %v", err)
		}
		for _, raw := range parsed["clients"].([]any) {
			raw.(map[string]any)["flow"] = "xtls-rprx-vision"
		}
		rawSettings, _ := json.Marshal(parsed)
		updated.Settings = string(rawSettings)

		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil || resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("flow-gated staged commit = (%+v, %v), want APPLIED", resp, err)
		}
		core.mu.Lock()
		gotFlow := core.flows[seed.Tag+"|"+seed.Tag+"-c2@stage.test"]
		core.mu.Unlock()
		if gotFlow != "" {
			t.Fatalf("hot AddUser passed ineligible flow %q on security:none TCP, want empty", gotFlow)
		}
		var stored model.Inbound
		if err := database.GetDB().First(&stored, seed.Id).Error; err != nil {
			t.Fatalf("load stored inbound: %v", err)
		}
		storedClients, err := ParseInboundSettingsClients(stored.Settings)
		if err != nil || len(storedClients) != 2 || storedClients[1].Flow != "xtls-rprx-vision" {
			t.Fatalf("stored SQL flow was not preserved: clients=%+v err=%v", storedClients, err)
		}
		// TLS TCP normalizes xtls-rprx-vision-udp443 to xtls-rprx-vision, unless DisableFlow is set.
		tlsIb := stored
		tlsIb.StreamSettings = `{"network":"tcp","security":"tls"}`
		tlsIb.Settings = strings.ReplaceAll(tlsIb.Settings, `"xtls-rprx-vision"`, `"xtls-rprx-vision-udp443"`)
		tlsRuntime, err := buildRuntimeInboundFromSnapshot(&tlsIb, nil)
		if err != nil {
			t.Fatalf("buildRuntimeInboundFromSnapshot(tls): %v", err)
		}
		tlsClients, _ := ParseInboundSettingsClients(tlsRuntime.Settings)
		if len(tlsClients) != 2 || tlsClients[1].Flow != "xtls-rprx-vision" {
			t.Fatalf("tls runtime flow = %+v, want normalized xtls-rprx-vision", tlsClients)
		}
		tlsIb.DisableFlow = true
		disabledRuntime, err := buildRuntimeInboundFromSnapshot(&tlsIb, nil)
		if err != nil {
			t.Fatalf("buildRuntimeInboundFromSnapshot(disableFlow): %v", err)
		}
		disabledClients, _ := ParseInboundSettingsClients(disabledRuntime.Settings)
		if len(disabledClients) != 2 || disabledClients[1].Flow != "" {
			t.Fatalf("DisableFlow runtime flow = %+v, want empty", disabledClients)
		}
	})

	t.Run("owner swap between successful hot proof/CAS or full Add and receipt publication stays pending", func(t *testing.T) {
		t.Run("after hot proof/CAS", func(t *testing.T) {
			port := freeLoopbackPort(t)
			f, _, _, proc1, seed := setupLocalStage(t, "stage-gap-cas", port)
			caller := f.caller()
			updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
			updated.Id = seed.Id
			h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

			// Deterministic barrier after hot CAS succeeds and before Commit publishes its receipt.
			appliedCh := make(chan struct{})
			releaseCh := make(chan struct{})
			applyWithGap := func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
				applied, out, err := f.apply(ctx, op, inbound, precond)
				if err != nil || !out.RuntimeApplied {
					t.Errorf("expected hot apply to succeed before barrier: out=%+v err=%v", out, err)
				}
				close(appliedCh)
				<-releaseCh
				return applied, out, err
			}
			type res struct {
				resp *nodepb.InboundStageCommitResponse
				err  error
			}
			done := make(chan res, 1)
			go func() {
				resp, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
					Handle: h, PayloadSha256: m.sum, TotalBytes: int64(len(m.raw)),
				}, applyWithGap)
				done <- res{resp: resp, err: err}
			}()
			<-appliedCh

			// Swap in a healthy running process with an older 1-client config while DB keeps v2.
			staleCfg := *proc1.GetConfig()
			rtOld, err := buildRuntimeInboundFromSnapshot(seed, nil)
			if err != nil {
				t.Fatal(err)
			}
			staleCfg.InboundConfigs = []xray.InboundConfig{*rtOld.GenXrayInboundConfig()}
			_ = proc1.Stop()
			staleProc := xray.NewProcess(&staleCfg)
			if err := staleProc.Start(); err != nil {
				t.Fatalf("start stale core: %v", err)
			}
			waitForTestProcessAPIPort(t, staleProc, staleProc.GetAPIPort())
			xrayState.replace(staleProc)
			close(releaseCh)

			first := <-done
			if first.err != nil || first.resp == nil || !first.resp.Committed ||
				first.resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("first Commit after gap owner swap = (%+v, %v), want Committed RESTART_PENDING", first.resp, first.err)
			}
			replay, err := f.commitStaged(t, caller, h, m)
			if err != nil || !replay.Committed || replay.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("same-handle Commit replay after gap swap = (%+v, %v), want Committed RESTART_PENDING", replay, err)
			}
			beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
			beginAgain, err := f.mgr.Begin(t.Context(), caller, beginReq)
			if err != nil || !beginAgain.AlreadyApplied || beginAgain.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("same-payload Begin after gap swap = (%+v, %v), want AlreadyApplied RESTART_PENDING", beginAgain, err)
			}

			// Converging a subsequent lifecycle serving the real committed config resolves to APPLIED.
			_ = staleProc.Stop()
			f.startFakeXray()
			xrayLastCompletedSeq.Store(xrayApplySeq.Load() + 1)
			okBegin, err := f.mgr.Begin(t.Context(), caller, beginReq)
			if err != nil || !okBegin.AlreadyApplied || okBegin.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
				t.Fatalf("recovered Begin after gap swap = (%+v, %v), want AlreadyApplied APPLIED", okBegin, err)
			}
		})

		t.Run("after full handler Add", func(t *testing.T) {
			f := newStageServiceFixture(t)
			caller := f.caller()
			ib := stageTestInbound(t, "stage-gap-add", f.nextPort(), "v1", 2)
			h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)

			appliedCh := make(chan struct{})
			releaseCh := make(chan struct{})
			applyWithGap := func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
				applied, out, err := f.apply(ctx, op, inbound, precond)
				if err != nil || !out.RuntimeApplied {
					t.Errorf("expected full Add to succeed before barrier: out=%+v err=%v", out, err)
				}
				close(appliedCh)
				<-releaseCh
				return applied, out, err
			}
			type res struct {
				resp *nodepb.InboundStageCommitResponse
				err  error
			}
			done := make(chan res, 1)
			go func() {
				resp, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
					Handle: h, PayloadSha256: m.sum, TotalBytes: int64(len(m.raw)),
				}, applyWithGap)
				done <- res{resp: resp, err: err}
			}()
			<-appliedCh
			// Drop the handler from live served state before receipt publication.
			f.rt.mu.Lock()
			delete(f.rt.served, ib.Tag)
			f.rt.mu.Unlock()
			close(releaseCh)

			first := <-done
			if first.err != nil || first.resp == nil || !first.resp.Committed ||
				first.resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("first Add Commit after live drop = (%+v, %v), want Committed RESTART_PENDING", first.resp, first.err)
			}
			replay, err := f.commitStaged(t, caller, h, m)
			if err != nil || !replay.Committed || replay.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("same-handle Add replay after live drop = (%+v, %v), want Committed RESTART_PENDING", replay, err)
			}
		})
	})

	t.Run("replay proof shares heavy commitGate and honors request cancellation", func(t *testing.T) {
		f := newStageServiceFixture(t)
		caller := f.caller()
		port := f.nextPort()
		seed := f.addInbound(stageTestInbound(t, "stage-heavy-gate", port, "v1", 1))
		updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
		updated.Id = seed.Id
		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil || resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("seed commit = (%+v, %v), want APPLIED", resp, err)
		}

		// Pause the first replay inside live verification while holding commitGate (outside SQLite tx).
		entered := make(chan struct{})
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var once sync.Once
		f.rt.mu.Lock()
		f.rt.liveMatchHook = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		f.rt.mu.Unlock()
		t.Cleanup(func() {
			f.rt.mu.Lock()
			f.rt.liveMatchHook = nil
			f.rt.mu.Unlock()
		})

		type res struct {
			resp *nodepb.InboundStageCommitResponse
			err  error
		}
		primaryDone := make(chan res, 1)
		go func() {
			r, e := f.commitStaged(t, caller, h, m)
			primaryDone <- res{resp: r, err: e}
		}()
		<-entered

		// While one heavy replay holds commitGate, concurrent Commit replay and Begin fast-confirm get BUSY.
		if _, err := f.commitStaged(t, caller, h, m); !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("concurrent Commit replay while heavy gate busy = %v, want ErrInboundStageBusy", err)
		}
		beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		var baselineReads atomic.Int32
		query := database.GetDB().Callback().Query()
		const hook = "test:stage_busy_begin_baseline"
		if err := query.Before("gorm:query").Register(hook, func(tx *gorm.DB) {
			if tx.Statement.Table == "inbounds" {
				baselineReads.Add(1)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.mgr.Begin(t.Context(), caller, beginReq); !errors.Is(err, ErrInboundStageBusy) {
			_ = query.Remove(hook)
			t.Fatalf("concurrent Begin fast-confirm while heavy gate busy = %v, want ErrInboundStageBusy", err)
		}
		if err := query.Remove(hook); err != nil {
			t.Fatal(err)
		}
		if got := baselineReads.Load(); got != 0 {
			t.Fatalf("busy Begin issued %d inbound queries", got)
		}
		unblock()

		primary := <-primaryDone
		if primary.err != nil || primary.resp == nil || primary.resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("primary replay = (%+v, %v), want APPLIED", primary.resp, primary.err)
		}

		// Cancelled read-only replay exits promptly without leaking commitGate or BeginDatabaseWork.
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := f.mgr.Begin(cancelCtx, caller, beginReq); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Begin replay = %v, want context.Canceled", err)
		}
		if _, err := f.mgr.Commit(cancelCtx, caller, &nodepb.InboundStageCommitRequest{
			Handle: h, PayloadSha256: m.sum, TotalBytes: int64(len(m.raw)),
		}, f.apply); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Commit replay = %v, want context.Canceled", err)
		}
		// Gate and DB work fence are clear: healthy replay still converges.
		okResp, err := f.commitStaged(t, caller, h, m)
		if err != nil || okResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("post-cancel healthy replay = (%+v, %v), want APPLIED", okResp, err)
		}
	})

	t.Run("non-TLS running Vision handler cannot claim APPLIED or publish corrected snapshot before repair", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, core, _, proc, seed := setupLocalStage(t, "stage-nontls-drift", port)
		// Seed running core with an UNCORRECTED non-TLS handler still carrying xtls-rprx-vision.
		proc.PutInbound(seed.GenXrayInboundConfig())
		cfgBefore := proc.GetConfig()
		caller := f.caller()

		// Membership-only update must NOT pass live proof against the uncorrected Vision handler;
		// fallback Del+Add fails on UnimplementedHandlerServiceServer -> stays RESTART_PENDING.
		updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
		updated.Id = seed.Id
		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil {
			t.Fatalf("drift commit: %v", err)
		}
		if resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("uncorrected non-TLS Vision handler outcome = %v, want RESTART_PENDING", resp.RuntimeOutcome)
		}
		if proc.GetConfig() != cfgBefore {
			t.Fatal("uncorrected non-TLS Vision handler falsely published corrected snapshot")
		}
		core.mu.Lock()
		alters := len(core.flows)
		core.mu.Unlock()
		if alters != 0 {
			t.Fatalf("uncorrected handler unexpectedly ran user-only ops: %d", alters)
		}

		// Once core actually runs the repaired flow-stripped config, replay confirms APPLIED.
		pendingXrayRestart.Store(nil)
		rtRepaired, err := buildRuntimeInboundFromSnapshot(updated, nil)
		if err != nil {
			t.Fatal(err)
		}
		proc.PutInbound(rtRepaired.GenXrayInboundConfig())
		h2, m2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp2, err := f.commitStaged(t, caller, h2, m2)
		if err != nil || resp2.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("repaired handler replay = (%+v, %v), want APPLIED", resp2, err)
		}
	})

	t.Run("root settings.flow hot-apply parity on TLS and refusal when ineligible", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, core, _, proc, seed := setupLocalStage(t, "stage-root-flow", port)
		core.flows = make(map[string]string)
		caller := f.caller()

		// Seed REALITY inbound with root settings.flow and client omitting per-client flow.
		seed.StreamSettings = `{"network":"tcp","security":"reality","realitySettings":{"privateKey":"k","serverNames":["example.com"],"shortIds":[""]}}`
		seed.Settings = `{"decryption":"none","flow":"xtls-rprx-vision","clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000001","email":"stage-root-flow-c1@stage.test","enable":true}]}`
		if err := database.GetDB().Save(seed).Error; err != nil {
			t.Fatal(err)
		}
		rtSeed, err := buildRuntimeInboundFromSnapshot(seed, nil)
		if err != nil {
			t.Fatal(err)
		}
		proc.PutInbound(rtSeed.GenXrayInboundConfig())

		// Add client omitting flow -> hot AddUser must materialize inherited xtls-rprx-vision.
		updated := *seed
		updated.Remark = "root-flow-v2"
		updated.Settings = `{"decryption":"none","flow":"xtls-rprx-vision","clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000001","email":"stage-root-flow-c1@stage.test","enable":true},{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000002","email":"stage-root-flow-c2@stage.test","enable":true}]}`
		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil || resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("root-flow TLS hot add = (%+v, %v), want APPLIED", resp, err)
		}
		core.mu.Lock()
		gotFlow := core.flows[seed.Tag+"|stage-root-flow-c2@stage.test"]
		core.mu.Unlock()
		if gotFlow != "xtls-rprx-vision" {
			t.Fatalf("hot AddUser inherited root flow = %q, want xtls-rprx-vision", gotFlow)
		}

		// With DisableFlow=true and root settings.flow set, user-only hot shortcut must be refused.
		updated.DisableFlow = true
		if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", seed.Id).Update("disable_flow", true).Error; err != nil {
			t.Fatal(err)
		}
		rtDisabled, _ := buildRuntimeInboundFromSnapshot(&updated, nil)
		proc.PutInbound(rtDisabled.GenXrayInboundConfig())
		v3 := updated
		v3.Remark = "root-flow-v3"
		v3.Settings = `{"decryption":"none","flow":"xtls-rprx-vision","clients":[{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000001","email":"stage-root-flow-c1@stage.test","enable":true},{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000002","email":"stage-root-flow-c2@stage.test","enable":true},{"id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000003","email":"stage-root-flow-c3@stage.test","enable":true}]}`
		h3, m3 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, &v3, nil)
		resp3, err := f.commitStaged(t, caller, h3, m3)
		if err != nil {
			t.Fatalf("DisableFlow root-flow commit: %v", err)
		}
		if resp3.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("DisableFlow with root settings.flow outcome = %v, want RESTART_PENDING", resp3.RuntimeOutcome)
		}
		core.mu.Lock()
		_, addedC3 := core.flows[seed.Tag+"|stage-root-flow-c3@stage.test"]
		core.mu.Unlock()
		if addedC3 {
			t.Fatal("DisableFlow with root settings.flow unexpectedly ran user-only hot AddUser")
		}
	})

	t.Run("live replay separates historical receipts from manual stop, unconfirmed, owner swap, and ordinary receipts", func(t *testing.T) {
		port := freeLoopbackPort(t)
		f, _, _, proc, seed := setupLocalStage(t, "stage-live-replay", port)
		caller := f.caller()
		updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
		updated.Id = seed.Id
		h, m := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
		resp, err := f.commitStaged(t, caller, h, m)
		if err != nil || resp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("initial staged commit = (%+v, %v), want APPLIED", resp, err)
		}
		beginReq, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

		assertPendingReplay := func(label string) {
			t.Helper()
			armBefore := f.arm.Load()
			bResp, err := f.mgr.Begin(t.Context(), caller, beginReq)
			if err != nil || !bResp.AlreadyApplied || bResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("%s Begin replay = (%+v, %v), want AlreadyApplied RESTART_PENDING", label, bResp, err)
			}
			cResp, err := f.commitStaged(t, caller, h, m)
			if err != nil || !cResp.Committed || cResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("%s Commit replay = (%+v, %v), want Committed RESTART_PENDING", label, cResp, err)
			}
			if f.arm.Load() != armBefore {
				t.Fatalf("%s replay re-armed restart: %d -> %d", label, armBefore, f.arm.Load())
			}
		}

		// Manual stop after APPLIED must report RESTART_PENDING without re-arming restart.
		isManuallyStopped.Store(true)
		assertPendingReplay("manual-stop")
		isManuallyStopped.Store(false)

		// Hot-state-unconfirmed after APPLIED must report RESTART_PENDING.
		xrayState.markHotStateUnconfirmed()
		assertPendingReplay("hot-unconfirmed")
		xrayState.replace(proc)

		// Dynamic rogue grant on the same process must invalidate O(1) fast-path and report RESTART_PENDING.
		proc.RecordServedUser(seed.Tag, "vless", map[string]any{"email": "rogue@stage.test", "id": "0b6d5c2e-7c1a-4f4e-9d3b-000000009999"})
		assertPendingReplay("rogue-grant")
		proc.ConfirmUserRemoval(seed.Tag, "rogue@stage.test")()

		// Healthy state on the same live process returns to APPLIED.
		okResp, err := f.mgr.Begin(t.Context(), caller, beginReq)
		if err != nil || !okResp.AlreadyApplied || okResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("recovered same-process Begin replay = (%+v, %v), want AlreadyApplied APPLIED", okResp, err)
		}

		// Owner process swap with empty config (unchanged SQL) must report RESTART_PENDING.
		emptyProc := xray.NewProcess(&xray.Config{})
		xrayState.replace(emptyProc)
		assertPendingReplay("owner-swap")

		// Stopping the old process and replacing it with a running process serving the committed config restores APPLIED.
		_ = proc.Stop()
		f.startFakeXray()
		okResp, err = f.mgr.Begin(t.Context(), caller, beginReq)
		if err != nil || !okResp.AlreadyApplied || okResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
			t.Fatalf("recovered new-owner Begin replay = (%+v, %v), want AlreadyApplied APPLIED", okResp, err)
		}

		// Ordinary non-staged nodePushReceipt must not upgrade to staged APPLIED when live process drifted.
		ordInbound := stageTestInbound(t, seed.Tag, port, "v3-ordinary", 2)
		ordInbound.Id = seed.Id
		ordSvc := &InboundService{FromNodeSync: true, MasterGuid: caller.MasterGuid}
		if _, _, err := ordSvc.UpdateInboundContext(t.Context(), ordInbound); err != nil {
			t.Fatalf("ordinary update: %v", err)
		}
		xrayState.replace(emptyProc)
		hOrd, mOrd := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, ordInbound, nil)
		ordStageResp, err := f.commitStaged(t, caller, hOrd, mOrd)
		if err != nil || !ordStageResp.Committed || ordStageResp.RuntimeOutcome != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
			t.Fatalf("staged replay hitting ordinary receipt with drifted core = (%+v, %v), want Committed RESTART_PENDING", ordStageResp, err)
		}
	})
}

func TestStageInitialTrafficBatchPreservesImportedAndAccumulatedUsage(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprintf("duplicate=%t", duplicate), func(t *testing.T) {
			f := newStageServiceFixture(t)
			inbound := f.addInbound(stageTestInbound(t, "stage-traffic-batch", f.nextPort(), "v1", 1))
			db := database.GetDB()
			seed := []xray.ClientTraffic{
				{InboundId: inbound.Id, Email: "imported", Up: 10, Total: 20, Enable: true},
				{InboundId: inbound.Id, Email: "existing", Down: 30, Total: 40, Enable: true},
			}
			if err := db.Create(&seed).Error; err != nil {
				t.Fatal(err)
			}
			clients := []model.Client{{Email: "imported", TotalGB: 100}, {Email: "existing", TotalGB: 200}}
			for i := range 200 {
				clients = append(clients, model.Client{Email: fmt.Sprintf("stage-batch-%d", i), Enable: true})
			}
			wantTotal := int64(200)
			if duplicate {
				wantTotal = 300
				clients = append(clients, model.Client{Email: "existing", TotalGB: wantTotal})
			}
			svc := &InboundService{StageOutcome: &InboundApplyOutcome{}}
			if err := db.Transaction(func(tx *gorm.DB) error {
				return svc.addInitialClientStats(tx, inbound.Id, clients, map[string]bool{"imported": true})
			}); err != nil {
				t.Fatal(err)
			}
			var imported, existing xray.ClientTraffic
			if err := db.First(&imported, seed[0].Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.First(&existing, seed[1].Id).Error; err != nil {
				t.Fatal(err)
			}
			if imported.Up != 10 || imported.Total != 20 || !imported.Enable ||
				existing.Down != 30 || existing.Total != wantTotal || existing.Enable {
				t.Fatalf("unexpected traffic: imported=%+v existing=%+v", imported, existing)
			}
			var added int64
			if err := db.Model(&xray.ClientTraffic{}).Where("inbound_id = ? AND email LIKE ? AND enable = ?", inbound.Id, "stage-batch-%", true).
				Count(&added).Error; err != nil || added != 200 {
				t.Fatalf("new enabled rows = %d, err=%v, want 200", added, err)
			}
		})
	}
}

func TestStageReceiptRetainsApplyEvidenceWhileLifecycleIsUnsettled(t *testing.T) {
	for _, source := range []string{"staged apply", "staged disable", "ordinary update receipt"} {
		t.Run(source, func(t *testing.T) {
			f := newStageServiceFixture(t)
			caller := f.caller()
			seed := f.addInbound(stageTestInbound(t, "stage-temporary-pending", f.nextPort(), "v1", 1))
			updated := stageTestInbound(t, seed.Tag, seed.Port, "v2", 2)
			updated.Id = seed.Id
			if source == "staged disable" {
				updated.Enable = false
			}
			op := nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE

			if source == "ordinary update receipt" {
				var ordinary model.Inbound
				webruntime.InboundConfigPushFromProto(webruntime.InboundConfigPushToProto(updated, 0), &ordinary)
				ordinary.Id, ordinary.UserId = seed.Id, caller.UserID
				svc := &InboundService{FromNodeSync: true, MasterGuid: caller.MasterGuid}
				if _, needRestart, err := svc.UpdateInboundContext(t.Context(), &ordinary); err != nil || needRestart {
					t.Fatalf("ordinary update: needRestart=%v err=%v", needRestart, err)
				}
			}
			req, _ := f.beginStageRequest(t, caller, op, seed.Id, seed.Tag, updated, nil)
			handle, manifest := f.beginStage(t, caller, op, seed.Id, seed.Tag, updated, nil)
			commit := &nodepb.InboundStageCommitRequest{Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw))}
			writes := countStageInboundWrites(t)
			if source == "ordinary update receipt" {
				isNeedXrayReconcile.Store(true)
			}
			resp, err := f.mgr.Commit(t.Context(), caller, commit, func(ctx context.Context, op nodepb.InboundStageOperation, ib *model.Inbound, precond func(*gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
				applied, outcome, err := f.apply(ctx, op, ib, precond)
				isNeedXrayReconcile.Store(true)
				return applied, outcome, err
			})
			if err != nil || !resp.GetCommitted() || resp.GetRuntimeOutcome() != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING {
				t.Fatalf("commit while lifecycle is unsettled = (%+v, %v), want committed pending", resp, err)
			}
			process, completedSeq, applySeq := currentXrayProcess(), xrayLastCompletedSeq.Load(), xrayApplySeq.Load()
			if source == "ordinary update receipt" && writes.Load() != 0 {
				t.Fatal("staged commit reapplied the ordinary update")
			}
			writes.Store(0)
			isNeedXrayReconcile.Store(false)
			replay, err := f.commitStaged(t, caller, handle, manifest)
			if err != nil || !replay.GetCommitted() || replay.GetRuntimeOutcome() != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
				t.Fatalf("Commit replay = (%+v, %v), want APPLIED", replay, err)
			}
			begin, err := f.mgr.Begin(t.Context(), caller, req)
			if err != nil || !begin.GetAlreadyApplied() || begin.GetHandle() != "" || begin.GetRuntimeOutcome() != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
				t.Fatalf("Begin replay = (%+v, %v), want APPLIED without a new stage", begin, err)
			}
			if writes.Load() != 0 || currentXrayProcess() != process || xrayLastCompletedSeq.Load() != completedSeq || xrayApplySeq.Load() != applySeq {
				t.Fatal("replay changed the database or advanced the runtime lifecycle")
			}
		})
	}
}

func TestStageReplayRejectsSupersededProofAfterLiveCheck(t *testing.T) {
	for _, replay := range []string{"Begin", "Commit"} {
		for _, invalidate := range []string{"revision", "AbortAll"} {
			t.Run(replay+"/"+invalidate, func(t *testing.T) {
				f := newStageServiceFixture(t)
				caller := f.caller()
				seed := f.addInbound(stageTestInbound(t, "stage-replay-superseded", f.nextPort(), "v1", 1))
				updated := stageTestInbound(t, seed.Tag, seed.Port, "v2", 2)
				updated.Id = seed.Id
				op := nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE
				req, _ := f.beginStageRequest(t, caller, op, seed.Id, seed.Tag, updated, nil)
				handle, manifest := f.beginStage(t, caller, op, seed.Id, seed.Tag, updated, nil)
				resp, err := f.commitStaged(t, caller, handle, manifest)
				if err != nil || resp.GetRuntimeOutcome() != nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED {
					t.Fatalf("commit = (%+v, %v), want APPLIED", resp, err)
				}

				interleaved := false
				f.rt.mu.Lock()
				f.rt.liveMatchHook = func() {
					interleaved = true
					if invalidate == "AbortAll" {
						f.mgr.AbortAll()
						return
					}
					if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", seed.Id).Update("remark", "superseded during replay").Error; err != nil {
						t.Fatal(err)
					}
				}
				f.rt.mu.Unlock()
				if replay == "Begin" {
					_, err = f.mgr.Begin(t.Context(), caller, req)
				} else {
					_, err = f.commitStaged(t, caller, handle, manifest)
				}
				if !interleaved || !errors.Is(err, ErrInboundStageStale) {
					t.Fatalf("replay = %v, interleaved=%t, want stale after live check", err, interleaved)
				}
			})
		}
	}
}

func TestStageSpoolOwnershipLocksAndConcurrentLifecycle(t *testing.T) {
	t.Run("unremovable orphan prevents spool admission", func(t *testing.T) {
		f := newStageServiceFixture(t)
		root := t.TempDir()
		orphan := filepath.Join(root, "stage-"+strings.Repeat("f", 32)+".bin")
		blocker := filepath.Join(orphan, "child")
		if err := os.Mkdir(orphan, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blocker, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		mgr := NewInboundStageManager(root, f.mgr.Limits())
		t.Cleanup(mgr.Close)
		caller := f.caller()
		ib := stageTestInbound(t, "spool-orphan-cleanup", f.nextPort(), "v1", 1)
		req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)
		if _, err := mgr.Begin(t.Context(), caller, req); !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("Begin with unremovable orphan = %v, want BUSY", err)
		}
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Begin(t.Context(), caller, req); err != nil {
			t.Fatalf("Begin after orphan can be removed: %v", err)
		}
		if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned orphan remained: %v", err)
		}
	})

	t.Run("detached spool still owns the root during unlink", func(t *testing.T) {
		f := newStageServiceFixture(t)
		mgr := NewInboundStageManager("", f.mgr.Limits())
		t.Cleanup(mgr.Close)
		root := defaultStageSpoolRoot()
		caller := f.caller()
		ib := stageTestInbound(t, "spool-inflight-unlink", f.nextPort(), "v1", 1)
		req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)
		begin, err := mgr.Begin(t.Context(), caller, req)
		if err != nil {
			t.Fatal(err)
		}

		mgr.mu.Lock()
		entry := mgr.stages[begin.Handle]
		path, detached := mgr.detachEntryLocked(entry)
		mgr.pendingReleases[path] = entry.totalBytes
		releases := mgr.drainPendingReleasesLocked()
		mgr.mu.Unlock()
		finish := sync.OnceFunc(func() { mgr.releaseFiles(releases) })
		defer finish()
		if !detached || len(releases) != 1 {
			t.Fatalf("detached=%t, releases=%v", detached, releases)
		}
		mgr.AbortAll()
		t.Setenv("XUI_DB_FOLDER", t.TempDir())
		if _, _, release, err := mgr.acquireSpoolForBegin(); !errors.Is(err, ErrInboundStageBusy) {
			if release != nil {
				release()
			}
			t.Fatalf("root switch while unlink is in flight = %v, want BUSY", err)
		}
		contender := NewInboundStageManager(root, mgr.Limits())
		t.Cleanup(contender.Close)
		if _, err := contender.Begin(t.Context(), caller, req); !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("contender while unlink is in flight = %v, want BUSY", err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("detached spool disappeared before unlink: %v", err)
		}
		finish()
		if _, err := contender.Begin(t.Context(), caller, req); err != nil {
			t.Fatalf("contender after unlink and credit: %v", err)
		}
	})

	t.Run("active owner protects spool from contender and crash-orphan sweeps only owned files", func(t *testing.T) {
		f := newStageServiceFixture(t)
		root := t.TempDir()
		limits := f.mgr.Limits()
		caller := f.caller()
		ib := stageTestInbound(t, "spool-owner-1", f.nextPort(), "v1", 1)
		req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)

		mgr1 := NewInboundStageManager(root, limits)
		t.Cleanup(mgr1.Close)
		b1, err := mgr1.Begin(t.Context(), caller, req)
		if err != nil || b1.Handle == "" {
			t.Fatalf("mgr1 Begin = (%+v, %v)", b1, err)
		}
		activeFile := filepath.Join(root, "stage-"+b1.Handle+".bin")

		// Contending manager sharing the same spool root must fail with BUSY without deleting activeFile.
		mgr2 := NewInboundStageManager(root, limits)
		t.Cleanup(mgr2.Close)
		if _, err := mgr2.Begin(t.Context(), caller, req); !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("contender Begin while mgr1 owns lock = %v, want ErrInboundStageBusy", err)
		}
		if _, err := os.Stat(activeFile); err != nil {
			t.Fatalf("contender deleted active manager's spool file: %v", err)
		}

		// Simulate crash residue (strictly named stage file + unrelated file) and owner release.
		orphanFile := filepath.Join(root, "stage-"+strings.Repeat("f", 32)+".bin")
		keepFile := filepath.Join(root, "keep-unrelated.txt")
		if err := os.WriteFile(orphanFile, []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := mgr1.Abort(caller, b1.Handle); err != nil {
			t.Fatal(err)
		}
		mgr1.Close()

		// New owner sweeps only strictly named stage files and preserves unrelated files and .lock.
		b2, err := mgr2.Begin(t.Context(), caller, req)
		if err != nil || b2.Handle == "" {
			t.Fatalf("mgr2 Begin after mgr1 Close = (%+v, %v)", b2, err)
		}
		if _, err := os.Stat(orphanFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crash-orphan stage file survived sweep: %v", err)
		}
		for _, kept := range []string{keepFile, filepath.Join(root, inboundStageLockFile)} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("expected file missing after sweep: %s (%v)", kept, err)
			}
		}
		_ = mgr2.Abort(caller, b2.Handle)
	})

	t.Run("Begin paused after dir selection races safely with AbortAll and Close", func(t *testing.T) {
		f := newStageServiceFixture(t)
		root := t.TempDir()
		limits := f.mgr.Limits()
		caller := f.caller()
		ib := stageTestInbound(t, "spool-race-begin", f.nextPort(), "v1", 1)
		req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)

		mgr := NewInboundStageManager(root, limits)
		t.Cleanup(mgr.Close)
		paused := make(chan struct{})
		release := make(chan struct{})
		var pauseOnce sync.Once
		mgr.beforeBeginReserve = func() {
			pauseOnce.Do(func() {
				close(paused)
				<-release
			})
		}

		beginErr := make(chan error, 1)
		go func() {
			_, err := mgr.Begin(t.Context(), caller, req)
			beginErr <- err
		}()
		<-paused

		// AbortAll and Close while Begin holds spoolUsers must NOT drop the root OS lock early.
		mgr.AbortAll()
		mgr.Close()
		contender := NewInboundStageManager(root, limits)
		t.Cleanup(contender.Close)
		if _, err := contender.Begin(t.Context(), caller, req); !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("contender acquired lock while paused Begin still held spoolUsers: %v", err)
		}

		close(release)
		if err := <-beginErr; !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("paused Begin after AbortAll/Close = %v, want ErrInboundStageBusy", err)
		}
		if matches, _ := filepath.Glob(filepath.Join(root, "stage-*.bin")); len(matches) != 0 {
			t.Fatalf("aborted paused Begin left spool files: %v", matches)
		}
		// Once Begin exits, Close drains and releases the root lock cleanly.
		b2, err := contender.Begin(t.Context(), caller, req)
		if err != nil || b2.Handle == "" {
			t.Fatalf("contender Begin after paused Begin drained = (%+v, %v)", b2, err)
		}
		_ = contender.Abort(caller, b2.Handle)
	})

	t.Run("failed unlink retains reserved charge and lock until removal succeeds", func(t *testing.T) {
		f := newStageServiceFixture(t)
		root := t.TempDir()
		limits := f.mgr.Limits()
		caller := f.caller()
		ib := stageTestInbound(t, "spool-unlink-fail", f.nextPort(), "v1", 1)
		req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)

		mgr := NewInboundStageManager(root, limits)
		t.Cleanup(mgr.Close)
		b, err := mgr.Begin(t.Context(), caller, req)
		if err != nil {
			t.Fatal(err)
		}
		// Replace the spool file with a non-empty directory so os.Remove fails portably (even as root).
		spoolPath := filepath.Join(root, "stage-"+b.Handle+".bin")
		if err := os.Remove(spoolPath); err != nil {
			t.Fatal(err)
		}
		blocker := filepath.Join(spoolPath, "child")
		if err := os.MkdirAll(spoolPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := mgr.Abort(caller, b.Handle); err != nil {
			t.Fatal(err)
		}
		if active, reserved := mgr.ActiveCount(); active != 0 || reserved != req.TotalBytes {
			t.Fatalf("failed unlink lost reserved charge: active=%d reserved=%d want=%d", active, reserved, req.TotalBytes)
		}
		mgr.Close()
		contender := NewInboundStageManager(root, limits)
		t.Cleanup(contender.Close)
		if _, err := contender.Begin(t.Context(), caller, req); !errors.Is(err, ErrInboundStageBusy) {
			t.Fatalf("lock released while pending unlink remained: %v", err)
		}
		// Clear blocker: next AbortAll retries pending unlink, refunds charge, and drains Close lock.
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		mgr.AbortAll()
		if active, reserved := mgr.ActiveCount(); active != 0 || reserved != 0 {
			t.Fatalf("recovered unlink did not refund charge: active=%d reserved=%d", active, reserved)
		}
		b2, err := contender.Begin(t.Context(), caller, req)
		if err != nil || b2.Handle == "" {
			t.Fatalf("contender after unlink recovery = (%+v, %v)", b2, err)
		}
		_ = contender.Abort(caller, b2.Handle)
	})

	t.Run("simultaneous contenders race safely for root lock", func(t *testing.T) {
		f := newStageServiceFixture(t)
		root := t.TempDir()
		limits := f.mgr.Limits()
		caller := f.caller()
		ib := stageTestInbound(t, "spool-race-init", f.nextPort(), "v1", 1)
		req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD, 0, ib.Tag, ib, nil)

		const workers = 4
		mgrs := make([]*InboundStageManager, workers)
		for i := range workers {
			mgrs[i] = NewInboundStageManager(root, limits)
			t.Cleanup(mgrs[i].Close)
		}
		start := make(chan struct{})
		var winners atomic.Int32
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(m *InboundStageManager) {
				defer wg.Done()
				<-start
				resp, err := m.Begin(t.Context(), caller, req)
				if err == nil && resp != nil && resp.Handle != "" {
					winners.Add(1)
				} else if !errors.Is(err, ErrInboundStageBusy) {
					t.Errorf("unexpected contender error: %v", err)
				}
			}(mgrs[i])
		}
		close(start)
		wg.Wait()
		if winners.Load() != 1 {
			t.Fatalf("simultaneous root contenders winners = %d, want exactly 1", winners.Load())
		}
	})
}

func TestReconcileNodeStagedProtocolProof(t *testing.T) {
	const configLimit = 12 << 10
	largeSettings := `{"clients":[],"decryption":"none","note":"` + strings.Repeat("q", configLimit+4096) + `"}`

	writeProto := func(w http.ResponseWriter, status int, env *nodepb.Envelope) {
		raw, err := proto.Marshal(env)
		if err != nil {
			t.Fatalf("marshal proto envelope: %v", err)
		}
		w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
		w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps+","+wirecodec.CapInboundConfigStage)
		w.Header().Set(wirecodec.ConfigLimitHeader, strconv.Itoa(configLimit))
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}

	type fakeNodeState struct {
		mu             sync.Mutex
		catalog        []*nodepb.RemoteInboundOption
		beginCalls     int
		chunkCalls     int
		commitCalls    int
		ordinaryUpdate int
		lastBeginTag   string
		lastBeginID    int64
		payloadHash    string
		payloadTotal   int64
		appliedTag     string
	}

	startFakeNode := func(t *testing.T, catalog []*nodepb.RemoteInboundOption, appliedTag string) (*httptest.Server, *fakeNodeState) {
		t.Helper()
		st := &fakeNodeState{catalog: catalog, appliedTag: appliedTag}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Header.Get("Content-Encoding") == wirecodec.EncodingZstd {
				raw, err = wirecodec.Decompress(raw, wirecodec.MaxDecodedConfigBytes)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}
			switch {
			case r.URL.Path == "/panel/api/inbounds/catalog":
				st.mu.Lock()
				items := st.catalog
				st.mu.Unlock()
				writeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_InboundCatalog{InboundCatalog: &nodepb.RemoteInboundOptionList{Items: items}},
				})
			case strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/update/"):
				if len(raw) > configLimit {
					writeProto(w, http.StatusRequestEntityTooLarge, &nodepb.Envelope{
						Success: false,
						Code:    wirecodec.ConfigTooLargeCode,
						Msg:     "config envelope exceeds the size limit",
						Obj:     &nodepb.Envelope_ConfigTooLarge{ConfigTooLarge: &nodepb.ConfigTooLargeRejection{LimitBytes: configLimit}},
					})
					return
				}
				st.mu.Lock()
				st.ordinaryUpdate++
				tag := st.appliedTag
				st.mu.Unlock()
				writeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_Inbound{Inbound: &nodepb.Inbound{Id: 7, Tag: tag}},
				})
			case r.URL.Path == "/panel/api/inbounds/stage/begin":
				var req nodepb.InboundStageBeginRequest
				_ = proto.Unmarshal(raw, &req)
				st.mu.Lock()
				st.beginCalls++
				st.lastBeginTag = req.TargetTag
				st.lastBeginID = req.TargetId
				st.payloadHash = req.PayloadSha256
				st.payloadTotal = req.TotalBytes
				st.mu.Unlock()
				writeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj: &nodepb.Envelope_InboundStageBegin{InboundStageBegin: &nodepb.InboundStageBeginResponse{
						Handle:              strings.Repeat("b", 32),
						MaxTotalBytes:       wirecodec.StageMaxTotalBytes,
						MaxChunkBytes:       wirecodec.StageMaxChunkBytes,
						MaxChunks:           wirecodec.StageMaxChunks,
						MaxMemberships:      wirecodec.StageMaxMemberships,
						TtlSeconds:          wirecodec.StageTTLSeconds,
						ReceiverIncarnation: strings.Repeat("1", 32) + ":1",
						BaselineDigest:      strings.Repeat("2", 64),
					}},
				})
			case r.URL.Path == "/panel/api/inbounds/stage/chunk":
				var req nodepb.InboundStageChunkRequest
				_ = proto.Unmarshal(raw, &req)
				st.mu.Lock()
				st.chunkCalls++
				st.mu.Unlock()
				writeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj: &nodepb.Envelope_InboundStageChunk{InboundStageChunk: &nodepb.InboundStageChunkResponse{
						Handle:         req.Handle,
						AcceptedIndex:  req.Index,
						NextChunkIndex: req.Index + 1,
						ReceivedBytes:  req.Offset + int64(len(req.Data)),
					}},
				})
			case r.URL.Path == "/panel/api/inbounds/stage/commit":
				var req nodepb.InboundStageCommitRequest
				_ = proto.Unmarshal(raw, &req)
				st.mu.Lock()
				st.commitCalls++
				tag := st.appliedTag
				targetID := st.lastBeginID
				st.mu.Unlock()
				writeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj: &nodepb.Envelope_InboundStageCommit{InboundStageCommit: &nodepb.InboundStageCommitResponse{
						InboundId:      targetID,
						Tag:            tag,
						PayloadSha256:  req.PayloadSha256,
						Committed:      true,
						RuntimeOutcome: nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED,
					}},
				})
			default:
				writeProto(w, http.StatusOK, &nodepb.Envelope{Success: true})
			}
		}))
		t.Cleanup(srv.Close)
		return srv, st
	}

	seedNodeAndInbound := func(t *testing.T, srv *httptest.Server, tag string, protoVal model.Protocol, settings string, deliveredFP, originGUID string) (*model.Node, *model.Inbound) {
		t.Helper()
		setupConflictDB(t)
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil {
			t.Fatal(err)
		}
		node := &model.Node{
			Name: "proto-proof-node", Guid: "node-guid-proof", Scheme: "http",
			Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "tok",
			Enable: true, AllowPrivateAddress: true, Status: "online",
			InboundSyncMode: "selected", InboundTags: []string{tag}, InboundsAdoptedAt: 1,
		}
		if err := database.GetDB().Create(node).Error; err != nil {
			t.Fatal(err)
		}
		ib := &model.Inbound{
			UserId: 1, NodeID: &node.Id, Tag: tag, Remark: "desired", Enable: true,
			Listen: "127.0.0.1", Port: 24443, Protocol: protoVal,
			Settings: settings, StreamSettings: `{"network":"tcp","security":"none"}`,
			Sniffing: `{"enabled":false}`, NodeDeliveredFp: deliveredFP, OriginNodeGuid: originGUID,
		}
		if err := database.GetDB().Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		if deliveredFP != "" {
			if err := setInboundDeliveredFingerprintTx(database.GetDB(), ib.Id, node.Id, deliveredFP); err != nil {
				t.Fatal(err)
			}
			ib.NodeDeliveredFp = deliveredFP
		}
		return node, ib
	}

	ineligible := []struct {
		name         string
		buildCatalog func(nodeID int) []*nodepb.RemoteInboundOption
	}{
		{
			name: "non-vless-remote-catalog",
			buildCatalog: func(int) []*nodepb.RemoteInboundOption {
				return []*nodepb.RemoteInboundOption{{Id: 7, Tag: "edge", Protocol: "vmess", Port: 24443, Listen: "127.0.0.1"}}
			},
		},
		{
			name: "blank-unknown-remote-protocol",
			buildCatalog: func(int) []*nodepb.RemoteInboundOption {
				return []*nodepb.RemoteInboundOption{{Id: 7, Tag: "edge", Protocol: "", Port: 24443, Listen: "127.0.0.1"}}
			},
		},
		{
			name: "ambiguous-prefixed-and-bare-remote-tags",
			buildCatalog: func(nodeID int) []*nodepb.RemoteInboundOption {
				return []*nodepb.RemoteInboundOption{
					{Id: 7, Tag: "edge", Protocol: "vless", Port: 24443, Listen: "127.0.0.1"},
					{Id: 8, Tag: fmt.Sprintf("n%d-edge", nodeID), Protocol: "vmess", Port: 24444, Listen: "127.0.0.1"},
				}
			},
		},
	}

	for _, tc := range ineligible {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := startFakeNode(t, nil, "edge")
			node, ib := seedNodeAndInbound(t, srv, "edge", model.VLESS, largeSettings, "prior-delivered-fp", "")
			st.mu.Lock()
			st.catalog = tc.buildCatalog(node.Id)
			st.mu.Unlock()
			rt := webruntime.NewRemote(node, nil, func() bool { return true })

			err := (&InboundService{}).ReconcileNode(t.Context(), rt, node)
			var tooLarge *webruntime.InboundConfigTooLargeError
			if !errors.As(err, &tooLarge) {
				t.Fatalf("ReconcileNode err = %v, want InboundConfigTooLargeError", err)
			}
			if errors.Is(err, webruntime.ErrInboundStageDisabled) {
				t.Fatalf("ineligible reconcile wrapped as ErrInboundStageDisabled: %v", err)
			}
			if st.beginCalls != 0 || st.commitCalls != 0 || st.ordinaryUpdate != 0 {
				t.Fatalf("unexpected RPC counts: begin=%d commit=%d ordinary=%d", st.beginCalls, st.commitCalls, st.ordinaryUpdate)
			}
			var reloaded model.Inbound
			if err := database.GetDB().First(&reloaded, ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			if reloaded.NodeDeliveredFp != "prior-delivered-fp" {
				t.Fatalf("NodeDeliveredFp mutated to %q, want prior-delivered-fp", reloaded.NodeDeliveredFp)
			}
		})
	}

	t.Run("small-cross-protocol-stays-ordinary", func(t *testing.T) {
		srv, st := startFakeNode(t, []*nodepb.RemoteInboundOption{{Id: 7, Tag: "edge", Protocol: "vmess", Port: 24443, Listen: "127.0.0.1"}}, "edge")
		node, ib := seedNodeAndInbound(t, srv, "edge", model.VLESS, `{"clients":[],"decryption":"none"}`, "prior-delivered-fp", "")
		rt := webruntime.NewRemote(node, nil, func() bool { return true })

		if err := (&InboundService{}).ReconcileNode(t.Context(), rt, node); err != nil {
			t.Fatalf("small cross-protocol ReconcileNode: %v", err)
		}
		if st.ordinaryUpdate != 1 || st.beginCalls != 0 {
			t.Fatalf("small cross-protocol counts: ordinary=%d begin=%d", st.ordinaryUpdate, st.beginCalls)
		}
		var reloaded model.Inbound
		if err := database.GetDB().First(&reloaded, ib.Id).Error; err != nil {
			t.Fatal(err)
		}
		if reloaded.NodeDeliveredFp == "prior-delivered-fp" || reloaded.NodeDeliveredFp == "" {
			t.Fatalf("NodeDeliveredFp did not advance on ordinary update: %q", reloaded.NodeDeliveredFp)
		}
	})

	t.Run("proven-vless-alias-stages-and-persists-delivered-fp", func(t *testing.T) {
		srv, st := startFakeNode(t, []*nodepb.RemoteInboundOption{{Id: 7, Tag: "node-side-alias", Protocol: "vless", Port: 24443, Listen: "127.0.0.1"}}, "edge")
		node, ib := seedNodeAndInbound(t, srv, "edge", model.VLESS, largeSettings, "prior-delivered-fp", "node-guid-proof")
		rt := webruntime.NewRemote(node, nil, func() bool { return true })

		if err := (&InboundService{}).ReconcileNode(t.Context(), rt, node); err != nil {
			t.Fatalf("proven VLESS alias ReconcileNode: %v", err)
		}
		if st.beginCalls != 1 || st.commitCalls != 1 || st.ordinaryUpdate != 0 {
			t.Fatalf("alias stage counts: begin=%d commit=%d ordinary=%d", st.beginCalls, st.commitCalls, st.ordinaryUpdate)
		}
		if st.lastBeginID != 7 || st.lastBeginTag != "node-side-alias" {
			t.Fatalf("alias stage target = (%d, %q), want (7, node-side-alias)", st.lastBeginID, st.lastBeginTag)
		}
		var reloaded model.Inbound
		if err := database.GetDB().First(&reloaded, ib.Id).Error; err != nil {
			t.Fatal(err)
		}
		if reloaded.NodeDeliveredFp == "prior-delivered-fp" || reloaded.NodeDeliveredFp == "" {
			t.Fatalf("NodeDeliveredFp did not advance after staged alias commit: %q", reloaded.NodeDeliveredFp)
		}
	})
}

func TestStageUpdateInteractingWithFirstUseTrafficAndAccounting(t *testing.T) {
	t.Run("first-use activation during staged upload rejects stale commit without overwriting winner", func(t *testing.T) {
		f := newStageServiceFixture(t)
		caller := f.caller()
		port := f.nextPort()
		clientsRaw, err := json.Marshal(map[string]any{
			"clients": []map[string]any{{
				"id":         "0b6d5c2e-7c1a-4f4e-9d3b-000000000001",
				"email":      "firstuse@stage.test",
				"enable":     true,
				"flow":       "xtls-rprx-vision",
				"expiryTime": int64(-3_600_000),
			}},
			"decryption": "none",
		})
		if err != nil {
			t.Fatal(err)
		}
		seed := f.addInbound(&model.Inbound{
			UserId: 1, Tag: "stage-firstuse", Remark: "v1", Enable: true, Port: port, Protocol: model.VLESS,
			Listen: "127.0.0.1", Settings: string(clientsRaw), StreamSettings: `{"network":"tcp","security":"none"}`,
			Sniffing: `{"enabled":false}`,
		})
		updated := &model.Inbound{
			Id: seed.Id, UserId: 1, Tag: seed.Tag, Remark: "v2-stale-master", Enable: true, Port: port, Protocol: model.VLESS,
			Listen: "127.0.0.1", Settings: string(clientsRaw), StreamSettings: `{"network":"tcp","security":"none"}`,
			Sniffing: `{"enabled":false}`,
		}
		handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

		// Trigger first-use activation (#7804) on the node while staged upload is in flight.
		if err := database.GetDB().Transaction(func(tx *gorm.DB) error {
			return (&InboundService{}).addClientTraffic(tx, []*xray.ClientTraffic{{
				Email: "firstuse@stage.test", Up: 512, Down: 1024, Enable: true,
			}})
		}); err != nil {
			t.Fatalf("addClientTraffic first-use: %v", err)
		}
		var activated xray.ClientTraffic
		if err := database.GetDB().Where("email = ?", "firstuse@stage.test").First(&activated).Error; err != nil {
			t.Fatal(err)
		}
		if activated.ExpiryTime <= 0 {
			t.Fatalf("first-use did not activate positive deadline: %d", activated.ExpiryTime)
		}

		// Stale staged commit must reject without overwriting the winning positive deadline or traffic.
		if _, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}, f.apply); !errors.Is(err, ErrInboundStageStale) {
			t.Fatalf("Commit after first-use activation = %v, want ErrInboundStageStale", err)
		}
		var afterTraffic xray.ClientTraffic
		if err := database.GetDB().Where("email = ?", "firstuse@stage.test").First(&afterTraffic).Error; err != nil {
			t.Fatal(err)
		}
		if afterTraffic.ExpiryTime != activated.ExpiryTime || afterTraffic.Up != 512 || afterTraffic.Down != 1024 {
			t.Fatalf("winning deadline or traffic overwritten: got=%+v wantExpiry=%d", afterTraffic, activated.ExpiryTime)
		}
		var afterIb model.Inbound
		if err := database.GetDB().First(&afterIb, seed.Id).Error; err != nil {
			t.Fatal(err)
		}
		if afterIb.Remark != "v1" || !strings.Contains(afterIb.Settings, strconv.FormatInt(activated.ExpiryTime, 10)) {
			t.Fatalf("inbound state corrupted after stale rejection: remark=%q settings=%s", afterIb.Remark, afterIb.Settings)
		}
		if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
			t.Fatalf("stale commit leaked stage state: active=%d reserved=%d", active, reserved)
		}
	})

	t.Run("pure accounting traffic during staged upload preserves accumulated usage", func(t *testing.T) {
		f := newStageServiceFixture(t)
		caller := f.caller()
		port := f.nextPort()
		seed := f.addInbound(stageTestInbound(t, "stage-acct", port, "v1", 2))
		email := "stage-acct-c1@stage.test"
		updated := stageTestInbound(t, seed.Tag, port, "v2", 2)
		updated.Id = seed.Id
		handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)

		if err := database.GetDB().Transaction(func(tx *gorm.DB) error {
			return (&InboundService{}).addClientTraffic(tx, []*xray.ClientTraffic{{
				Email: email, Up: 4096, Down: 8192, Enable: true,
			}})
		}); err != nil {
			t.Fatalf("addClientTraffic accounting: %v", err)
		}

		resp, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
		}, f.apply)
		if err != nil || !resp.Committed {
			t.Fatalf("Commit with concurrent accounting = (%+v, %v)", resp, err)
		}
		var afterTraffic xray.ClientTraffic
		if err := database.GetDB().Where("email = ?", email).First(&afterTraffic).Error; err != nil {
			t.Fatal(err)
		}
		if afterTraffic.Up != 4096 || afterTraffic.Down != 8192 {
			t.Fatalf("accumulated traffic lost on staged commit: up=%d down=%d", afterTraffic.Up, afterTraffic.Down)
		}
	})
}

func TestPauseDatabaseWorkAbortsActiveStageAndPreventsLatePublication(t *testing.T) {
	f := newStageServiceFixture(t)
	prevMgr := defaultInboundStageManager
	defaultInboundStageManager = f.mgr
	t.Cleanup(func() { defaultInboundStageManager = prevMgr })

	caller := f.caller()
	port := f.nextPort()
	seed := f.addInbound(stageTestInbound(t, "stage-restore", port, "before", 1))
	updated := stageTestInbound(t, seed.Tag, port, "after-restore", 1)
	updated.Id = seed.Id

	// 1. Active mid-upload stage is aborted immediately by pauseDatabaseWork with spool cleanup.
	handle, manifest := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	spoolFile := filepath.Join(f.mgr.SpoolDir(), "stage-"+handle+".bin")
	if _, err := os.Stat(spoolFile); err != nil {
		t.Fatalf("expected active spool file: %v", err)
	}
	drainCtx, cancelDrain := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelDrain()
	if err := pauseDatabaseWork(drainCtx); err != nil {
		t.Fatalf("pauseDatabaseWork: %v", err)
	}
	t.Cleanup(resumeDatabaseWork)

	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("pauseDatabaseWork left active stage: active=%d reserved=%d", active, reserved)
	}
	if _, err := os.Stat(spoolFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pauseDatabaseWork left spool file behind: %v", err)
	}
	if _, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
		Handle: handle, PayloadSha256: manifest.sum, TotalBytes: int64(len(manifest.raw)),
	}, f.apply); !errors.Is(err, ErrInboundStageBusy) {
		t.Fatalf("Commit during paused DB work = %v, want ErrInboundStageBusy", err)
	}
	resumeDatabaseWork()

	// 2. Admitted write in flight: pauseDatabaseWork waits for drain; canceled write leaves no late receipt or mutation.
	handle2, manifest2 := f.beginStage(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	commitErr := make(chan error, 1)
	go func() {
		_, err := f.mgr.Commit(t.Context(), caller, &nodepb.InboundStageCommitRequest{
			Handle: handle2, PayloadSha256: manifest2.sum, TotalBytes: int64(len(manifest2.raw)),
		}, func(ctx context.Context, _ nodepb.InboundStageOperation, _ *model.Inbound, precond func(tx *gorm.DB) error) (*model.Inbound, InboundApplyOutcome, error) {
			end, ok := BeginDatabaseWork()
			if !ok {
				return nil, InboundApplyOutcome{}, ErrDatabaseRestoring
			}
			defer end()
			if err := database.GetDB().Transaction(precond); err != nil {
				return nil, InboundApplyOutcome{}, err
			}
			close(entered)
			<-release
			return nil, InboundApplyOutcome{}, context.Canceled
		})
		commitErr <- err
	}()
	<-entered

	drained := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		drained <- pauseDatabaseWork(ctx)
	}()
	waitForMaintenanceTest(t, func() bool { return databaseRestoring() })
	select {
	case err := <-drained:
		t.Fatalf("pauseDatabaseWork returned before admitted write exited: %v", err)
	default:
	}
	close(release)
	if err := <-drained; err != nil {
		t.Fatalf("pauseDatabaseWork after admitted write exit: %v", err)
	}
	if err := <-commitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled admitted write err = %v, want context.Canceled", err)
	}
	if active, reserved := f.mgr.ActiveCount(); active != 0 || reserved != 0 {
		t.Fatalf("leaked reservation after canceled admitted write: active=%d reserved=%d", active, reserved)
	}
	var persisted model.Inbound
	if err := database.GetDB().First(&persisted, seed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Remark != "before" {
		t.Fatalf("late publication mutated inbound remark to %q", persisted.Remark)
	}
	resumeDatabaseWork()

	// 3. Orphan spool file left before restart is swept cleanly when a fresh manager opens the spool root.
	orphanPath := filepath.Join(f.mgr.SpoolDir(), "stage-"+strings.Repeat("f", 32)+".bin")
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.mgr.Close()
	restarted := NewInboundStageManager(f.mgr.SpoolDir(), f.mgr.Limits())
	t.Cleanup(restarted.Close)
	req, _ := f.beginStageRequest(t, caller, nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, seed.Id, seed.Tag, updated, nil)
	b, err := restarted.Begin(t.Context(), caller, req)
	if err != nil {
		t.Fatalf("restarted Begin: %v", err)
	}
	if _, err := os.Stat(orphanPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan spool file survived restart sweep: %v", err)
	}
	_ = restarted.Abort(caller, b.Handle)
}
