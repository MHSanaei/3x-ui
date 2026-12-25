package sub

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

type signalContext struct {
	context.Context
	once      sync.Once
	signalled chan struct{}
}

func (c *signalContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.signalled) })
	return c.Context.Done()
}

type settingsResult struct {
	settings string
	err      error
}

func TestInboundSettingsCacheLegacyWaiterRetriesCanceledLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newInboundSettingsCache(time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		entered := make(chan struct{})
		leader := make(chan error, 1)
		go func() {
			_, err := cache.settingsForContext(ctx, 1, func(ctx context.Context) (string, error) {
				close(entered)
				<-ctx.Done()
				return "", ctx.Err()
			})
			leader <- err
		}()
		<-entered

		loaded := 0
		waiter := make(chan settingsResult, 1)
		go func() {
			settings, err := cache.settingsFor(1, func() (string, error) {
				loaded++
				return `{"clients":[{"email":"a@e"}],"decryption":"none"}`, nil
			})
			waiter <- settingsResult{settings, err}
		}()
		synctest.Wait() // The legacy caller is waiting on the contextual flight.
		cancel()
		if err := <-leader; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader error = %v, want context.Canceled", err)
		}
		if got := <-waiter; got.err != nil || got.settings != `{"decryption":"none"}` || loaded != 1 {
			t.Fatalf("legacy result = %+v with %d replacement loads", got, loaded)
		}

		dbErr := errors.New("settings read failed")
		if _, err := cache.settingsFor(2, func() (string, error) { return "", dbErr }); !errors.Is(err, dbErr) {
			t.Fatalf("legacy DB error = %v, want %v", err, dbErr)
		}
	})
}

