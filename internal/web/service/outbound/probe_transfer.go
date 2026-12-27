package outbound

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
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

// TransferResult exposes only a failure category and an optional HTTP status.
// An empty reason denotes a complete, verified transfer.
type TransferResult struct {
	Reason     string
	HTTPStatus int
}

var transferSemaphore sync.Mutex

// ProbeTransfers runs one scheduled batch independently of manual tests.
// Missing results mean the local tester could not measure the path.
func ProbeTransfers(ctx context.Context, tags []string, outbounds []any, dns json_util.RawMessage) map[string]TransferResult {
	if len(tags) == 0 || len(tags) > TransferBatchSize || ctx.Err() != nil || !transferSemaphore.TryLock() {
		return nil
	}
	defer transferSemaphore.Unlock()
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
		result := checkTransfer(ctx, tr)
		it.result.Success = result.Reason == ""
		it.result.Error, it.result.HTTPStatus = result.Reason, result.HTTPStatus
	})
	if ctx.Err() != nil {
		return nil
	}
	return transferResults(items, err)
}

func transferResults(items []*httpBatchItem, err error) map[string]TransferResult {
	if err != nil && !errors.Is(err, ErrTransferCoreExited) {
		return nil
	}
	results := make(map[string]TransferResult, len(items))
	for _, it := range items {
		// A local core exit may itself have interrupted unfinished requests.
		if err != nil && !it.result.Success {
			continue
		}
		results[it.tag] = TransferResult{Reason: it.result.Error, HTTPStatus: it.result.HTTPStatus}
	}
	return results
}

// A successful handshake, headers, or the first few KiB alone cannot pass.
func checkTransfer(ctx context.Context, transport http.RoundTripper) TransferResult {
	client := http.Client{
		Transport:     transport,
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, transferURL+strconv.Itoa(transferSize), nil)
	if err != nil {
		return TransferResult{Reason: "response"}
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return transferError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TransferResult{Reason: "http", HTTPStatus: resp.StatusCode}
	}
	encoding := resp.Header.Get("Content-Encoding")
	if (encoding != "" && !strings.EqualFold(encoding, "identity")) || resp.ContentLength > transferSize {
		return TransferResult{Reason: "response"}
	}
	if resp.ContentLength >= 0 && resp.ContentLength < transferSize {
		return TransferResult{Reason: "partial"}
	}
	size, err := io.Copy(io.Discard, io.LimitReader(resp.Body, transferSize+1))
	switch {
	case size == 0 && err != nil && !errors.Is(err, io.ErrUnexpectedEOF):
		return transferError(err)
	case size < transferSize:
		return TransferResult{Reason: "partial"}
	case size > transferSize || err != nil:
		return TransferResult{Reason: "response"}
	default:
		return TransferResult{}
	}
}

func transferError(err error) TransferResult {
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return TransferResult{Reason: "timeout"}
	}
	return TransferResult{Reason: "connection"}
}

// HasTransferEndpoint uses the same normalized address as the selected Xray proxy.
func HasTransferEndpoint(ob map[string]any) bool {
	outboundcompat.FlattenServer(ob)
	for _, addr := range extractOutboundEndpoints(ob) {
		host, rawPort, err := net.SplitHostPort(addr)
		port, parseErr := strconv.ParseUint(rawPort, 10, 16)
		if err == nil && parseErr == nil && port > 0 && strings.TrimSpace(host) != "" {
			return true
		}
	}
	return false
}
