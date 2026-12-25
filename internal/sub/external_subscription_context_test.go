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

type externalFetchOutcome struct {
	links []string
	err   error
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
	panelCh := make(chan externalFetchOutcome, 1)
	go func() {
		res := fetchSubscriptionLinksContext(panelCtx, rawURL)
		panelCh <- externalFetchOutcome{links: res.links, err: res.err}
	}()
	<-entered

	joined := make(chan struct{})
	publicCh := make(chan externalFetchOutcome, 1)
	go func() {
		links := expandEntryContext(&signalContext{Context: t.Context(), signalled: joined}, externalLinkEntry{
			Kind:  model.ExternalLinkKindSubscription,
			Value: rawURL,
		})
		var result externalFetchOutcome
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

	publicCh := make(chan externalFetchOutcome, 1)
	go func() {
		res := fetchSubscriptionLinksContext(t.Context(), rawURL)
		publicCh <- externalFetchOutcome{links: res.links, err: res.err}
	}()
	<-entered

	waiterCtx, cancelWaiter := context.WithCancel(t.Context())
	joined := make(chan struct{})
	waiterCh := make(chan externalFetchOutcome, 1)
	go func() {
		res := fetchSubscriptionLinksContext(&signalContext{Context: waiterCtx, signalled: joined}, rawURL)
		waiterCh <- externalFetchOutcome{links: res.links, err: res.err}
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

	firstCh := make(chan externalFetchOutcome, 1)
	go func() {
		res := fetchSubscriptionLinksContext(t.Context(), rawURL)
		firstCh <- externalFetchOutcome{links: res.links, err: res.err}
	}()
	<-entered
	joined := make(chan struct{})
	secondCh := make(chan externalFetchOutcome, 1)
	go func() {
		res := fetchSubscriptionLinksContext(&signalContext{Context: t.Context(), signalled: joined}, rawURL)
		secondCh <- externalFetchOutcome{links: res.links, err: res.err}
	}()
	<-joined
	releaseOnce.Do(func() { close(release) })
	for i, ch := range []chan externalFetchOutcome{firstCh, secondCh} {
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
	resetSubscriptionCache(t)
	const rawURL = "http://provider.example/all-canceled"
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var requests atomic.Int32
	withFakeSubscriptionHTTP(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		close(entered)
		<-release
		return fakeSubscriptionResponse(http.StatusOK, "vless://uuid@example.com:443#survives"), nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	canceledCh := make(chan externalFetchOutcome, 1)
	go func() {
		res := fetchSubscriptionLinksContext(ctx, rawURL)
		canceledCh <- externalFetchOutcome{links: res.links, err: res.err}
	}()
	<-entered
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
	live := fetchSubscriptionLinksContext(t.Context(), rawURL)
	if live.err != nil || len(live.links) != 1 || live.links[0] != "vless://uuid@example.com:443#survives" {
		t.Fatalf("fresh live fetch = (%v, %v), want completed provider link", live.links, live.err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}
	checkNoInflight(t, rawURL)
}
