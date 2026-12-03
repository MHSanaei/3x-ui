package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type recordingBatchRuntime struct {
	mu              sync.Mutex
	addUserCalls    int
	removeUserCalls int
	batchAddCalls   int
	batchRmCalls    int
	addedEmails     []string
	removedEmails   []string
	addReplaceFlags []bool
}

func (r *recordingBatchRuntime) Name() string { return "rec-local" }
func (r *recordingBatchRuntime) AddInbound(context.Context, *model.Inbound) error {
	return nil
}

func (r *recordingBatchRuntime) DelInbound(context.Context, *model.Inbound) error {
	return nil
}

func (r *recordingBatchRuntime) UpdateInbound(context.Context, *model.Inbound, *model.Inbound) error {
	return nil
}

func (r *recordingBatchRuntime) UpdateUser(context.Context, *model.Inbound, string, model.Client) (runtime.ClientApplyResult, error) {
	return runtime.ClientApplyResult{}, nil
}

func (r *recordingBatchRuntime) DeleteUser(context.Context, *model.Inbound, string) (runtime.ClientApplyResult, error) {
	return runtime.ClientApplyResult{}, nil
}

func (r *recordingBatchRuntime) AddClient(context.Context, *model.Inbound, model.Client) (runtime.ClientApplyResult, error) {
	return runtime.ClientApplyResult{}, nil
}

func (r *recordingBatchRuntime) DeleteClient(context.Context, string) (runtime.ClientApplyResult, error) {
	return runtime.ClientApplyResult{}, nil
}
func (r *recordingBatchRuntime) RestartXray(context.Context) error { return nil }
func (r *recordingBatchRuntime) ResetClientTraffic(context.Context, *model.Inbound, string) error {
	return nil
}

func (r *recordingBatchRuntime) ResetInboundTraffic(context.Context, *model.Inbound) error {
	return nil
}
func (r *recordingBatchRuntime) ResetAllTraffics(context.Context) error { return nil }

func (r *recordingBatchRuntime) AddUser(_ context.Context, _ *model.Inbound, user map[string]any) error {
	r.mu.Lock()
	r.addUserCalls++
	if em, _ := user["email"].(string); em != "" {
		r.addedEmails = append(r.addedEmails, em)
	}
	r.mu.Unlock()
	return nil
}

func (r *recordingBatchRuntime) RemoveUser(_ context.Context, _ *model.Inbound, email string) error {
	r.mu.Lock()
	r.removeUserCalls++
	r.removedEmails = append(r.removedEmails, email)
	r.mu.Unlock()
	return nil
}

func (r *recordingBatchRuntime) AddUsers(_ context.Context, _ *model.Inbound, ops []runtime.UserAddOp) []error {
	r.mu.Lock()
	r.batchAddCalls++
	for _, op := range ops {
		r.addReplaceFlags = append(r.addReplaceFlags, op.Replace)
		if em, _ := op.User["email"].(string); em != "" {
			r.addedEmails = append(r.addedEmails, em)
		}
	}
	r.mu.Unlock()
	return make([]error, len(ops))
}

func (r *recordingBatchRuntime) RemoveUsers(_ context.Context, _ *model.Inbound, emails []string) []error {
	r.mu.Lock()
	r.batchRmCalls++
	r.removedEmails = append(r.removedEmails, emails...)
	r.mu.Unlock()
	return make([]error, len(emails))
}

func (r *recordingBatchRuntime) resetCounts() {
	r.mu.Lock()
	r.addUserCalls = 0
	r.removeUserCalls = 0
	r.batchAddCalls = 0
	r.batchRmCalls = 0
	r.addedEmails = nil
	r.removedEmails = nil
	r.addReplaceFlags = nil
	r.mu.Unlock()
}

type blockedBatchAddRuntime struct {
	recordingBatchRuntime
	inboundID int
	started   chan struct{}
	release   chan struct{}
	order     []string
}

func (r *blockedBatchAddRuntime) record(inboundID int, operation string) {
	if inboundID == r.inboundID {
		r.mu.Lock()
		r.order = append(r.order, operation)
		r.mu.Unlock()
	}
}

