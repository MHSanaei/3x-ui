package runtime

import (
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netproxy"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
)

// MasterClientCertProvider supplies the master client certificate this panel
// presents to nodes in mtls mode. It is injected by the web layer so the
// runtime package need not import service.
type MasterClientCertProvider func() (tls.Certificate, error)

var (
	masterClientCertMu sync.RWMutex
	masterClientCert   MasterClientCertProvider
	masterCertEpoch    atomic.Uint64
)

// SetMasterClientCertProvider installs the provider used to obtain the master
// client certificate for mtls nodes. Passing nil disables it.
func SetMasterClientCertProvider(p MasterClientCertProvider) {
	masterClientCertMu.Lock()
	defer masterClientCertMu.Unlock()
	masterClientCert = p
}

func getMasterClientCert() (tls.Certificate, error) {
	masterClientCertMu.RLock()
	p := masterClientCert
	masterClientCertMu.RUnlock()
	if p == nil {
		return tls.Certificate{}, common.NewError("mtls: master client certificate provider not configured")
	}
	return p()
}

// InvalidateMasterClientConnections advances the client-credential generation.
// Every cached mTLS transport observes the generation before its next request,
// replaces its TLS transport, and closes the old idle pool. Requests already
// in flight are not interrupted; no request that starts after invalidation can
// reuse a connection authenticated with the previous leaf.
func InvalidateMasterClientConnections() {
	masterCertEpoch.Add(1)
}

// ReloadMasterClientConnections validates that the currently configured
// provider can load the master credential, then invalidates every cached mTLS
// transport. Operators that rotate the credential outside the process (for
// example by restoring settings) can call this without restarting the panel.
func ReloadMasterClientConnections() error {
	if _, err := getMasterClientCert(); err != nil {
		return err
	}
	InvalidateMasterClientConnections()
	return nil
}

type idleClosingRoundTripper interface {
	http.RoundTripper
	CloseIdleConnections()
}

type credentialRotatingTransport struct {
	mu         sync.Mutex
	generation uint64
	current    idleClosingRoundTripper
	build      func() (idleClosingRoundTripper, error)
}

func buildStableCredentialTransport(build func() (idleClosingRoundTripper, error)) (idleClosingRoundTripper, uint64, error) {
	for {
		before := masterCertEpoch.Load()
		current, err := build()
		if err != nil {
			return nil, 0, err
		}
		after := masterCertEpoch.Load()
		if before == after {
			return current, after, nil
		}
		current.CloseIdleConnections()
	}
}

func newCredentialRotatingTransport(build func() (idleClosingRoundTripper, error)) (*credentialRotatingTransport, error) {
	current, generation, err := buildStableCredentialTransport(build)
	if err != nil {
		return nil, err
	}
	return &credentialRotatingTransport{
		generation: generation,
		current:    current,
		build:      build,
	}, nil
}

func (t *credentialRotatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	if masterCertEpoch.Load() != t.generation {
		next, generation, err := buildStableCredentialTransport(t.build)
		if err != nil {
			t.mu.Unlock()
			return nil, err
		}
		previous := t.current
		t.current = next
		t.generation = generation
		previous.CloseIdleConnections()
	}
	current := t.current
	t.mu.Unlock()
	return current.RoundTrip(req)
}

func (t *credentialRotatingTransport) CloseIdleConnections() {
	t.mu.Lock()
	current := t.current
	t.mu.Unlock()
	current.CloseIdleConnections()
}

// The global cap must exceed the fleet size: below it Go closes a node's
// connection before its next heartbeat, costing a handshake every tick.
const (
	maxIdleNodeConns        = 512
	maxIdleNodeConnsPerHost = 8
)

// nodeTLSHandshakeTimeout ends a handshake the node never answers: the transport keeps
// dialing for its pool after the request gives up, so without it the socket lives forever.
var nodeTLSHandshakeTimeout = remoteHTTPTimeout

func newNodeTransport(tlsCfg *tls.Config) *http.Transport {
	return &http.Transport{
		TLSHandshakeTimeout: nodeTLSHandshakeTimeout,
		MaxIdleConns:        maxIdleNodeConns,
		MaxIdleConnsPerHost: maxIdleNodeConnsPerHost,
		IdleConnTimeout:     60 * time.Second,
		DialContext:         netsafe.SSRFGuardedDialContext,
		TLSClientConfig:     tlsCfg,
	}
}

// defaultNodeHTTPClient reaches nodes trusting the system CA store ("verify"
// mode or plain http); shared so connections pool across nodes.
var defaultNodeHTTPClient = &http.Client{Transport: newNodeTransport(nil), CheckRedirect: NoCrossHostRedirect}

// NoCrossHostRedirect keeps a request on the host:port it was sent to and blocks HTTPS
// downgrades: the master presents credentials to nodes, so redirects must not leak them.
func NoCrossHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 ||
		!strings.EqualFold(req.URL.Host, via[0].URL.Host) ||
		(strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https")) {
		return http.ErrUseLastResponse
	}
	return nil
}

// nodeClients caches one client per node: heartbeat and traffic sync reach it
// every few seconds, and a rebuilt client would open its own empty pool.
type nodeClientEntry struct {
	nodeID int
	client *http.Client
	// bridged is a client that reaches the node through an outbound of the core.
	bridged bool
}

var (
	nodeClientsMu    sync.Mutex
	nodeClientsCache = map[string]nodeClientEntry{}
)

// nodeClientIdentity covers everything that decides how the node is trusted; the
// proxy URL is a variant of it, so it stays out of the identity itself.
func nodeClientIdentity(n *model.Node, mode string) string {
	return fmt.Sprintf("%d|%s|%s|%s|%d|%s", n.Id, mode, n.Scheme, n.Address, n.Port, n.PinnedCertSha256)
}

