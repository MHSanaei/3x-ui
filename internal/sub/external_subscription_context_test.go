package sub

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type fakeSubscriptionTransport func(*http.Request) (*http.Response, error)

func (f fakeSubscriptionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func withFakeSubscriptionHTTP(t *testing.T, fn func(*http.Request) (*http.Response, error)) {
	t.Helper()
	previous := subscriptionHTTPClient
	subscriptionHTTPClient = &http.Client{Timeout: subscriptionFetchTimeout, Transport: fakeSubscriptionTransport(fn)}
	t.Cleanup(func() { subscriptionHTTPClient = previous })
}

func fakeSubscriptionResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
		Request:    &http.Request{},
	}
}

func checkNoInflight(t *testing.T, rawURL string) {
	t.Helper()
	subscriptionCache.Lock()
	defer subscriptionCache.Unlock()
	if _, exists := subscriptionCache.inflight[rawURL]; exists {
		t.Fatalf("external subscription inflight entry for %q was not released", rawURL)
	}
}

func TestExternalFetchCanceledLeaderDoesNotFailLiveWaiter(t *testing.T) {
	resetSubscriptionCache(t)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	const rawURL = "http://provider.example/sub"
	if err := database.GetDB().Create(&model.ClientExternalLink{
		Kind:  model.ExternalLinkKindSubscription,
		Value: rawURL,
	}).Error; err != nil {
		t.Fatalf("seed external link: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var requests atomic.Int32
	withFakeSubscriptionHTTP(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		close(entered)
		<-release
		return fakeSubscriptionResponse(http.StatusOK, "vless://uuid@example.com:443#provider"), nil
	})

	panelCtx, cancelPanel := context.WithCancel(t.Context())
	panelCh := make(chan subscriptionFetchResult, 1)
	go func() {
		res := fetchSubscriptionLinksContext(panelCtx, rawURL)
		panelCh <- res
	}()
	<-entered

	joined := make(chan struct{})
	publicCh := make(chan subscriptionFetchResult, 1)
	go func() {
		links := expandEntryContext(&signalContext{Context: t.Context(), signalled: joined}, externalLinkEntry{
			Kind:  model.ExternalLinkKindSubscription,
			Value: rawURL,
		})
		var result subscriptionFetchResult
		if len(links) > 0 {
			result.links = []string{links[0].Link}
		}
		publicCh <- result
	}()
	<-joined
	cancelPanel()
	select {
	case got := <-panelCh:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled leader outcome = (%v, %v), want context.Canceled", got.links, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled leader did not return promptly")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case got := <-publicCh:
		if got.err != nil || len(got.links) != 1 || got.links[0] != "vless://uuid@example.com:443#provider" {
			t.Fatalf("live waiter outcome = (%v, %v), want provider link", got.links, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live waiter did not receive the completed fetch")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1 shared fetch", got)
	}
	checkNoInflight(t, rawURL)

	var row model.ClientExternalLink
	if err := database.GetDB().Where("value = ?", rawURL).First(&row).Error; err != nil {
		t.Fatalf("load external link: %v", err)
	}
	if row.LastFetchAt == 0 || row.LastFetchError != "" {
		t.Fatalf("status row = (lastFetchAt=%d, lastFetchError=%q), want successful single attempt", row.LastFetchAt, row.LastFetchError)
	}
}

func TestExternalFetchCanceledWaiterDoesNotAffectPublicLeader(t *testing.T) {
	resetSubscriptionCache(t)
	const rawURL = "http://provider.example/waiter"
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var requests atomic.Int32
	withFakeSubscriptionHTTP(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		close(entered)
		<-release
		return fakeSubscriptionResponse(http.StatusOK, "trojan://pw@example.com:443#provider"), nil
	})

	publicCh := make(chan subscriptionFetchResult, 1)
	go func() {
		res := fetchSubscriptionLinksContext(t.Context(), rawURL)
		publicCh <- res
	}()
	<-entered

	waiterCtx, cancelWaiter := context.WithCancel(t.Context())
	joined := make(chan struct{})
	waiterCh := make(chan subscriptionFetchResult, 1)
	go func() {
		res := fetchSubscriptionLinksContext(&signalContext{Context: waiterCtx, signalled: joined}, rawURL)
		waiterCh <- res
	}()
	<-joined
	cancelWaiter()
	select {
	case got := <-waiterCh:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled waiter outcome = (%v, %v), want context.Canceled", got.links, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return promptly")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case got := <-publicCh:
		if got.err != nil || len(got.links) != 1 || got.links[0] != "trojan://pw@example.com:443#provider" {
			t.Fatalf("public leader outcome = (%v, %v), want provider link", got.links, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("public leader did not complete")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}
	checkNoInflight(t, rawURL)
}

func TestExternalFetchCoalescesTwoLiveCallers(t *testing.T) {
	resetSubscriptionCache(t)
	const rawURL = "http://provider.example/coalesce"
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var requests atomic.Int32
	withFakeSubscriptionHTTP(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		close(entered)
		<-release
		return fakeSubscriptionResponse(http.StatusOK, "vless://uuid@example.com:443#coalesced"), nil
	})

	firstCh := make(chan subscriptionFetchResult, 1)
	go func() {
		res := fetchSubscriptionLinksContext(t.Context(), rawURL)
		firstCh <- res
	}()
	<-entered
	joined := make(chan struct{})
	secondCh := make(chan subscriptionFetchResult, 1)
	go func() {
		res := fetchSubscriptionLinksContext(&signalContext{Context: t.Context(), signalled: joined}, rawURL)
		secondCh <- res
	}()
	<-joined
	releaseOnce.Do(func() { close(release) })
	for i, ch := range []chan subscriptionFetchResult{firstCh, secondCh} {
		select {
		case got := <-ch:
			if got.err != nil || len(got.links) != 1 || got.links[0] != "vless://uuid@example.com:443#coalesced" {
				t.Fatalf("caller %d outcome = (%v, %v), want provider link", i, got.links, got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller %d did not finish", i)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}
	checkNoInflight(t, rawURL)
}

func TestExternalFetchProviderErrorUsesLastGoodAndRecordsError(t *testing.T) {
	resetSubscriptionCache(t)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	const rawURL = "http://provider.example/stale"
	if err := database.GetDB().Create(&model.ClientExternalLink{
		Kind:  model.ExternalLinkKindSubscription,
		Value: rawURL,
	}).Error; err != nil {
		t.Fatalf("seed external link: %v", err)
	}
	stale := []string{"vless://stale@example.com:443#stale"}
	subscriptionCache.Lock()
	subscriptionCache.m[rawURL] = subscriptionCacheEntry{
		links:     stale,
		fetchedAt: time.Now().Add(-subscriptionCacheTTL),
	}
	subscriptionCache.Unlock()
	var requests atomic.Int32
	withFakeSubscriptionHTTP(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return fakeSubscriptionResponse(http.StatusBadGateway, "bad gateway"), nil
	})
	expanded := expandEntryContext(t.Context(), externalLinkEntry{
		Kind:  model.ExternalLinkKindSubscription,
		Value: rawURL,
	})
	if len(expanded) != 1 || expanded[0].Link != stale[0] {
		t.Fatalf("last-good expanded links = %v, want %v", expanded, stale)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}
	checkNoInflight(t, rawURL)
	var row model.ClientExternalLink
	if err := database.GetDB().Where("value = ?", rawURL).First(&row).Error; err != nil {
		t.Fatalf("load external link: %v", err)
	}
	if row.LastFetchAt == 0 || !strings.Contains(row.LastFetchError, "non-2xx") {
		t.Fatalf("status row = (lastFetchAt=%d, lastFetchError=%q), want recorded provider error", row.LastFetchAt, row.LastFetchError)
	}
}

func TestExternalFetchAllCanceledReleasesInflight(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		testExternalFetchAllCanceledRecordsStatus(t, http.StatusOK)
	})
	t.Run("provider error with last good", func(t *testing.T) {
		testExternalFetchAllCanceledRecordsStatus(t, http.StatusBadGateway)
	})
}

func testExternalFetchAllCanceledRecordsStatus(t *testing.T, status int) {
	t.Helper()
	resetSubscriptionCache(t)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	const rawURL = "http://provider.example/all-canceled"
	const link = "vless://uuid@example.com:443#survives"
	db := database.GetDB()
	row := model.ClientExternalLink{Kind: model.ExternalLinkKindSubscription, Value: rawURL}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	if err := db.Callback().Update().After("gorm:update").Register("test:count-provider-status", func(tx *gorm.DB) {
		if tx.Statement.Table == "client_external_links" {
			writes.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK {
		subscriptionCache.Lock()
		subscriptionCache.m[rawURL] = subscriptionCacheEntry{
			links: []string{link}, fetchedAt: time.Now().Add(-subscriptionCacheTTL),
		}
		subscriptionCache.Unlock()
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var requests atomic.Int32
	withFakeSubscriptionHTTP(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		close(entered)
		<-release
		return fakeSubscriptionResponse(status, link), nil
	})
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		subscriptionCache.Lock()
		pending := subscriptionCache.inflight[rawURL]
		subscriptionCache.Unlock()
		if pending != nil {
			<-pending.done
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceledCh := make(chan subscriptionFetchResult, 1)
	go func() {
		res := fetchSubscriptionLinksContext(ctx, rawURL)
		canceledCh <- res
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("provider request never started")
	}
	subscriptionCache.Lock()
	fetch := subscriptionCache.inflight[rawURL]
	subscriptionCache.Unlock()
	cancel()
	select {
	case got := <-canceledCh:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled caller outcome = (%v, %v), want context.Canceled", got.links, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled caller did not return promptly")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-fetch.done:
	case <-time.After(2 * time.Second):
		t.Fatal("shared fetch never finished")
	}
	if len(fetch.links) != 1 || fetch.links[0] != link {
		t.Fatalf("shared result = %v, want %q", fetch.links, link)
	}
	if err := db.First(&row, row.Id).Error; err != nil {
		t.Fatal(err)
	}
	wantError := ""
	if status != http.StatusOK {
		wantError = errBadStatus.Error()
	}
	if row.LastFetchAt == 0 || row.LastFetchError != wantError || writes.Load() != 1 {
		t.Fatalf("fetch status = (%d, %q), writes = %d; want one attempt with error %q",
			row.LastFetchAt, row.LastFetchError, writes.Load(), wantError)
	}
	if status == http.StatusOK {
		live := fetchSubscriptionLinksContext(t.Context(), rawURL)
		if live.err != nil || len(live.links) != 1 || live.links[0] != link || writes.Load() != 1 {
			t.Fatalf("fresh cache hit = (%v, %v), writes = %d", live.links, live.err, writes.Load())
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}
	checkNoInflight(t, rawURL)
}

func TestExternalFetchDeadlineBoundsHwidLookup(t *testing.T) {
	resetSubscriptionCache(t)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	const rawURL = "http://provider.example/hwid"
	const hwidKey = "externalSubHwid"
	var queries, requests atomic.Int32
	if err := db.Callback().Query().Before("gorm:query").Register("test:block-external-hwid", func(tx *gorm.DB) {
		where, _ := tx.Statement.Clauses["WHERE"].Expression.(clause.Where)
		for _, predicate := range where.Exprs {
			expr, ok := predicate.(clause.Expr)
			if tx.Statement.Table == "settings" && ok && len(expr.Vars) == 1 && expr.Vars[0] == hwidKey && queries.Add(1) == 1 {
				select {
				case <-tx.Statement.Context.Done():
					tx.AddError(tx.Statement.Context.Err())
				case <-time.After(subscriptionFetchTimeout + time.Second):
					tx.AddError(errors.New("HWID lookup did not receive a deadline"))
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	withFakeSubscriptionHTTP(t, func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		if req.Header.Get("X-HWID") == "" {
			return nil, errors.New("missing X-HWID")
		}
		return fakeSubscriptionResponse(http.StatusOK, "vless://uuid@example.com:443#recovered"), nil
	})

	got := fetchSubscriptionLinksContext(t.Context(), rawURL)
	if !errors.Is(got.err, context.DeadlineExceeded) || queries.Load() != 1 || requests.Load() != 0 {
		t.Fatalf("timed-out fetch = %v, HWID reads = %d, HTTP calls = %d", got.err, queries.Load(), requests.Load())
	}
	checkNoInflight(t, rawURL)
	var identities int64
	if err := db.Model(&model.Setting{}).Where("key = ?", hwidKey).Count(&identities).Error; err != nil || identities != 0 {
		t.Fatalf("HWID rows after timeout = %d, err = %v", identities, err)
	}
	got = fetchSubscriptionLinksContext(t.Context(), rawURL)
	if got.err != nil || len(got.links) != 1 || requests.Load() != 1 {
		t.Fatalf("fresh fetch after HWID timeout = (%v, %v), HTTP calls = %d", got.links, got.err, requests.Load())
	}
}