func (r *blockedBatchAddRuntime) AddUsers(ctx context.Context, inbound *model.Inbound, ops []runtime.UserAddOp) []error {
	if inbound.Id == r.inboundID {
		close(r.started)
		<-r.release
	}
	r.record(inbound.Id, "add")
	return r.recordingBatchRuntime.AddUsers(ctx, inbound, ops)
}

func (r *blockedBatchAddRuntime) RemoveUser(ctx context.Context, inbound *model.Inbound, email string) error {
	r.record(inbound.Id, "remove")
	return r.recordingBatchRuntime.RemoveUser(ctx, inbound, email)
}

func (r *blockedBatchAddRuntime) RemoveUsers(ctx context.Context, inbound *model.Inbound, emails []string) []error {
	r.record(inbound.Id, "remove")
	return r.recordingBatchRuntime.RemoveUsers(ctx, inbound, emails)
}

func TestLocalBatchCreateOrdersRuntimeBeforeDelete(t *testing.T) {
	for _, operation := range []string{"single", "bulk"} {
		t.Run(operation, func(t *testing.T) {
			setupBulkDB(t)
			startSerializedWriter(t)

			first := mkInbound(t, 34901, model.VLESS, `{"decryption":"none","clients":[]}`)
			second := mkInbound(t, 34902, model.VLESS, `{"decryption":"none","clients":[]}`)
			rt := &blockedBatchAddRuntime{inboundID: first.Id, started: make(chan struct{}), release: make(chan struct{})}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(rt)
			release := sync.OnceFunc(func() { close(rt.release) })
			defer release()
			svc := &ClientService{}
			inboundSvc := &InboundService{}
			payload := ClientCreatePayload{
				Client:     model.Client{Email: "ordered@example.com", Enable: true},
				InboundIds: []int{second.Id, first.Id},
			}
			created := make(chan error, 1)
			go func() {
				if operation == "bulk" {
					res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{payload})
					if err == nil && res.Created != 1 {
						err = fmt.Errorf("BulkCreate: %+v", res)
					}
					created <- err
					return
				}
				_, err := svc.Create(inboundSvc, &payload)
				created <- err
			}()
			select {
			case <-rt.started:
			case err := <-created:
				t.Fatalf("create returned before runtime add: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("runtime add did not start")
			}

			// The commit is visible, but a delete must still wait for runtime delivery.
			rec := lookupClientRecord(t, payload.Client.Email)
			inboundMutationLocksMu.Lock()
			lock := inboundMutationLocks[first.Id]
			inboundMutationLocksMu.Unlock()
			if lock.TryLock() {
				lock.Unlock()
				t.Error("inbound lock released while the committed runtime add was still blocked")
			}
			deleted := make(chan error, 1)
			deleteStarted := make(chan struct{})
			go func() {
				close(deleteStarted)
				if operation == "bulk" {
					res, _, err := svc.BulkDelete(inboundSvc, []string{payload.Client.Email}, false)
					if err == nil && res.Deleted != 1 {
						err = fmt.Errorf("BulkDelete: %+v", res)
					}
					deleted <- err
					return
				}
				_, err := svc.Delete(inboundSvc, rec.Id, false)
				deleted <- err
			}()
			<-deleteStarted
			release()
			for _, result := range []<-chan error{created, deleted} {
				select {
				case err := <-result:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("mutations did not finish")
				}
			}
			if !slices.Equal(rt.order, []string{"add", "remove"}) {
				t.Fatalf("runtime order = %v, want [add remove]", rt.order)
			}
			if _, present := settingsClient(t, first.Id, payload.Client.Email); present {
				t.Fatal("deleted client still in inbound settings")
			}
		})
	}
}