func TestInboundSettingsCacheContextLeaderCancelKeepsLiveWaiter(t *testing.T) {
	cache := newInboundSettingsCache(time.Minute)
	entered := make(chan struct{})
	var loads atomic.Int32
	load := func(ctx context.Context) (string, error) {
		if loads.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		}
		return `{"clients":[{"email":"a@e"}],"decryption":"none"}`, nil
	}
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderCh := make(chan settingsResult, 1)
	go func() {
		settings, err := cache.settingsForContext(leaderCtx, 1, load)
		leaderCh <- settingsResult{settings, err}
	}()
	<-entered

	joined := make(chan struct{})
	waiterCh := make(chan settingsResult, 1)
	go func() {
		settings, err := cache.settingsForContext(&signalContext{Context: t.Context(), signalled: joined}, 1, load)
		waiterCh <- settingsResult{settings, err}
	}()
	<-joined
	cancelLeader()

	select {
	case res := <-leaderCh:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("leader result = (%q, %v), want context.Canceled", res.settings, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled leader did not return")
	}
	select {
	case res := <-waiterCh:
		if res.err != nil || res.settings != `{"decryption":"none"}` {
			t.Fatalf("live waiter result = (%q, %v), want stripped settings", res.settings, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live waiter did not recover after leader cancellation")
	}
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads = %d, want 2 (canceled leader + one replacement)", got)
	}
}

func TestInboundSettingsCacheContextWaiterCancelKeepsLeader(t *testing.T) {
	for _, name := range []string{"contextual leader", "legacy leader"} {
		t.Run(name, func(t *testing.T) {
			testInboundSettingsCacheContextWaiterCancelKeepsLeader(t, name == "legacy leader")
		})
	}
}

func testInboundSettingsCacheContextWaiterCancelKeepsLeader(t *testing.T, legacy bool) {
	t.Helper()
	cache := newInboundSettingsCache(time.Minute)
	entered := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32
	load := func(ctx context.Context) (string, error) {
		loads.Add(1)
		close(entered)
		select {
		case <-release:
			return `{"decryption":"none"}`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	leaderCh := make(chan settingsResult, 1)
	go func() {
		loadSettings := func() (string, error) { return cache.settingsForContext(t.Context(), 2, load) }
		if legacy {
			loadSettings = func() (string, error) {
				return cache.settingsFor(2, func() (string, error) { return load(t.Context()) })
			}
		}
		settings, err := loadSettings()
		leaderCh <- settingsResult{settings, err}
	}()
	<-entered

	waiterCtx, cancelWaiter := context.WithCancel(t.Context())
	joined := make(chan struct{})
	waiterCh := make(chan settingsResult, 1)
	go func() {
		settings, err := cache.settingsForContext(&signalContext{Context: waiterCtx, signalled: joined}, 2, load)
		waiterCh <- settingsResult{settings, err}
	}()
	<-joined
	cancelWaiter()
	select {
	case res := <-waiterCh:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("waiter result = (%q, %v), want context.Canceled", res.settings, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return")
	}
	close(release)
	select {
	case res := <-leaderCh:
		if res.err != nil || res.settings != `{"decryption":"none"}` {
			t.Fatalf("leader result = (%q, %v), want success", res.settings, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish")
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads = %d, want 1", got)
	}
}

func TestInboundSettingsCacheContextCoalescesLiveWaiters(t *testing.T) {
	cache := newInboundSettingsCache(time.Minute)
	entered := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32
	load := func(ctx context.Context) (string, error) {
		loads.Add(1)
		close(entered)
		select {
		case <-release:
			return `{"decryption":"none"}`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	firstCh := make(chan settingsResult, 1)
	go func() {
		settings, err := cache.settingsForContext(t.Context(), 3, load)
		firstCh <- settingsResult{settings, err}
	}()
	<-entered
	joined := make(chan struct{})
	secondCh := make(chan settingsResult, 1)
	go func() {
		settings, err := cache.settingsForContext(&signalContext{Context: t.Context(), signalled: joined}, 3, load)
		secondCh <- settingsResult{settings, err}
	}()
	<-joined
	close(release)
	for i, ch := range []chan settingsResult{firstCh, secondCh} {
		select {
		case res := <-ch:
			if res.err != nil || res.settings != `{"decryption":"none"}` {
				t.Fatalf("caller %d result = (%q, %v), want success", i, res.settings, res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller %d did not finish", i)
		}
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("loads = %d, want 1", got)
	}
}

func TestInboundSettingsCacheContextPreservesRealErrorsAndPurgeFence(t *testing.T) {
	cache := newInboundSettingsCache(time.Minute)
	dbErr := errors.New("settings read failed")
	if _, err := cache.settingsForContext(t.Context(), 4, func(context.Context) (string, error) {
		return "", dbErr
	}); !errors.Is(err, dbErr) {
		t.Fatalf("real DB error = %v, want %v", err, dbErr)
	}

	var loads atomic.Int32
	load := func(context.Context) (string, error) {
		if loads.Add(1) == 1 {
			cache.purgeAll()
		}
		return `{"decryption":"none"}`, nil
	}
	if settings, err := cache.settingsForContext(t.Context(), 5, load); err != nil || settings != `{"decryption":"none"}` {
		t.Fatalf("first context read = (%q, %v)", settings, err)
	}
	if settings, err := cache.settingsForContext(t.Context(), 5, load); err != nil || settings != `{"decryption":"none"}` {
		t.Fatalf("second context read = (%q, %v)", settings, err)
	}
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads = %d, want 2: purged flight must not be published", got)
	}
}

func blockInboundSettingsQuery(t *testing.T, entered chan<- struct{}, release <-chan struct{}, once *sync.Once) {
	t.Helper()
	db := database.GetDB()
	name := fmt.Sprintf("test:block-inbound-settings-%d", time.Now().UnixNano())
	cb := func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "inbounds" || len(tx.Statement.Omits) > 0 {
			return
		}
		block := false
		once.Do(func() { block = true })
		if !block {
			return
		}
		close(entered)
		select {
		case <-release:
		case <-tx.Statement.Context.Done():
		}
	}
	if err := db.Callback().Query().Before("gorm:query").Register(name, cb); err != nil {
		t.Fatalf("register settings query block callback: %v", err)
	}
	if err := db.Callback().Row().Before("gorm:row").Register(name, cb); err != nil {
		t.Fatalf("register settings row block callback: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Query().Remove(name)
		_ = db.Callback().Row().Remove(name)
	})
}

func realRenderWithCachedSubs(t *testing.T, svc *SubService, ctx context.Context, strict bool) ([]string, error) {
	t.Helper()
	req, err := svc.ForRequestContext(ctx, "sub.example.test", strict)
	if err != nil {
		return nil, err
	}
	req.subscriptionBody = true
	links, _, _, _, err := req.getSubs("cache-real")
	return links, err
}

func TestSubServiceContextSettingsCacheLeaderCancelKeepsPublicRender(t *testing.T) {
	for _, name := range []string{"contextual render", "legacy page render"} {
		t.Run(name, func(t *testing.T) {
			testSubServiceSettingsCacheLeaderCancelKeepsPublicRender(t, name == "legacy page render")
		})
	}
}

func testSubServiceSettingsCacheLeaderCancelKeepsPublicRender(t *testing.T, legacy bool) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedSubInbound(t, "cache-real", "cache", 44301, 0, `{"network":"tcp","security":"none"}`)
	cached := NewSubService("")
	t.Cleanup(cached.enableSettingsCache())

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockInboundSettingsQuery(t, entered, release, &sync.Once{})

	panelCtx, cancelPanel := context.WithCancel(t.Context())
	defer cancelPanel()
	panelCh := make(chan error, 1)
	go func() {
		_, err := realRenderWithCachedSubs(t, cached, panelCtx, true)
		panelCh <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("panel render never entered the blocked settings load")
	}
	publicCh := make(chan settingsResult, 1)
	go func() {
		var links []string
		var err error
		if legacy {
			req := cached.ForRequest("sub.example.test")
			links, _, _, _, err = req.getSubs("cache-real")
		} else {
			links, err = realRenderWithCachedSubs(t, cached, t.Context(), false)
		}
		settings := ""
		if len(links) > 0 {
			settings = links[0]
		}
		publicCh <- settingsResult{settings, err}
	}()
	cancelPanel()
	select {
	case err := <-panelCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled panel render error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled panel render did not return")
	}
	select {
	case res := <-publicCh:
		if res.err != nil || res.settings == "" {
			t.Fatalf("live public render = (%q, %v), want a rendered link", res.settings, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("public render did not complete after panel cancellation")
	}
}

func TestSubServiceContextSettingsCachePublicLeaderSurvivesCanceledDownload(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedSubInbound(t, "cache-real", "cache", 44301, 0, `{"network":"tcp","security":"none"}`)
	cached := NewSubService("")
	t.Cleanup(cached.enableSettingsCache())

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	blockInboundSettingsQuery(t, entered, release, &sync.Once{})

	publicCh := make(chan settingsResult, 1)
	go func() {
		links, err := realRenderWithCachedSubs(t, cached, t.Context(), false)
		settings := ""
		if len(links) > 0 {
			settings = links[0]
		}
		publicCh <- settingsResult{settings, err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("public render never entered the blocked settings load")
	}

	panelCtx, cancelPanel := context.WithCancel(t.Context())
	defer cancelPanel()
	panelCh := make(chan error, 1)
	go func() {
		_, err := realRenderWithCachedSubs(t, cached, panelCtx, true)
		panelCh <- err
	}()
	cancelPanel()
	select {
	case err := <-panelCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled download error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled download did not return while public leader was blocked")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case res := <-publicCh:
		if res.err != nil || res.settings == "" {
			t.Fatalf("public leader render = (%q, %v), want success", res.settings, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("public leader did not finish after release")
	}
}