// dropNodeClients discards every cached client of one node except keep, so a
// node never holds more than the variant it is using now. Callers hold the lock.
func dropNodeClients(nodeID int, keep string) {
	for key, entry := range nodeClientsCache {
		if entry.nodeID != nodeID || key == keep {
			continue
		}
		entry.client.CloseIdleConnections()
		delete(nodeClientsCache, key)
	}
}

// ReconnectBridgedNodes opens the connections through the core anew. It keeps each on the outbound it was
// opened with, and one that is used every few seconds never closes by itself.
func ReconnectBridgedNodes() {
	nodeClientsMu.Lock()
	defer nodeClientsMu.Unlock()
	for key, entry := range nodeClientsCache {
		if entry.bridged {
			entry.client.CloseIdleConnections()
			delete(nodeClientsCache, key)
		}
	}
}

// HTTPClientForNode returns the pooled client for n, building it on first use
// and whenever the node's identity or TLS material changes.
func HTTPClientForNode(n *model.Node, proxyURL string) (*http.Client, error) {
	mode := n.TlsVerifyMode
	if mode == "" {
		mode = "verify"
	}
	if mode == "verify" || n.Scheme == "http" {
		// Shared across nodes and not node-specific: nothing to key on.
		if proxyURL == "" {
			nodeClientsMu.Lock()
			dropNodeClients(n.Id, "")
			nodeClientsMu.Unlock()
			return defaultNodeHTTPClient, nil
		}
	}

	identity := nodeClientIdentity(n, mode)
	key := identity + "|" + proxyURL
	nodeClientsMu.Lock()
	if entry, ok := nodeClientsCache[key]; ok {
		nodeClientsMu.Unlock()
		return entry.client, nil
	}
	nodeClientsMu.Unlock()

	client, err := buildNodeHTTPClient(n, mode, proxyURL)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = NoCrossHostRedirect

	nodeClientsMu.Lock()
	if entry, ok := nodeClientsCache[key]; ok {
		// A concurrent caller won the race; keep its client and drop ours.
		nodeClientsMu.Unlock()
		client.CloseIdleConnections()
		return entry.client, nil
	}
	// Any other variant is dead weight: a stale identity's pool fits no trust
	// decision now, and an ephemeral proxy URL is never asked for twice.
	dropNodeClients(n.Id, key)
	nodeClientsCache[key] = nodeClientEntry{nodeID: n.Id, client: client, bridged: proxyURL != ""}
	nodeClientsMu.Unlock()
	return client, nil
}

func buildNodeHTTPClient(n *model.Node, mode, proxyURL string) (*http.Client, error) {
	if proxyURL != "" {
		if mode == "mtls" && n.Scheme != "http" {
			timeout := remoteHTTPTimeout
			build := func() (idleClosingRoundTripper, error) {
				client, err := netproxy.NewHTTPClient(proxyURL, remoteHTTPTimeout)
				if err != nil {
					return nil, err
				}
				transport, ok := client.Transport.(*http.Transport)
				if !ok {
					return nil, common.NewError("mtls proxy client transport does not support credential rotation")
				}
				tlsCfg, err := tlsConfigForNode(n)
				if err != nil {
					return nil, err
				}
				transport.TLSClientConfig = tlsCfg
				return transport, nil
			}
			transport, err := newCredentialRotatingTransport(build)
			if err != nil {
				return nil, err
			}
			return &http.Client{Transport: transport, Timeout: timeout}, nil
		}
		client, err := netproxy.NewHTTPClient(proxyURL, remoteHTTPTimeout)
		if err != nil {
			return nil, err
		}
		if mode == "verify" || n.Scheme == "http" {
			return client, nil
		}
		transport, ok := client.Transport.(*http.Transport)
		if !ok {
			return client, nil
		}
		tlsCfg, err := tlsConfigForNode(n)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = tlsCfg
		return client, nil
	}
	if mode == "mtls" {
		build := func() (idleClosingRoundTripper, error) {
			tlsCfg, err := tlsConfigForNode(n)
			if err != nil {
				return nil, err
			}
			return newNodeTransport(tlsCfg), nil
		}
		transport, err := newCredentialRotatingTransport(build)
		if err != nil {
			return nil, err
		}
		return &http.Client{Transport: transport}, nil
	}
	tlsCfg, err := tlsConfigForNode(n)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: newNodeTransport(tlsCfg)}, nil
}

func tlsConfigForNode(n *model.Node) (*tls.Config, error) {
	if n.TlsVerifyMode == "mtls" {
		// Present the master client cert; verify the node's server cert against
		// the system roots (no InsecureSkipVerify). mtls authenticates the
		// caller — it does not change how the node's server identity is checked.
		cert, err := getMasterClientCert()
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}, nil
	}
	tlsCfg := &tls.Config{InsecureSkipVerify: true} // lgtm[go/disabled-certificate-check]
	if n.TlsVerifyMode == "pin" {
		want, err := DecodeCertPin(n.PinnedCertSha256)
		if err != nil {
			return nil, err
		}
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return common.NewError("node presented no certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(sum[:], want) != 1 {
				return common.NewError("node certificate does not match pinned SHA-256")
			}
			return nil
		}
	}
	return tlsCfg, nil
}

// DecodeCertPin decodes a SHA-256 cert pin given as base64 (Xray's
// pinnedPeerCertSha256 form) or hex with optional colons into 32 raw bytes.
func DecodeCertPin(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, common.NewError("certificate pin is empty")
	}
	if b, err := hex.DecodeString(strings.ReplaceAll(s, ":", "")); err == nil && len(b) == sha256.Size {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == sha256.Size {
			return b, nil
		}
	}
	return nil, common.NewError("certificate pin must be a SHA-256 hash (base64 or hex)")
}
