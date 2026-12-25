package sub

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// External subscription fetching: a remote URL whose body is a share-link
// list. Fetches are cached briefly and bounded so a dead provider can't stall.

const (
	subscriptionCacheTTL      = 5 * time.Minute
	subscriptionFetchTimeout  = 6 * time.Second
	subscriptionStatusTimeout = time.Second
	subscriptionMaxBytes      = 2 << 20 // 2 MiB
	subscriptionMaxLinks      = 1000
	subscriptionCacheCapacity = 256
)

type resolvedProxyContextKey struct{}

func resolvedProxyFromContext(r *http.Request) (*url.URL, error) {
	if u, ok := r.Context().Value(resolvedProxyContextKey{}).(*url.URL); ok && u != nil {
		return u, nil
	}
	return nil, errors.New("proxied transport invoked without a resolved proxy URL")
}

// ssrfAwareProxyTransport evaluates the host proxy per hop so an unproxied redirect
// from a proxied host still dials through the SSRF-guarded direct transport.
type ssrfAwareProxyTransport struct {
	direct  *http.Transport
	proxied *http.Transport
}

func (t *ssrfAwareProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxyURL, err := subscriptionProxy(req)
	if err != nil {
		return nil, err
	}
	if proxyURL != nil {
		req = req.WithContext(context.WithValue(req.Context(), resolvedProxyContextKey{}, proxyURL))
		return t.proxied.RoundTrip(req)
	}
	return t.direct.RoundTrip(req)
}

func (t *ssrfAwareProxyTransport) CloseIdleConnections() {
	t.direct.CloseIdleConnections()
	t.proxied.CloseIdleConnections()
}

// subscriptionProxy is the host's proxy setting: the proxy is the operator's and does the
// dialling, so a proxied hop goes through it while direct hops stay SSRF-guarded.
var subscriptionProxy = http.ProxyFromEnvironment

// The provider picks every redirect target, so each hop is resolved, checked and dialed by
// the SSRF guard unless the host's proxy covers that hop; headers are bounded like the body.
var subscriptionHTTPClient = &http.Client{
	Timeout: subscriptionFetchTimeout,
	Transport: &ssrfAwareProxyTransport{
		direct: &http.Transport{
			DialContext:            netsafe.SSRFGuardedDialContext,
			TLSHandshakeTimeout:    5 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			IdleConnTimeout:        90 * time.Second,
		},
		proxied: &http.Transport{
			Proxy:                  resolvedProxyFromContext,
			TLSHandshakeTimeout:    5 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			IdleConnTimeout:        90 * time.Second,
		},
	},
}

// operatorChosePrivateHost reports a URL naming a private address itself: the operator picked
// it. A hostname does not count, since the provider controls what its DNS answers.
func operatorChosePrivateHost(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return ip != nil && netsafe.IsBlockedIP(ip)
}

type subscriptionCacheEntry struct {
	links     []string
	fetchedAt time.Time
}

type subscriptionFetch struct {
	done  chan struct{}
	links []string
	err   error
}

var subscriptionCache = struct {
	sync.Mutex
	m        map[string]subscriptionCacheEntry
	inflight map[string]*subscriptionFetch
}{
	m:        make(map[string]subscriptionCacheEntry),
	inflight: make(map[string]*subscriptionFetch),
}

type subscriptionFetchResult struct {
	links []string
	err   error
}

// fetchSubscriptionLinks returns the share links contained in a remote
// subscription URL, using a short-lived cache. On any failure it returns the
// last cached value (if present) or nil — never an error, so the rest of the
// client's subscription still renders.
func fetchSubscriptionLinks(rawURL string) subscriptionFetchResult {
	return fetchSubscriptionLinksContext(context.Background(), rawURL)
}

func fetchSubscriptionLinksContext(ctx context.Context, rawURL string) subscriptionFetchResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return subscriptionFetchResult{err: err}
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return subscriptionFetchResult{}
	}

	subscriptionCache.Lock()
	cached, ok := subscriptionCache.m[rawURL]
	if ok && time.Since(cached.fetchedAt) < subscriptionCacheTTL {
		subscriptionCache.Unlock()
		return subscriptionFetchResult{links: cached.links}
	}
	fetch, waiting := subscriptionCache.inflight[rawURL]
	if !waiting {
		fetch = &subscriptionFetch{done: make(chan struct{})}
		subscriptionCache.inflight[rawURL] = fetch
	}
	subscriptionCache.Unlock()

	if !waiting {
		common.GoRecover("external-subscription-fetch", func() {
			var links []string
			var err error
			defer func() {
				subscriptionCache.Lock()
				fetch.links = links
				fetch.err = err
				delete(subscriptionCache.inflight, rawURL)
				close(fetch.done)
				subscriptionCache.Unlock()
			}()
			fetchCtx, cancel := context.WithTimeout(context.Background(), subscriptionFetchTimeout)
			defer cancel()
			links, err = doFetchSubscriptionLinksContext(fetchCtx, rawURL)
			// Record the shared attempt before releasing the flight. Its status
			// belongs to the provider request, even after every caller has left.
			statusCtx, cancelStatus := context.WithTimeout(context.Background(), subscriptionStatusTimeout)
			defer cancelStatus()
			recordExternalSubscriptionFetchContext(statusCtx, rawURL, err)
			if err != nil {
				if ok {
					links = cached.links
				}
				return
			}
			subscriptionCache.Lock()
			subscriptionCache.m[rawURL] = subscriptionCacheEntry{links: links, fetchedAt: time.Now()}
			trimSubscriptionCacheLocked(rawURL)
			subscriptionCache.Unlock()
		})
	}

	select {
	case <-fetch.done:
		if err := ctx.Err(); err != nil {
			return subscriptionFetchResult{err: err}
		}
		return subscriptionFetchResult{links: fetch.links, err: fetch.err}
	case <-ctx.Done():
		return subscriptionFetchResult{err: ctx.Err()}
	}
}