func TestLocalBulkEnableRechecksFrozenClientIdentity(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	inbound := mkInbound(t, 34901, model.VLESS, `{"decryption":"none","clients":[]}`)
	const email = "frozen-enable@example.com"
	if _, err := svc.CreateOne(inboundSvc, inbound.Id, model.Client{Email: email, Group: "staff"}); err != nil {
		t.Fatal(err)
	}
	scope, err := ResolveGroupBulkScope(t.Context(), "staff", "")
	if err != nil {
		t.Fatal(err)
	}
	scope.committedAdjustments = map[string]bool{email: true}
	before := lookupClientRecord(t, email)

	planned, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var operation sync.WaitGroup
	defer func() {
		resume()
		operation.Wait()
	}()
	const callback = "test:frozen_enable_link_read"
	queries := database.GetDB().Callback().Query()
	var pause sync.Once
	if err := queries.After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]model.ClientInbound); ok {
			pause.Do(func() {
				close(planned)
				<-release
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queries.Remove(callback) })
	var result BulkSetEnableResult
	var enableErr error
	operation.Go(func() {
		result, _, enableErr = svc.bulkSetEnable(inboundSvc, []string{email}, scope, true)
	})
	select {
	case <-planned:
	case <-time.After(10 * time.Second):
		t.Fatal("bulk enable did not read its planned links")
	}

	// Replace the selected identity while leaving the same email in inbound settings.
	after := before
	after.Id++
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := tx.Where("client_id = ?", before.Id).Delete(&model.ClientInbound{}).Error; err != nil {
			return err
		}
		if err := tx.Delete(&before).Error; err != nil {
			return err
		}
		if err := tx.Create(&after).Error; err != nil {
			return err
		}
		return tx.Create(&model.ClientInbound{ClientId: after.Id, InboundId: inbound.Id}).Error
	}); err != nil {
		t.Fatal(err)
	}
	resume()
	operation.Wait()
	if enableErr != nil || result.Changed != 0 || !slices.Equal(result.Skipped, []BulkSetEnableReport{{Email: email, Reason: errGroupSelectionStale.Error()}}) {
		t.Fatalf("bulk enable of replaced client = %+v, %v", result, enableErr)
	}
	if c, ok := settingsClient(t, inbound.Id, email); !ok || c.Enable {
		t.Fatalf("replacement client settings = %+v, found = %v", c, ok)
	}
}

func TestBulkCreateConcurrentEmailAndSubIDRace(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	ib1 := mkInbound(t, 34101, model.VLESS, `{"decryption":"none","clients":[]}`)
	ib2 := mkInbound(t, 34102, model.VLESS, `{"decryption":"none","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	// Case 1: Concurrent case-insensitive email race must produce exactly one winner.
	var winners atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	variants := []string{"RaceUser@example.com", "raceuser@example.com", "RACEUSER@EXAMPLE.COM"}
	for i, em := range variants {
		wg.Add(1)
		go func(idx int, email string) {
			defer wg.Done()
			<-start
			res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
				Client:     model.Client{Email: email, SubID: fmt.Sprintf("sub-race-%d", idx), Enable: true},
				InboundIds: []int{ib1.Id},
			}})
			if err == nil {
				winners.Add(int32(res.Created))
			}
		}(i, em)
	}
	close(start)
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("case-insensitive race winners = %d, want 1", got)
	}

	// Case 2: Concurrent subId collision across disjoint inbounds must produce exactly one winner.
	var subWinners atomic.Int32
	start2 := make(chan struct{})
	for i, ibID := range []int{ib1.Id, ib2.Id} {
		wg.Add(1)
		go func(idx, targetIB int) {
			defer wg.Done()
			<-start2
			res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
				Client:     model.Client{Email: fmt.Sprintf("sub-racer-%d@example.com", idx), SubID: "shared-raced-subid", Enable: true},
				InboundIds: []int{targetIB},
			}})
			if err == nil {
				subWinners.Add(int32(res.Created))
			}
		}(i, ibID)
	}
	close(start2)
	wg.Wait()
	if got := subWinners.Load(); got != 1 {
		t.Fatalf("disjoint-inbound subId race winners = %d, want 1", got)
	}

	// Case 3: Hijack attempt (existing email, different subId) must fail only itself, preserving innocent sibling.
	res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{
		{
			Client:     model.Client{Email: "raceuser@example.com", SubID: "hijack-subid", Enable: true},
			InboundIds: []int{ib2.Id},
		},
		{
			Client:     model.Client{Email: "innocent@example.com", SubID: "innocent-subid", Enable: true},
			InboundIds: []int{ib2.Id},
		},
	})
	if err != nil {
		t.Fatalf("BulkCreate mixed batch: %v", err)
	}
	if res.Created != 1 || len(res.Skipped) != 1 || res.Skipped[0].Email != "raceuser@example.com" {
		t.Fatalf("unexpected mixed batch result: %+v", res)
	}
	if rec := lookupClientRecord(t, "innocent@example.com"); rec.Id == 0 {
		t.Fatal("innocent sibling client was not persisted")
	}
}

func TestBulkCreateErrorIsolationAndNegativeTotalGB(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	ib := mkInbound(t, 34201, model.VLESS, `{"decryption":"none","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{
		{
			Client:     model.Client{Email: "neg@example.com", SubID: "sub-neg", Enable: true, TotalGB: -1024},
			InboundIds: []int{ib.Id},
		},
		{
			Client:     model.Client{Email: "missing-ib@example.com", SubID: "sub-miss", Enable: true},
			InboundIds: []int{ib.Id, 999999},
		},
		{
			Client:     model.Client{Email: "healthy@example.com", SubID: "sub-ok", Enable: true},
			InboundIds: []int{ib.Id},
		},
	})
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	if res.Created != 1 || len(res.Skipped) != 2 {
		t.Fatalf("result = %+v, want Created=1 Skipped=2", res)
	}
	if _, ok := settingsClient(t, ib.Id, "missing-ib@example.com"); ok {
		t.Fatal("failed client partially landed in healthy inbound")
	}
	if _, ok := settingsClient(t, ib.Id, "healthy@example.com"); !ok {
		t.Fatal("healthy sibling missing from inbound")
	}
}

