package outbound

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
)

const (
	// Four times a reported ~16 KiB stall point, while keeping a five-minute
	// check to 18 MiB/day per route. This is a sample, not a throughput test.
	transferSize      = 64 << 10
	transferURL       = "https://speed.cloudflare.com/__down?bytes="
	TransferBatchSize = httpProbeConcurrency
)

// ProbeTransfers runs one bounded batch on the master's selected proxies.
// An absent result means the local tester was unavailable, not a path failure.
// The caller supplies only the chosen proxies and their dialer dependencies.
func ProbeTransfers(ctx context.Context, tags []string, outbounds []any, dns json_util.RawMessage) map[string]bool {
	if len(tags) == 0 || len(tags) > TransferBatchSize || ctx.Err() != nil || !httpTestSemaphore.TryLock() {
		return nil
	}
	defer httpTestSemaphore.Unlock()
	outboundcompat.UpgradeAll(outbounds, outboundcompat.Upgrade)
	items := make([]*httpBatchItem, 0, len(tags))
	for _, tag := range tags {
		if tag == "" || !outboundsContainTag(outbounds, tag) {
			continue
		}
		items = append(items, &httpBatchItem{tag: tag, result: &TestOutboundResult{Tag: tag}})
	}
	if len(items) == 0 {
		return nil
	}
	// Unmatched traffic in a temporary core must never succeed via a default route.
	outbounds = append([]any{map[string]any{"protocol": "blackhole"}}, outbounds...)
	_, err := new(OutboundService).runProbeBatch(items, outbounds, probeDNS(dns), true, func(it *httpBatchItem, port int, auth *url.Userinfo) {
		proxy := &url.URL{Scheme: "socks5", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), User: auth}
		tr := &http.Transport{Proxy: http.ProxyURL(proxy), DisableCompression: true, DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		it.result.Success = checkTransfer(ctx, tr)
	})
	if err != nil || ctx.Err() != nil {
		return nil
	}
	results := make(map[string]bool, len(items))
	for _, it := range items {
		results[it.tag] = it.result.Success
	}
	return results
}

// A successful handshake, headers, or the first few KiB alone cannot pass.
func checkTransfer(ctx context.Context, transport http.RoundTripper) bool {
	client := http.Client{
		Transport:     transport,
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, transferURL+strconv.Itoa(transferSize), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	encoding := resp.Header.Get("Content-Encoding")
	if resp.StatusCode != http.StatusOK || (encoding != "" && encoding != "identity") ||
		(resp.ContentLength >= 0 && resp.ContentLength != transferSize) {
		return false
	}
	size, err := io.Copy(io.Discard, io.LimitReader(resp.Body, transferSize+1))
	return err == nil && size == transferSize
}