func trimSubscriptionCacheLocked(keep string) {
	for len(subscriptionCache.m) > subscriptionCacheCapacity {
		var oldestURL string
		var oldest time.Time
		for rawURL, entry := range subscriptionCache.m {
			if rawURL == keep {
				continue
			}
			if oldestURL == "" || entry.fetchedAt.Before(oldest) {
				oldestURL = rawURL
				oldest = entry.fetchedAt
			}
		}
		if oldestURL == "" {
			return
		}
		delete(subscriptionCache.m, oldestURL)
	}
}

// recordExternalSubscriptionFetchContext stamps status on every row holding this URL.
// Row IDs churn on save, while the cache and fetch status use the URL as their key.
func recordExternalSubscriptionFetchContext(ctx context.Context, rawURL string, fetchErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	lastFetchError := ""
	if fetchErr != nil {
		lastFetchError = common.TruncateStatusText(service.WithoutRequestURL(fetchErr).Error())
	}
	if err := db.WithContext(ctx).
		Model(&model.ClientExternalLink{}).
		Where("kind = ? AND value = ?", model.ExternalLinkKindSubscription, rawURL).
		Updates(map[string]any{
			"last_fetch_at":    time.Now().UnixMilli(),
			"last_fetch_error": lastFetchError,
		}).Error; err != nil {
		logger.Warningf("sub: recording fetch status for an external subscription: %v", err)
	}
}

func doFetchSubscriptionLinks(rawURL string) ([]string, error) {
	return doFetchSubscriptionLinksContext(context.Background(), rawURL)
}

func doFetchSubscriptionLinksContext(ctx context.Context, rawURL string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, service.WithoutRequestURL(err)
	}
	// A provider on the operator's own network is fetched; the hops a public provider picks by
	// redirecting stay held to public addresses.
	req = req.WithContext(netsafe.ContextWithAllowPrivate(req.Context(), operatorChosePrivateHost(req.URL)))
	// Some providers gate the link body on a known client User-Agent.
	req.Header.Set("User-Agent", externalSubUserAgentContext(ctx))
	// A 3x-ui donor with an HWID limit answers 404 when the header is empty (#6559).
	hwid, err := service.ExternalSubscriptionHwidContext(ctx)
	if err != nil {
		return nil, err
	}
	if hwid != "" {
		req.Header.Set("X-HWID", hwid)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := subscriptionHTTPClient.Do(req)
	if err != nil {
		return nil, service.WithoutRequestURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errBadStatus
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, subscriptionMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > subscriptionMaxBytes {
		return nil, errSubscriptionBodyTooLarge
	}
	links := decodeSubscriptionBody(body)
	if len(links) > subscriptionMaxLinks {
		logger.Warningf("sub: an external subscription lists %d share links; serving the first %d", len(links), subscriptionMaxLinks)
		links = links[:subscriptionMaxLinks]
	}
	return links, nil
}

var (
	errBadStatus                = &subError{"non-2xx subscription response"}
	errSubscriptionBodyTooLarge = &subError{"subscription response body exceeds size limit"}
)

// externalSubUserAgent returns the panel setting for external subscription
// fetches, or the historical client UA when it is unset or the DB is unreachable.
func externalSubUserAgent() string {
	if database.GetDB() == nil {
		return service.DefaultExternalSubUserAgent
	}
	ua, err := (&service.SettingService{}).GetExternalSubUserAgent()
	if err != nil {
		return service.DefaultExternalSubUserAgent
	}
	return ua
}

func externalSubUserAgentContext(ctx context.Context) string {
	if ctx == nil {
		return externalSubUserAgent()
	}
	if err := ctx.Err(); err != nil {
		return service.DefaultExternalSubUserAgent
	}
	if database.GetDB() == nil {
		return service.DefaultExternalSubUserAgent
	}
	ua, err := (&service.SettingService{}).GetExternalSubUserAgentWithContext(ctx)
	if err != nil {
		return service.DefaultExternalSubUserAgent
	}
	return ua
}

type subError struct{ msg string }

func (e *subError) Error() string { return e.msg }

// serverShareLinkSchemes are the server links a raw subscription carries on: what the link
// parser reads, what the panel itself writes, and common third-party server schemes.
var serverShareLinkSchemes = []string{
	"vmess", "vless", "trojan", "ss", "ssr", "hysteria", "hysteria2", "hy2", "tuic", "wireguard", "wg",
	"vpn", "masque", "socks", "socks5", "anytls", "juicity", "naive+https", "tg",
}

// decodeSubscriptionBody handles the common base64-encoded newline list as well as a
// plain-text body, keeping only server share links: app deeplinks and plain URLs would
// reach the subscriber's app as directives the operator never chose.
func decodeSubscriptionBody(body []byte) []string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return nil
	}
	if decoded, ok := tryDecodeBase64Body(text); ok {
		text = strings.TrimSpace(decoded)
	}
	lines := strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' })
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		scheme, _, found := strings.Cut(ln, "://")
		if found && slices.ContainsFunc(serverShareLinkSchemes, func(s string) bool { return strings.EqualFold(s, scheme) }) {
			out = append(out, ln)
		}
	}
	return out
}

func tryDecodeBase64Body(s string) (string, bool) {
	clean := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\n', '\r', '\t':
			return -1
		}
		return r
	}, s)
	if b, err := base64.StdEncoding.DecodeString(padBase64Sub(clean)); err == nil {
		return string(b), true
	}
	if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(clean, "=")); err == nil {
		return string(b), true
	}
	return "", false
}