func TestAttachAndBulkAttachPropagateMintedCredentials(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	vlessIb := mkInbound(t, 34301, model.VLESS, `{"decryption":"none","clients":[]}`)
	trojan1 := mkInbound(t, 34302, model.Trojan, `{"clients":[]}`)
	trojan2 := mkInbound(t, 34303, model.Trojan, `{"clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	// Seed two VLESS-only clients with empty passwords.
	for _, em := range []string{"att-one@example.com", "att-bulk@example.com"} {
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: em, Enable: true},
			InboundIds: []int{vlessIb.Id},
		}); err != nil {
			t.Fatalf("seed %s: %v", em, err)
		}
	}

	rec1 := lookupClientRecord(t, "att-one@example.com")
	if _, err := svc.Attach(inboundSvc, rec1.Id, []int{trojan1.Id, trojan2.Id}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	c1a, ok1a := settingsClient(t, trojan1.Id, "att-one@example.com")
	c1b, ok1b := settingsClient(t, trojan2.Id, "att-one@example.com")
	if !ok1a || !ok1b || c1a.Password == "" || c1a.Password != c1b.Password {
		t.Fatalf("Attach minted mismatched passwords across trojan inbounds: %q vs %q", c1a.Password, c1b.Password)
	}

	res, _, err := svc.BulkAttach(inboundSvc, []string{"att-bulk@example.com"}, []int{trojan1.Id, trojan2.Id})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("BulkAttach: res=%+v err=%v", res, err)
	}
	c2a, ok2a := settingsClient(t, trojan1.Id, "att-bulk@example.com")
	c2b, ok2b := settingsClient(t, trojan2.Id, "att-bulk@example.com")
	if !ok2a || !ok2b || c2a.Password == "" || c2a.Password != c2b.Password {
		t.Fatalf("BulkAttach minted mismatched passwords across trojan inbounds: %q vs %q", c2a.Password, c2b.Password)
	}
}

func TestAttachAndBulkAttachSkipXrayAddForDepletedClient(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	recRt := &recordingBatchRuntime{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(recRt)

	ib1 := mkInbound(t, 34401, model.VLESS, `{"decryption":"none","clients":[]}`)
	ib2 := mkInbound(t, 34402, model.VLESS, `{"decryption":"none","clients":[]}`)
	ib3 := mkInbound(t, 34403, model.VLESS, `{"decryption":"none","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "depleted@example.com", Enable: true, TotalGB: 1000},
		InboundIds: []int{ib1.Id},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Simulate quota depletion on client_traffics while settings still hold enable=true.
	db := database.GetDB()
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "depleted@example.com").
		Updates(map[string]any{"enable": false, "up": 600, "down": 500}).Error; err != nil {
		t.Fatalf("mark depleted: %v", err)
	}
	recRt.resetCounts()

	rec := lookupClientRecord(t, "depleted@example.com")
	if _, err := svc.Attach(inboundSvc, rec.Id, []int{ib2.Id}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, _, err := svc.BulkAttach(inboundSvc, []string{"depleted@example.com"}, []int{ib3.Id}); err != nil {
		t.Fatalf("BulkAttach: %v", err)
	}
	if len(recRt.addedEmails) != 0 {
		t.Fatalf("depleted client was added to live Xray during Attach/BulkAttach: %v", recRt.addedEmails)
	}
	var tr xray.ClientTraffic
	if err := db.Where("email = ?", "depleted@example.com").First(&tr).Error; err != nil {
		t.Fatalf("load traffic: %v", err)
	}
	if tr.Enable {
		t.Fatal("Attach/BulkAttach re-enabled depleted client_traffics row")
	}
}

func TestUpdateMetadataOnlySkipsXrayReload(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	recRt := &recordingBatchRuntime{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(recRt)

	ib1 := mkInbound(t, 34501, model.VLESS, `{"decryption":"none","clients":[]}`)
	ib2 := mkInbound(t, 34502, model.VLESS, `{"decryption":"none","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "meta@example.com", Enable: true, TotalGB: 10 << 30},
		InboundIds: []int{ib1.Id, ib2.Id},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	rec := lookupClientRecord(t, "meta@example.com")
	recRt.resetCounts()

	// Metadata-only edit (TotalGB + Comment) must skip RemoveUser/AddUser on active client.
	edited := *rec.ToClient()
	edited.TotalGB = 20 << 30
	edited.Comment = "renewed"
	if nr, err := svc.Update(inboundSvc, rec.Id, edited, rec.LimitHwid); err != nil || nr {
		t.Fatalf("metadata Update = (%v, %v), want (false, nil)", nr, err)
	}
	if recRt.addUserCalls != 0 || recRt.removeUserCalls != 0 || recRt.batchAddCalls != 0 {
		t.Fatalf("metadata-only edit triggered Xray RPCs: add=%d remove=%d batchAdd=%d",
			recRt.addUserCalls, recRt.removeUserCalls, recRt.batchAddCalls)
	}

	// Runtime-visible edit (UUID rotation) MUST trigger RemoveUser + AddUser on both inbounds.
	edited.ID = "99999999-1111-4111-8111-111111111111"
	if _, err := svc.Update(inboundSvc, rec.Id, edited, rec.LimitHwid); err != nil {
		t.Fatalf("credential Update: %v", err)
	}
	if recRt.removeUserCalls != 2 || recRt.addUserCalls != 2 {
		t.Fatalf("UUID edit RPCs: remove=%d add=%d, want 2 and 2", recRt.removeUserCalls, recRt.addUserCalls)
	}

	// Depleted client (client_traffics.enable=false, settings.enable=true) MUST re-add to Xray on quota edit.
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "meta@example.com").
		Update("enable", false).Error; err != nil {
		t.Fatalf("mark traffic disabled: %v", err)
	}
	recRt.resetCounts()
	edited.TotalGB = 30 << 30
	if _, err := svc.Update(inboundSvc, rec.Id, edited, rec.LimitHwid); err != nil {
		t.Fatalf("depleted quota Update: %v", err)
	}
	if recRt.addUserCalls != 2 {
		t.Fatalf("depleted client re-add calls = %d, want 2 across both inbounds", recRt.addUserCalls)
	}
}

func TestBulkResetTrafficWithRestartOnlyWhenNeeded(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	recRt := &recordingBatchRuntime{}
	mgr := useTestRuntimeManager(t)
	mgr.SetLocalRuntimeOverride(recRt)

	ib := mkInbound(t, 34601, model.VLESS, `{"decryption":"none","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "active-reset@example.com", Enable: true, TotalGB: 1000},
		InboundIds: []int{ib.Id},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "active-reset@example.com").
		Updates(map[string]any{"up": 200, "down": 300}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	affected, needRestart, err := svc.BulkResetTrafficWithRestart(inboundSvc, []string{"active-reset@example.com"})
	if err != nil {
		t.Fatalf("BulkResetTrafficWithRestart: %v", err)
	}
	if affected != 1 || needRestart {
		t.Fatalf("active reset = (affected=%d, needRestart=%v), want (1, false)", affected, needRestart)
	}

	// Depleted client with unavailable runtime must report needRestart=true.
	if _, _, err := svc.BulkSetEnable(inboundSvc, []string{"active-reset@example.com"}, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "active-reset@example.com").
		Updates(map[string]any{"up": 600, "down": 500, "enable": false}).Error; err != nil {
		t.Fatalf("seed depleted: %v", err)
	}
	mgr.SetLocalRuntimeOverride(nil)
	affected, needRestart, err = svc.BulkResetTrafficWithRestart(inboundSvc, []string{"active-reset@example.com"})
	if err != nil {
		t.Fatalf("BulkResetTrafficWithRestart depleted: %v", err)
	}
	if affected != 1 || !needRestart {
		t.Fatalf("depleted reset without runtime = (affected=%d, needRestart=%v), want (1, true)", affected, needRestart)
	}
}

func TestBulkDeleteAndDetachHonorRestartOnDisable(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	recRt := &recordingBatchRuntime{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(recRt)
	if err := (&SettingService{}).SetRestartXrayOnClientDisable(true); err != nil {
		t.Fatalf("SetRestartXrayOnClientDisable: %v", err)
	}

	ib1 := mkInbound(t, 34701, model.VLESS, `{"decryption":"none","clients":[]}`)
	ib2 := mkInbound(t, 34702, model.VLESS, `{"decryption":"none","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	for _, em := range []string{"drop-det@example.com", "drop-del@example.com"} {
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: em, Enable: true},
			InboundIds: []int{ib1.Id, ib2.Id},
		}); err != nil {
			t.Fatalf("Create %s: %v", em, err)
		}
	}

	_, nrDetach, err := svc.BulkDetach(inboundSvc, []string{"drop-det@example.com"}, []int{ib1.Id})
	if err != nil || !nrDetach {
		t.Fatalf("BulkDetach with restartXrayOnClientDisable = (nr=%v, err=%v), want (true, nil)", nrDetach, err)
	}

	_, nrDelete, err := svc.BulkDelete(inboundSvc, []string{"drop-del@example.com"}, false)
	if err != nil || !nrDelete {
		t.Fatalf("BulkDelete with restartXrayOnClientDisable = (nr=%v, err=%v), want (true, nil)", nrDelete, err)
	}
}

func TestBulkSetEnableUsesBatchRuntimeAndReplaceFlag(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	recRt := &recordingBatchRuntime{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(recRt)

	ib := mkInbound(t, 34801, model.Shadowsocks, `{"method":"chacha20-ietf-poly1305","clients":[]}`)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	emails := []string{"ben-1@example.com", "ben-2@example.com", "ben-3@example.com"}
	payloads := make([]ClientCreatePayload, len(emails))
	for i, em := range emails {
		payloads[i] = ClientCreatePayload{
			Client:     model.Client{Email: em, Enable: true},
			InboundIds: []int{ib.Id},
		}
	}
	if _, _, err := svc.BulkCreate(inboundSvc, payloads); err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	// BulkCreate must keep Replace=true so legacy Shadowsocks pre-removes any stale live user.
	if recRt.batchAddCalls != 1 || len(recRt.addReplaceFlags) != 3 {
		t.Fatalf("BulkCreate batchAddCalls=%d flags=%v, want 1 and 3", recRt.batchAddCalls, recRt.addReplaceFlags)
	}
	for i, repl := range recRt.addReplaceFlags {
		if !repl {
			t.Fatalf("BulkCreate op %d used Replace=false, want true", i)
		}
	}

	recRt.resetCounts()
	resDis, _, err := svc.BulkSetEnable(inboundSvc, emails, false)
	if err != nil || resDis.Changed != 3 {
		t.Fatalf("BulkSetEnable(false) = (%+v, %v)", resDis, err)
	}
	if recRt.batchRmCalls != 1 || len(recRt.removedEmails) != 3 {
		t.Fatalf("BulkSetEnable(false) batchRmCalls=%d removed=%v", recRt.batchRmCalls, recRt.removedEmails)
	}

	recRt.resetCounts()
	resEn, _, err := svc.BulkSetEnable(inboundSvc, emails, true)
	if err != nil || resEn.Changed != 3 {
		t.Fatalf("BulkSetEnable(true) = (%+v, %v)", resEn, err)
	}
	// Re-enabling must keep Replace=true so legacy Shadowsocks stays idempotent.
	if recRt.batchAddCalls != 1 || len(recRt.addReplaceFlags) != 3 {
		t.Fatalf("BulkSetEnable(true) batchAddCalls=%d flags=%v", recRt.batchAddCalls, recRt.addReplaceFlags)
	}
	for i, repl := range recRt.addReplaceFlags {
		if !repl {
			t.Fatalf("BulkSetEnable(true) op %d used Replace=false, want true", i)
		}
	}
	for _, em := range emails {
		if c, ok := settingsClient(t, ib.Id, em); !ok || !c.Enable {
			t.Fatalf("client %s not re-enabled in settings", em)
		}
		if !strings.EqualFold(lookupClientRecord(t, em).Email, em) {
			t.Fatalf("client record %s missing", em)
		}
	}
}

type legacySSUserEntry struct {
	email    string
	password string
}

// statefulLegacySSHandler models Xray's legacy Shadowsocks validator: AddUser
// appends without rejecting duplicate emails, and RemoveUser drops only one entry.
type statefulLegacySSHandler struct {
	command.UnimplementedHandlerServiceServer
	mu    sync.Mutex
	users map[string][]legacySSUserEntry
}

func (h *statefulLegacySSHandler) seed(tag, email, password string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.users == nil {
		h.users = make(map[string][]legacySSUserEntry)
	}
	h.users[tag] = append(h.users[tag], legacySSUserEntry{email: email, password: password})
}

func (h *statefulLegacySSHandler) passwordsFor(tag, email string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, u := range h.users[tag] {
		if u.email == email {
			out = append(out, u.password)
		}
	}
	return out
}

func (h *statefulLegacySSHandler) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	inst, err := req.Operation.GetInstance()
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.users == nil {
		h.users = make(map[string][]legacySSUserEntry)
	}
	switch op := inst.(type) {
	case *command.AddUserOperation:
		accInst, err := op.User.Account.GetInstance()
		if err != nil {
			return nil, err
		}
		acc, ok := accInst.(*shadowsocks.Account)
		if !ok {
			return &command.AlterInboundResponse{}, nil
		}
		h.users[req.Tag] = append(h.users[req.Tag], legacySSUserEntry{
			email:    op.User.Email,
			password: acc.Password,
		})
	case *command.RemoveUserOperation:
		list := h.users[req.Tag]
		for i, u := range list {
			if u.email == op.Email {
				h.users[req.Tag] = append(list[:i], list[i+1:]...)
				break
			}
		}
	}
	return &command.AlterInboundResponse{}, nil
}

func startStatefulLegacySSCore(t *testing.T, handler *statefulLegacySSHandler) int {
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

// Verifies that pruning an orphaned legacy Shadowsocks settings entry during
// Create, Attach, BulkAttach, BulkCreate, or AddInboundClient (or in an earlier
// cleanup pass) still pre-removes the stale live Xray registration so the old
// credential cannot coexist or survive a later delete.
func TestLegacyShadowsocksOrphanCleanupPreservesPreRemove(t *testing.T) {
	const (
		orphanEmail = "ss-orphan@example.com"
		oldPass     = "old-orphan-password"
		newPass     = "new-fresh-password"
	)

	cases := []struct {
		name string
		run  func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound)
	}{
		{
			name: "Create_same_window_orphan",
			run: func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound) {
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: orphanEmail, Password: newPass, Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("Create: %v", err)
				}
			},
		},
		{
			name: "Create_prior_window_orphan",
			run: func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound) {
				// First add prunes the orphan from settings while leaving it loaded in Xray.
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: "bystander@example.com", Password: "bystander-password", Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("bystander Create: %v", err)
				}
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: orphanEmail, Password: newPass, Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("re-Create orphan email: %v", err)
				}
			},
		},
		{
			name: "Attach",
			run: func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound) {
				// Prior add prunes the orphan from settings while leaving oldPass loaded in Xray.
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: "bystander-attach@example.com", Password: "bystander-password", Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("bystander Create: %v", err)
				}
				other := mkInbound(t, 34961, model.VLESS, `{"decryption":"none","clients":[]}`)
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: orphanEmail, Password: newPass, Enable: true},
					InboundIds: []int{other.Id},
				}); err != nil {
					t.Fatalf("Create on other inbound: %v", err)
				}
				rec := lookupClientRecord(t, orphanEmail)
				if _, err := svc.Attach(inboundSvc, rec.Id, []int{ib.Id}); err != nil {
					t.Fatalf("Attach: %v", err)
				}
			},
		},
		{
			name: "BulkAttach",
			run: func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound) {
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: "bystander-bulkattach@example.com", Password: "bystander-password", Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("bystander Create: %v", err)
				}
				other := mkInbound(t, 34962, model.VLESS, `{"decryption":"none","clients":[]}`)
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: orphanEmail, Password: newPass, Enable: true},
					InboundIds: []int{other.Id},
				}); err != nil {
					t.Fatalf("Create on other inbound: %v", err)
				}
				res, _, err := svc.BulkAttach(inboundSvc, []string{orphanEmail}, []int{ib.Id})
				if err != nil || len(res.Attached) != 1 {
					t.Fatalf("BulkAttach = (%+v, %v), want 1 attached", res, err)
				}
			},
		},
		{
			name: "BulkCreate",
			run: func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound) {
				res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{
					{
						Client:     model.Client{Email: orphanEmail, Password: newPass, Enable: true},
						InboundIds: []int{ib.Id},
					},
				})
				if err != nil || res.Created != 1 {
					t.Fatalf("BulkCreate = (%+v, %v), want Created=1", res, err)
				}
			},
		},
		{
			name: "AddInboundClient",
			run: func(t *testing.T, svc *ClientService, inboundSvc *InboundService, ib *model.Inbound) {
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: "bystander-addib@example.com", Password: "bystander-password", Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatalf("bystander Create: %v", err)
				}
				rawClients, err := json.Marshal(map[string]any{
					"clients": []model.Client{{Email: orphanEmail, Password: newPass, Enable: true}},
				})
				if err != nil {
					t.Fatalf("marshal AddInboundClient payload: %v", err)
				}
				if _, err := svc.AddInboundClient(inboundSvc, &model.Inbound{Id: ib.Id, Settings: string(rawClients)}); err != nil {
					t.Fatalf("AddInboundClient: %v", err)
				}
			},
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			startSerializedWriter(t)

			handler := &statefulLegacySSHandler{}
			port := startStatefulLegacySSCore(t, handler)
			localRt := runtime.NewLocal(runtime.LocalDeps{APIPort: func() int { return port }})
			useTestRuntimeManager(t).SetLocalRuntimeOverride(localRt)

			// Seed a legacy Shadowsocks inbound with an orphaned settings entry whose
			// credential is still loaded in the running Xray core.
			seedSettings := fmt.Sprintf(
				`{"method":"chacha20-ietf-poly1305","clients":[{"email":%q,"password":%q,"method":"chacha20-ietf-poly1305","enable":true}]}`,
				orphanEmail, oldPass,
			)
			ib := mkInbound(t, 34950+idx, model.Shadowsocks, seedSettings)
			handler.seed(ib.Tag, orphanEmail, oldPass)

			svc, inboundSvc := &ClientService{}, &InboundService{}
			tc.run(t, svc, inboundSvc, ib)

			// Live Xray must hold ONLY the newly created credential (no stale duplicate).
			got := handler.passwordsFor(ib.Tag, orphanEmail)
			if !slices.Equal(got, []string{newPass}) {
				t.Fatalf("live Xray credentials for %s = %v, want [%q] (stale orphan leaked)", orphanEmail, got, newPass)
			}

			// A subsequent Delete must leave zero active credentials in Xray.
			rec := lookupClientRecord(t, orphanEmail)
			if _, err := svc.Delete(inboundSvc, rec.Id, false); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if remaining := handler.passwordsFor(ib.Tag, orphanEmail); len(remaining) != 0 {
				t.Fatalf("live Xray credentials left active after Delete: %v", remaining)
			}
		})
	}
}
