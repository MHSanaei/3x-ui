package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	remoteHTTPTimeout           = 10 * time.Second
	inboundReconcileHTTPTimeout = 25 * time.Second
)

func inboundPushTimeout(ctx context.Context) time.Duration {
	if ctx != nil {
		if attempt, _ := ctx.Value(inboundReconcileAttemptKey{}).(*bool); attempt != nil {
			return inboundReconcileHTTPTimeout
		}
	}
	return remoteHTTPTimeout
}

// zstdMinBodyBytes is the smallest body worth compressing; below it the framing
// overhead can outweigh the savings.
const zstdMinBodyBytes = 1024

// maxRemoteResponseBytes caps each decoded node RPC against unbounded payloads.
// Oversized cold snapshots negotiate split inbound parts under a separate aggregate cap.
const maxRemoteResponseBytes = 64 << 20 // 64 MiB

// errBodyDiagBytes bounds how much of a non-OK error body we read for a
// diagnostic snippet (and to let small-error connections be reused) without
// buffering a potentially huge or hostile error payload.
const errBodyDiagBytes = 8 << 10 // 8 KiB

// errRemoteResponseTooLarge is returned when a node response exceeds the cap.
var errRemoteResponseTooLarge = errors.New("remote response exceeds size limit")

var (
	errRemoteInboundNotFound    = errors.New("remote inbound not found")
	errRemoteInboundMoved       = errors.New("the node has changed this inbound since the last sync")
	errLegacyDeleteNeedsUpgrade = errors.New("legacy node reports client missing from storage; upgrade the node to verify runtime deletion")
)

// ErrNodeDeleteOriginalUnknown identifies a present record that cannot be bound without original evidence.
var ErrNodeDeleteOriginalUnknown = errors.New("original client identity unavailable; verify the original record before any manual cleanup")

// ErrNodeDeleteBindingMismatch identifies a receiver record that differs from the original.
var ErrNodeDeleteBindingMismatch = errors.New("receiver identity differs from the queued deletion; verify desired state before repair")

// ErrMigratedDeleteNeedsBoundPeer prevents unguarded replay of a pre-upgrade queue entry.
var ErrMigratedDeleteNeedsBoundPeer = errors.New("migrated client deletion needs a binding-capable receiver; upgrade the node to verify or recover it")

// ErrQuarantinedDeleteNeedsBoundPeer prevents a previously quarantined ticket
// from falling back to legacy email-only deletion if the peer loses binding support.
var ErrQuarantinedDeleteNeedsBoundPeer = errors.New("quarantined client deletion needs a binding-capable receiver; upgrade the node to verify or recover it")

// ErrDepletionDesiredStatePending marks a receiver response that requested disables are still active.
var ErrDepletionDesiredStatePending = errors.New("receiver depletion desired state is pending")

// ErrDepletionReceiverBusy marks a receiver response rejecting a concurrent or contended cutoff.
var ErrDepletionReceiverBusy = errors.New("receiver depletion cutoff is busy")

// readCappedBody reads all of r but rejects bodies larger than limit, returning
// errRemoteResponseTooLarge. It reads at most limit+1 bytes so a body of exactly
// limit is accepted and the first oversize byte is detected without buffering
// more.
func readCappedBody(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errRemoteResponseTooLarge
	}
	return raw, nil
}

type envelope struct {
	Success         bool            `json:"success"`
	Msg             string          `json:"msg"`
	Code            string          `json:"code"`
	Obj             json.RawMessage `json:"obj"`
	pb              *nodepb.Envelope
	caps            []string
	configLimit     int
	decodedBytes    int
	partToken       string
	configMark      model.ConfigMark
	hasInboundStats bool
}

type remoteHTTPError struct {
	code    int
	apiCode string
	err     error
}

func (e *remoteHTTPError) Error() string { return e.err.Error() }

// remoteAPIError is a node-panel envelope failure (HTTP 200, success=false),
// distinct from transport/HTTP-status errors so callers can trust its message.
type remoteAPIError struct{ msg string }

func (e *remoteAPIError) Error() string { return "remote: " + e.msg }

type remoteRequestError struct{ error }

func (e *remoteRequestError) Unwrap() error { return e.error }

type remoteInterruptedError struct{ error }

func (e *remoteInterruptedError) Unwrap() error { return e.error }

func remoteIOError(err error) error {
	var network net.Error
	var dns *net.DNSError
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
		(errors.As(err, &network) && network.Timeout()) || (errors.As(err, &dns) && dns.IsTemporary) {
		return &remoteInterruptedError{err}
	}
	return err
}

type Remote struct {
	node         *model.Node
	dbGeneration uint64
	configLimit  int // protected by mu

	maxResponseBytes          int64
	maxSnapshotAggregateBytes int64

	mu             sync.RWMutex
	heldByTag      map[string]heldInbound // the node's inbounds by its own tags
	adoptedAliases map[string]string
	catalogFlight  *inboundCatalogFlight
	catalogVersion uint64
	// catalogMark is where the node's config stood when it last listed its inbounds.
	catalogMark atomic.Pointer[model.ConfigMark]
	// pushedFP holds the fingerprint of the last inbound wire payload successfully
	// pushed, keyed by panel-side tag, so reconcile can skip re-sending an
	// unchanged inbound. Guarded by mu; dropped with the Remote on node config change.
	pushedFP map[string]pushedInboundState
	// inboundRetries are the last two payloads refused under a tag: with a fallback that is refused, and without it.
	inboundRetries         map[string][]inboundReconcileRetry
	inboundRetryGeneration uint64
	nextInboundReconcileID int
	// supportsZstd and supportsProtobuf follow the latest validated capability response.
	supportsZstd              bool
	supportsProtobuf          bool
	snapshotGate              chan struct{}
	snapshotEpochs            snapshotEpochs
	snapshotSeenEpochs        snapshotEpochs
	snapshotRevision          string
	snapshotStructureRevision string
	snapshotGeneration        uint64
	snapshotUnsupportedUntil  time.Time
	snapshotUseStructureParts bool
	snapshotSizeCooldown      snapshotSizeCooldownState
	snapshotNow               func() time.Time
	snapshotCooldownJitter    func(time.Duration) time.Duration
	snapshotBudgetSteps       atomic.Uint32
	// snapshotBudgetLearned: a full response has sized the window since the last reset.
	// snapshotBudgetBase is the caller's normal window that the steps are counted from.
	snapshotBudgetLearned atomic.Bool
	snapshotBudgetBase    atomic.Int64
	snapshotFastSuccesses uint8
	snapshotStructure     *NodeSnapshotStructure
	snapshotClients       map[int]snapshotClientIdentity
	// nodeCaps is nil until the first response, even if that response advertises no capabilities.
	nodeCaps []string

	// Per-node client honoring the TLS verify mode, reused once built; a node
	// config change drops the cached Remote so the next one rebuilds it.
	clientMu sync.Mutex
	client   *http.Client

	egressResolver NodeEgressResolver
}

type RemoteInboundOption struct {
	Id       int            `json:"id" example:"7"`
	Tag      string         `json:"tag" example:"in-443"`
	Remark   string         `json:"remark" example:"VLESS-443"`
	Listen   string         `json:"listen" example:"127.0.0.1"`
	Protocol model.Protocol `json:"protocol" example:"vless"`
	Port     int            `json:"port" example:"443"`
	// OriginNodeGuid is the panelGuid of the server the inbound runs on; empty from older builds.
	OriginNodeGuid string `json:"originNodeGuid,omitempty" example:"node-guid"`
}

func NewRemote(n *model.Node, r NodeEgressResolver) *Remote {
	generation := database.ConnectionGeneration()
	return &Remote{
		node:                      cloneRemoteNode(withOpenToken(n)),
		dbGeneration:              generation,
		maxResponseBytes:          maxRemoteResponseBytes,
		maxSnapshotAggregateBytes: maxSnapshotAggregateBytes,
		inboundRetryGeneration:    generation,
		snapshotGate:              make(chan struct{}, 1),
		heldByTag:                 make(map[string]heldInbound),
		adoptedAliases:            make(map[string]string),
		pushedFP:                  make(map[string]pushedInboundState),
		egressResolver:            r,
	}
}

// MatchesDeliveryEnrollment checks the immutable peer selected for dispatch.
func (r *Remote) MatchesDeliveryEnrollment(node *model.Node) bool {
	if node == nil {
		return false
	}
	node = withOpenToken(node)
	return r.dbGeneration == database.ConnectionGeneration() &&
		SameNodeEnrollment(r.node, node) && r.node.Guid == node.Guid
}

func (r *Remote) Name() string { return "node:" + r.node.Name }

func (r *Remote) nodeSupportsZstd() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.supportsZstd
}

func (r *Remote) nodeSupportsProtobuf() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.supportsProtobuf
}

func (r *Remote) clearProtobufSupport() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.supportsProtobuf = false
}

// recordCaps learns the node's capabilities from a response header so later
// pushes can use the negotiated envelope.
func (r *Remote) recordCaps(h http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordCapsLocked(strings.Split(h.Get(wirecodec.CapsHeader), ","), advertisedConfigLimit(h.Get(wirecodec.ConfigLimitHeader)))
}

// Missing or invalid values restore the default; larger values cannot raise
// the sender ceiling past its codec limit.
func advertisedConfigLimit(raw string) int {
	if limit, err := strconv.Atoi(raw); err == nil && limit > 0 {
		return min(limit, wirecodec.MaxDecodedConfigBytes)
	}
	return 0
}

func (r *Remote) inboundConfigLimit() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.configLimit > 0 {
		return r.configLimit
	}
	return wirecodec.MaxDecodedConfigBytes
}

func (r *Remote) recordCapsLocked(caps []string, configLimit int) {
	if slices.Contains(caps, wirecodec.CapTrafficSnapshot) != slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot) ||
		slices.Contains(caps, wirecodec.CapTrafficSnapshotStructureParts) != slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshotStructureParts) {
		r.snapshotEpochs.capability++
		r.forgetSnapshotBudget()
	}
	r.nodeCaps = caps
	r.supportsZstd = slices.Contains(caps, wirecodec.CapZstd)
	r.supportsProtobuf = slices.Contains(caps, wirecodec.CapProtobuf)
	r.configLimit = configLimit
}

// requireAmneziaWGKernel refuses to push a kernel-mode AmneziaWG inbound to a
// node that would drop the flag and silently serve it on the embedded datapath.
func (r *Remote) requireAmneziaWGKernel(ctx context.Context, ib *model.Inbound) error {
	if ib.Protocol != model.AmneziaWG {
		return nil
	}
	var settings amneziawg.InboundSettings
	if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil || settings.Server == nil || !settings.Server.KernelMode {
		return nil
	}
	supported, err := r.nodeSupports(ctx, wirecodec.CapAmneziaWGKernel)
	if err != nil {
		return err
	}
	if !supported {
		return fmt.Errorf("node %s does not support AmneziaWG kernel mode; upgrade its panel or switch the inbound to the embedded datapath", r.node.Name)
	}
	return nil
}

func (r *Remote) nodeSupports(ctx context.Context, capability string) (bool, error) {
	r.mu.RLock()
	caps := r.nodeCaps
	r.mu.RUnlock()
	if caps == nil {
		if _, err := r.loadInboundCatalog(ctx, nil); err != nil {
			return false, err
		}
		r.mu.RLock()
		caps = r.nodeCaps
		r.mu.RUnlock()
	}
	return slices.Contains(caps, capability), nil
}

func (r *Remote) checkInboundCapabilities(ctx context.Context, ib *model.Inbound) error {
	if err := r.requireAmneziaWGKernel(ctx, ib); err != nil {
		return err
	}
	if inboundHasWireguardDevices(ib) {
		if err := r.requireWireguardDevices(ctx); err != nil {
			return err
		}
	}
	if !ib.PreservesClientTraffic() || !ib.HasTrafficResetSchedule() {
		return nil
	}
	return r.requirePreserveClientTraffic(ctx)
}

func inboundHasWireguardDevices(ib *model.Inbound) bool {
	if ib.Protocol != model.WireGuard {
		return false
	}
	var settings struct {
		Clients []struct {
			WireguardDevices []json.RawMessage `json:"wireguardDevices"`
		} `json:"clients"`
	}
	if json.Unmarshal([]byte(ib.Settings), &settings) != nil {
		return false
	}
	for _, client := range settings.Clients {
		if len(client.WireguardDevices) > 0 {
			return true
		}
	}
	return false
}

// CheckWireguardDevices probes the current node build before the master stores a
// client's first extra device; learned caps go stale across an upgrade or rollback.
func (r *Remote) CheckWireguardDevices(ctx context.Context) error {
	if _, err := r.do(ctx, http.MethodGet, "panel/api/server/status", nil); err != nil {
		return fmt.Errorf("cannot verify WireGuard device support on node %s: %w", r.node.Name, err)
	}
	return r.requireWireguardDevices(ctx)
}

func (r *Remote) requireWireguardDevices(ctx context.Context) error {
	supported, err := r.nodeSupports(ctx, wirecodec.CapWireguardDevices)
	if err != nil {
		return err
	}
	if !supported {
		return fmt.Errorf("node %s does not support WireGuard client devices; upgrade its panel before adding devices", r.node.Name)
	}
	return nil
}

// CheckPreserveClientTraffic probes the current node build before the master
// commits an opt-in. An upgrade or rollback can make previously learned caps stale.
func (r *Remote) CheckPreserveClientTraffic(ctx context.Context) error {
	if _, err := r.do(ctx, http.MethodGet, "panel/api/server/status", nil); err != nil {
		return fmt.Errorf("cannot verify support for keeping client usage on node %s: %w", r.node.Name, err)
	}
	return r.requirePreserveClientTraffic(ctx)
}

func (r *Remote) requirePreserveClientTraffic(ctx context.Context) error {
	supported, err := r.nodeSupports(ctx, wirecodec.CapPreserveClientTraffic)
	if err != nil {
		return err
	}
	if !supported {
		return fmt.Errorf("node %s does not support inbound-only scheduled traffic resets; upgrade its panel before enabling this option", r.node.Name)
	}
	return nil
}

// httpClient lazily builds and caches the per-node client honoring the TLS
// verify mode, so Remote ops don't fall back to system CA on skip/pin (#5264).
func (r *Remote) httpClient() (*http.Client, error) {
	if r.node.OutboundTag != "" && r.egressResolver != nil {
		// Resolved per call, since a pin can be lost at any time; HTTPClientForNode keeps the client.
		proxyURL, err := r.egressResolver.NodeEgressProxyURL(r.node.Id, r.node.OutboundTag)
		if err != nil {
			return nil, err
		}
		return HTTPClientForNode(r.node, proxyURL)
	}
	r.clientMu.Lock()
	defer r.clientMu.Unlock()
	if r.client == nil {
		client, err := HTTPClientForNode(r.node, "")
		if err != nil {
			return nil, err
		}
		r.client = client
	}
	return r.client, nil
}

func (r *Remote) baseURL() (string, error) {
	addr, err := netsafe.NormalizeHost(r.node.Address)
	if err != nil {
		return "", err
	}
	scheme := r.node.Scheme
	if scheme != "http" && scheme != "https" {
		scheme = "https"
	}
	if r.node.Port <= 0 || r.node.Port > 65535 {
		return "", fmt.Errorf("invalid node port %d", r.node.Port)
	}
	bp := r.node.BasePath
	if !strings.HasSuffix(bp, "/") {
		bp += "/"
	}
	u := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(addr, strconv.Itoa(r.node.Port)),
		Path:   bp,
	}
	return u.String(), nil
}

func (r *Remote) do(ctx context.Context, method, path string, body any) (*envelope, error) {
	return r.doWithTimeout(ctx, method, path, body, remoteHTTPTimeout)
}

func (r *Remote) doWithTimeout(ctx context.Context, method, path string, body any, timeout time.Duration) (*envelope, error) {
	return r.doScopedRequestWithLimit(ctx, method, path, body, timeout, false, r.maxResponseBytes)
}

func (r *Remote) doWithTimeoutAndLimit(ctx context.Context, method, path string, body any, timeout time.Duration, maxResponseBytes int64) (*envelope, error) {
	if maxResponseBytes <= 0 {
		return nil, fmt.Errorf("%s %s: %w (remaining budget 0 bytes)", method, path, errSnapshotSplitSizeLimit)
	}
	return r.doScopedRequestWithLimit(ctx, method, path, body, timeout, false, min(maxResponseBytes, r.maxResponseBytes))
}

func (r *Remote) doRequest(ctx context.Context, method, path string, body any, refuseRedirects bool) (*envelope, error) {
	return r.doScopedRequestWithLimit(ctx, method, path, body, remoteHTTPTimeout, refuseRedirects, r.maxResponseBytes)
}

// compressConfigIfSmaller keeps the wire body within the same cap as the
// decoded body, even when a zstd frame expands an incompressible request.
func compressConfigIfSmaller(ctx context.Context, raw []byte) ([]byte, bool, error) {
	compressed, err := wirecodec.CompressContext(ctx, raw)
	if err != nil {
		return nil, false, err
	}
	if len(compressed) >= len(raw) {
		return raw, false, nil
	}
	return compressed, true, nil
}

func (r *Remote) doScopedRequestWithLimit(ctx context.Context, method, path string, body any, timeout time.Duration, refuseRedirects bool, responseLimit int64) (*envelope, error) {
	// mtls nodes authenticate via the client certificate, so a bearer token is
	// optional for them; every other mode still requires one.
	if r.node.ApiToken == "" && r.node.TlsVerifyMode != "mtls" {
		return nil, errors.New("node has no API token configured")
	}

	base, err := r.baseURL()
	if err != nil {
		return nil, err
	}
	target := base + strings.TrimPrefix(path, "/")

	inboundPush := isInboundConfigPush(method, path)
	var (
		bodyBytes          []byte
		contentType        string
		encodedConfigBytes int
	)
	switch b := body.(type) {
	case nil:
	case proto.Message:
		buf, perr := wirecodec.MarshalProtobuf(b)
		if perr != nil {
			return nil, fmt.Errorf("marshal protobuf body: %w", perr)
		}
		if inboundPush {
			encodedConfigBytes = len(buf)
			if limit := r.inboundConfigLimit(); encodedConfigBytes > limit {
				return nil, &InboundConfigTooLargeError{EncodedBytes: encodedConfigBytes, LimitBytes: limit, Origin: inboundConfigLimitPreflight}
			}
		}
		bodyBytes = buf
		contentType = wirecodec.MediaTypeProtobuf
	case url.Values:
		encoded := b.Encode()
		if inboundPush {
			encodedConfigBytes = len(encoded)
			if limit := r.inboundConfigLimit(); encodedConfigBytes > limit {
				return nil, &InboundConfigTooLargeError{EncodedBytes: encodedConfigBytes, LimitBytes: limit, Origin: inboundConfigLimitPreflight}
			}
		}
		bodyBytes = []byte(encoded)
		contentType = "application/x-www-form-urlencoded"
	default:
		buf, jerr := json.Marshal(b)
		if jerr != nil {
			return nil, fmt.Errorf("marshal body: %w", jerr)
		}
		bodyBytes = buf
		contentType = "application/json"
	}

	// Attach the integrity hash of the uncompressed body unconditionally (a new
	// node verifies it, an old one ignores it), and zstd-compress only when the
	// node advertised support and the body is worth it.
	var (
		reqBody     io.Reader
		hashHex     string
		zstdEncoded bool
	)
	if bodyBytes != nil {
		hashHex = wirecodec.Sha256Hex(bodyBytes)
		if len(bodyBytes) >= zstdMinBodyBytes && r.nodeSupportsZstd() {
			bodyBytes, zstdEncoded, err = compressConfigIfSmaller(ctx, bodyBytes)
			if err != nil {
				return nil, err
			}
		}
		reqBody = bytes.NewReader(bodyBytes)
	}

	cctx, cancel := context.WithTimeout(netsafe.ContextWithAllowPrivate(ctx, r.node.AllowPrivateAddress), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, target, reqBody)
	if err != nil {
		return nil, err
	}
	if r.node.ApiToken != "" {
		token, err := nodetoken.Decrypt(r.node.Id, r.node.ApiToken)
		if err != nil {
			return nil, fmt.Errorf("decrypt node token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// Calls with a body have already selected their format. A concurrent
	// heartbeat must not change Accept after that choice.
	r.mu.RLock()
	identityEpoch := r.snapshotEpochs.identity
	wantProto := contentType == wirecodec.MediaTypeProtobuf || (body == nil && r.supportsProtobuf)
	r.mu.RUnlock()
	if wantProto {
		req.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set(wirecodec.MasterPushHeader, "1")
	req.Header.Set(wirecodec.NamesSwitchesHeader, "1")
	if guid := currentMasterGuid(); guid != "" {
		req.Header.Set(wirecodec.MasterGuidHeader, guid)
	}
	if IsScheduledReset(ctx) {
		req.Header.Set(wirecodec.ScheduledResetHeader, "1")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if hashHex != "" {
		req.Header.Set(wirecodec.HashHeader, hashHex)
	}
	if zstdEncoded {
		req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
	}

	client, err := r.httpClient()
	if err != nil {
		return nil, err
	}
	if timeout > remoteHTTPTimeout || refuseRedirects {
		scoped := *client
		if timeout > remoteHTTPTimeout {
			scoped.Timeout = timeout
		}
		if refuseRedirects {
			scoped.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
		client = &scoped
	}
	started := time.Now()
	var diagnostic *snapshotdiag.Attempt
	compactSnapshot := strings.HasPrefix(path, "panel/api/inbounds/trafficSnapshot?")
	isPartRequest := strings.HasPrefix(path, "panel/api/inbounds/trafficSnapshot?structurePart=")
	if compactSnapshot {
		diagnostic = snapshotdiag.From(ctx)
	}
	if diagnostic != nil {
		diagnostic.Stage = "headers"
		if diagnostic.Selected {
			diagnostic.Requested = true
			req.Header.Set(snapshotdiag.Header, diagnostic.Traceparent())
		}
		if !isPartRequest {
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
				GotConn: func(httptrace.GotConnInfo) {
					diagnostic.Connection.Store(int64(snapshotdiag.Measure(time.Since(started))))
				},
				GotFirstResponseByte: func() { diagnostic.FirstByte.Store(int64(snapshotdiag.Measure(time.Since(started)))) },
			}))
		}
	}
	if inboundPush {
		if err := cctx.Err(); err != nil {
			return nil, err
		}
		if attempt, _ := ctx.Value(inboundReconcileAttemptKey{}).(*bool); attempt != nil {
			*attempt = true
		}
	}
	resp, err := client.Do(req)
	if diagnostic != nil {
		if isPartRequest {
			snapshotdiag.AddDuration(&diagnostic.Headers, time.Since(started))
		} else {
			diagnostic.Headers = snapshotdiag.Measure(time.Since(started))
		}
	}
	if err != nil {
		err = netsafe.WithoutRequestURL(err)
		if inboundPush {
			return nil, &remoteRequestError{inboundConfigTransportError{method, path, remoteIOError(err)}}
		}
		return nil, &remoteRequestError{fmt.Errorf("%s %s: %w", method, path, remoteIOError(err))}
	}
	headersAt := time.Now()
	defer resp.Body.Close()
	if diagnostic != nil && diagnostic.Requested && !isPartRequest {
		diagnostic.Acknowledged = resp.Header.Get(snapshotdiag.Header) == diagnostic.Traceparent()
	}
	// Validate status before reading a success payload: a non-OK response's
	// body is never used beyond a short diagnostic, so don't let a node force us
	// to buffer a large body just to return an HTTP error.
	if resp.StatusCode != http.StatusOK {
		if diagnostic != nil {
			diagnostic.Stage = "status"
		}
		// Never auto-replay a rejected request; only drop Protobuf preference for later calls.
		if wantProto {
			caps := resp.Header.Get(wirecodec.CapsHeader)
			if resp.StatusCode == http.StatusUnsupportedMediaType || resp.StatusCode == http.StatusNotAcceptable ||
				(caps != "" && !slices.Contains(strings.Split(caps, ","), wirecodec.CapProtobuf)) {
				r.mu.Lock()
				if identityEpoch == r.snapshotEpochs.identity {
					r.supportsProtobuf = false
				}
				r.mu.Unlock()
			}
		}
		respContentType := resp.Header.Get("Content-Type")
		if inboundPush {
			const maxInboundErrorBytes = 512
			snippet, readErr := io.ReadAll(io.LimitReader(resp.Body, maxInboundErrorBytes+1))
			if readErr != nil || len(snippet) > maxInboundErrorBytes {
				snippet = nil
			}
			if resp.StatusCode == http.StatusRequestEntityTooLarge && encodedConfigBytes > 0 {
				if rejection := parseInboundConfigRejection(snippet, respContentType, resp.Header.Get(wirecodec.ConfigLimitHeader), encodedConfigBytes); rejection != nil {
					r.mu.Lock()
					r.configLimit = rejection.LimitBytes
					r.mu.Unlock()
					return nil, rejection
				}
			}
			return nil, inboundConfigHTTPError(method, path, resp.StatusCode, respContentType, snippet)
		}
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyDiagBytes))
		if wirecodec.IsProtobufMediaType(respContentType) {
			if pbErr, err := nodepb.UnmarshalEnvelopeBounded(snippet, nodepb.DefaultEnvelopeLimits); err == nil {
				if pbErr.Msg != "" {
					return nil, &remoteHTTPError{code: resp.StatusCode, apiCode: pbErr.Code, err: fmt.Errorf("%s %s: HTTP %d: %q", method, path, resp.StatusCode, truncateNodeMessage(pbErr.Msg))}
				}
				return nil, &remoteHTTPError{code: resp.StatusCode, apiCode: pbErr.Code, err: fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)}
			}
			return nil, &remoteHTTPError{code: resp.StatusCode, err: fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)}
		}
		var errEnv struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(snippet, &errEnv)
		if msg := bytes.TrimSpace(snippet); len(msg) > 0 {
			// %q quotes/escapes the untrusted node body so control characters or
			// newlines in it can't garble or inject into the error/log output.
			return nil, &remoteHTTPError{code: resp.StatusCode, apiCode: errEnv.Code, err: fmt.Errorf("%s %s: HTTP %d: %q", method, path, resp.StatusCode, msg)}
		}
		return nil, &remoteHTTPError{code: resp.StatusCode, apiCode: errEnv.Code, err: fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)}
	}

	// Fast-fail on an honestly-declared oversize body; the LimitReader below is
	// the real guard since Content-Length is untrusted, may be absent, or is -1
	// under transparent decompression.
	if resp.ContentLength > responseLimit {
		if diagnostic != nil {
			diagnostic.DecodedLimit = responseLimit
		}
		return nil, fmt.Errorf("%s %s: %w (content-length %d, cap %d)", method, path, errRemoteResponseTooLarge, resp.ContentLength, responseLimit)
	}

	var reader io.Reader = resp.Body
	if diagnostic != nil {
		diagnostic.Stage = "body"
		reader = &snapshotBodyReader{Reader: reader, bytes: &diagnostic.Bytes}
	}
	raw, err := readCappedBody(reader, responseLimit)
	if diagnostic != nil {
		if isPartRequest {
			snapshotdiag.AddDuration(&diagnostic.Body, time.Since(headersAt))
		} else {
			diagnostic.Body = snapshotdiag.Measure(time.Since(headersAt))
		}
		diagnostic.BodyRead = "complete"
		if err != nil {
			diagnostic.BodyRead = "partial"
		}
	}
	if err != nil {
		if errors.Is(err, errRemoteResponseTooLarge) {
			if diagnostic != nil {
				diagnostic.DecodedLimit = responseLimit
			}
			return nil, fmt.Errorf("%s %s: %w (cap %d bytes)", method, path, err, responseLimit)
		}
		if inboundPush {
			return nil, inboundConfigTransportError{method, path, remoteIOError(err)}
		}
		return nil, fmt.Errorf("read body: %w", remoteIOError(err))
	}
	bodyAt := time.Now()

	if diagnostic != nil {
		diagnostic.Stage = "envelope"
		if err := ctx.Err(); err != nil {
			return nil, &remoteInterruptedError{err}
		}
	}
	var env envelope
	env.decodedBytes = len(raw)
	env.partToken = resp.Header.Get(wirecodec.SnapshotPartTokenHeader)
	respContentType := resp.Header.Get("Content-Type")
	if wirecodec.IsProtobufMediaType(respContentType) {
		if isPartRequest {
			env.hasInboundStats = nodepb.HasSingularInboundStats(raw)
		}
		var pbEnv *nodepb.Envelope
		pbEnv, err = nodepb.UnmarshalEnvelopeBounded(raw, nodepb.DefaultEnvelopeLimits)
		if err == nil {
			env.Success = pbEnv.Success
			env.Msg = pbEnv.Msg
			env.Code = pbEnv.Code
			env.pb = pbEnv
		} else if errors.Is(err, nodepb.ErrListTooLong) && strings.Contains(err.Error(), "inboundRefs:") {
			err = fmt.Errorf("%w: %w", errSnapshotSplitSizeLimit, err)
		}
	} else {
		err = json.Unmarshal(raw, &env)
	}
	if diagnostic != nil {
		if isPartRequest {
			snapshotdiag.AddDuration(&diagnostic.Envelope, time.Since(bodyAt))
		} else {
			diagnostic.Envelope = snapshotdiag.Measure(time.Since(bodyAt))
		}
	}
	if err != nil {
		if inboundPush {
			return nil, fmt.Errorf("%s %s: malformed inbound config response", method, path)
		}
		return nil, fmt.Errorf("decode envelope: %w", err)
	}
	env.caps = strings.Split(resp.Header.Get(wirecodec.CapsHeader), ",")
	env.configLimit = advertisedConfigLimit(resp.Header.Get(wirecodec.ConfigLimitHeader))
	env.configMark.Sequence, _ = strconv.ParseInt(resp.Header.Get(wirecodec.ConfigSequenceHeader), 10, 64)
	env.configMark.Run = resp.Header.Get(wirecodec.ConfigRunHeader)
	if !env.Success {
		if inboundPush {
			return nil, inboundConfigAPIError(method, path, &env)
		}
		env.Msg = truncateNodeMessage(env.Msg)
		return &env, &remoteAPIError{msg: env.Msg}
	}
	// The compact snapshot caller publishes capabilities after validating
	// the structure and counters for the current peer.
	if !compactSnapshot {
		r.mu.Lock()
		if identityEpoch == r.snapshotEpochs.identity {
			r.recordCapsLocked(env.caps, env.configLimit)
		}
		r.mu.Unlock()
	}
	return &env, nil
}

type snapshotBodyReader struct {
	io.Reader
	bytes *int
}

func (r *snapshotBodyReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	*r.bytes += n
	return n, err
}

// resolveRemoteID finds the node's id of ib by its tag. The node can have moved ib and given its tag to an
// inbound of its own, so what the tag leads to has to be the one on record.
func (r *Remote) resolveRemoteID(ctx context.Context, ib *model.Inbound) (int, error) {
	id, found := r.InboundID(ib)
	if !found {
		if _, err := r.loadInboundCatalog(ctx, ib); err != nil {
			return 0, err
		}
		id, found = r.InboundID(ib)
	}
	return r.confirmRemoteID(ctx, ib, id, found)
}

// confirmRemoteID checks what ib's tag led to against the record.
func (r *Remote) confirmRemoteID(ctx context.Context, ib *model.Inbound, id int, found bool) (int, error) {
	recorded, err := recordedRemoteID(ctx, ib)
	switch {
	case err != nil:
		return 0, err
	case recorded != 0 && recorded != id:
		return 0, fmt.Errorf("%w: tag %q on node %s", errRemoteInboundMoved, ib.Tag, r.node.Name)
	case !found:
		return 0, fmt.Errorf("%w: tag %q on node %s", errRemoteInboundNotFound, ib.Tag, r.node.Name)
	}
	return id, nil
}

// recordedRemoteID is the id the node last reported for the panel's inbound, 0 when it has not told one.
func recordedRemoteID(ctx context.Context, ib *model.Inbound) (int, error) {
	db := database.GetDB()
	if ib.RemoteId > 0 || ib.Id <= 0 || db == nil {
		return ib.RemoteId, nil
	}
	var link model.NodeInboundLink
	err := db.WithContext(ctx).Select("remote_id").Where("inbound_id = ?", ib.Id).Limit(1).Find(&link).Error
	return link.RemoteId, err
}

func (r *Remote) ListInboundOptions(ctx context.Context) ([]RemoteInboundOption, error) {
	list, err := r.loadInboundCatalog(ctx, nil)
	return slices.Clone(list), err
}

func (r *Remote) AddInbound(ctx context.Context, ib *model.Inbound) error {
	if err := r.checkInboundCapabilities(ctx, ib); err != nil {
		return err
	}
	var payload any
	if r.nodeSupportsProtobuf() {
		req := InboundConfigPushToProto(ib, r.node.Id)
		req.SwitchEmails, req.SwitchStamps, req.JoinedClients = ib.SwitchEmails, ib.SwitchStamps, ib.JoinedClients
		payload = req
	} else {
		form := wireInbound(ib, r.node.Id)
		form["switchEmails"], form["switchStamps"] = ib.SwitchEmails, decimals(ib.SwitchStamps)
		form["joinedClients"] = ib.JoinedClients
		payload = form
	}
	env, err := r.doWithTimeout(ctx, http.MethodPost, "panel/api/inbounds/add", payload, inboundPushTimeout(ctx))
	if err != nil {
		return err
	}
	if env.pb != nil {
		if created := env.pb.GetInbound(); created != nil && created.Id > 0 && created.Tag != "" {
			r.noteHeld(created.Tag, int(created.Id))
		}
	} else if len(env.Obj) > 0 {
		var created struct {
			Id  int    `json:"id"`
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(env.Obj, &created); err == nil && created.Id > 0 && created.Tag != "" {
			r.noteHeld(created.Tag, created.Id)
		}
	}
	r.recordPushedInbound(ib)
	return nil
}

func (r *Remote) DelInbound(ctx context.Context, ib *model.Inbound) error {
	id, err := r.resolveRemoteID(ctx, ib)
	if errors.Is(err, errRemoteInboundNotFound) {
		r.ForgetInbound(ib.Tag)
		return nil
	}
	if err != nil {
		return err
	}
	return r.DropInbound(ctx, id, ib.Tag)
}

// DropInbound deletes the node's inbound id, which either side knows by tag.
func (r *Remote) DropInbound(ctx context.Context, id int, tag string) error {
	if _, err := r.do(ctx, http.MethodPost, "panel/api/inbounds/del/"+strconv.Itoa(id), nil); err != nil {
		return err
	}
	r.ForgetInbound(tag)
	return nil
}

func (r *Remote) UpdateInbound(ctx context.Context, oldIb, newIb *model.Inbound) error {
	id, err := r.resolveRemoteID(ctx, oldIb)
	// A node that lost an inbound of a server below it gets it back from there, not as one of its own.
	if errors.Is(err, errRemoteInboundNotFound) && r.node.ServerBelow(oldIb.OriginNodeGuid) == "" {
		return r.AddInbound(ctx, newIb)
	}
	if err != nil {
		return err
	}
	return r.updateInboundAt(ctx, id, oldIb.Tag, newIb)
}

func millisSince(times []int64, now time.Time) []int64 {
	ago := make([]int64, len(times))
	for i, at := range times {
		ago[i] = max(now.UnixMilli()-at, 0)
	}
	return ago
}

func decimals(values []int64) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = strconv.FormatInt(value, 10)
	}
	return out
}

// updateInboundAt pushes newIb over the node's inbound id, which the panel had pushed as oldTag.
func (r *Remote) updateInboundAt(ctx context.Context, id int, oldTag string, newIb *model.Inbound) error {
	if err := r.checkInboundCapabilities(ctx, newIb); err != nil {
		return err
	}
	var payload any
	if r.nodeSupportsProtobuf() {
		req := InboundConfigPushToProto(newIb, r.node.Id)
		req.RosterScoped, req.RemovedClients = newIb.RosterScoped, newIb.RemovedClients
		req.RemovedStamps, req.RemovedAgo = newIb.RemovedStamps, millisSince(newIb.RemovedAt, time.Now())
		req.ChangedFields, req.ChangedClients, req.NamesChanges = InboundChanges(newIb, r.node.Id)
		req.SwitchEmails, req.SwitchStamps, req.JoinedClients = newIb.SwitchEmails, newIb.SwitchStamps, newIb.JoinedClients
		payload = req
	} else {
		form := wireInbound(newIb, r.node.Id)
		// Outside wireInbound: the scope must not change the wire fingerprint.
		if newIb.RosterScoped {
			form.Set("rosterScoped", "true")
			form["removedClients"] = newIb.RemovedClients
			form["removedStamps"] = decimals(newIb.RemovedStamps)
			form["removedAgo"] = decimals(millisSince(newIb.RemovedAt, time.Now()))
		}
		if fields, clients, named := InboundChanges(newIb, r.node.Id); named {
			form.Set("namesChanges", "true")
			form["changedFields"], form["changedClients"] = fields, clients
		}
		form["switchEmails"], form["switchStamps"] = newIb.SwitchEmails, decimals(newIb.SwitchStamps)
		form["joinedClients"] = newIb.JoinedClients
		payload = form
	}
	if _, err := r.doWithTimeout(ctx, http.MethodPost, "panel/api/inbounds/update/"+strconv.Itoa(id), payload, inboundPushTimeout(ctx)); err != nil {
		if !AnsweredByNode(err) {
			// It may have been taken, so what the node holds is no longer known.
			r.ForgetPushedInbound(oldTag)
			r.ForgetPushedInbound(newIb.Tag)
		}
		return err
	}
	if oldTag != newIb.Tag {
		r.mu.Lock()
		delete(r.pushedFP, oldTag)
		delete(r.inboundRetries, oldTag)
		r.mu.Unlock()
	}
	r.noteHeld(newIb.Tag, id)
	r.recordPushedInbound(newIb)
	return nil
}

func (r *Remote) SetInboundSubSortIndex(ctx context.Context, ib *model.Inbound, index int) error {
	id, err := r.resolveRemoteID(ctx, ib)
	if err != nil {
		return err
	}
	var payload any = url.Values{"subSortIndex": []string{strconv.Itoa(index)}}
	if r.nodeSupportsProtobuf() {
		payload = &nodepb.SubSortIndexRequest{SubSortIndex: int64(index)}
	}
	_, err = r.do(ctx, http.MethodPost, "panel/api/inbounds/"+strconv.Itoa(id)+"/subSortIndex", payload)
	return err
}

// A distinct route prevents a downgraded peer from ignoring the fence and
// applying an ordinary inbound replacement.
func (r *Remote) ReconcileInboundRemark(ctx context.Context, target RemoteInboundOption, remark string, emails []string) error {
	var payload any = url.Values{"tag": {target.Tag}, "remark": {remark}, "deleteFenceEmail": emails}
	if r.nodeSupportsProtobuf() {
		payload = &nodepb.GuardedRemarkRequest{Tag: target.Tag, Remark: remark, DeleteFenceEmails: emails}
	}
	env, err := r.do(ctx, http.MethodPost, "panel/api/inbounds/"+strconv.Itoa(target.Id)+"/guardedRemark", payload)
	if err != nil && env != nil {
		if env.pb != nil {
			if gr := env.pb.GetGuardedRemark(); gr != nil && gr.DeleteFenceBlocked {
				return nil
			}
		} else {
			var result struct {
				Blocked bool `json:"deleteFenceBlocked"`
			}
			if json.Unmarshal(env.Obj, &result) == nil && result.Blocked {
				return nil
			}
		}
	}
	return err
}

// ReconcileInbound pushes ib over held, the node's copy of it, or makes it there when held is nil. It reports
// whether it had to: a copy that already took this payload under this tag is left alone.
func (r *Remote) ReconcileInbound(ctx context.Context, ib *model.Inbound, held *RemoteInboundOption) (bool, error) {
	return r.reconcileInboundAt(ctx, ib, held, time.Now)
}

func (r *Remote) recordPushedInbound(ib *model.Inbound) {
	state := stampPushedInbound(ib, r.node.Id)
	r.mu.Lock()
	r.pushedFP[ib.Tag] = state
	// A refused fallback keeps its delay when the inbound arrives without it.
	r.dropInboundRetries(func(tag string, retry inboundReconcileRetry) bool {
		return tag == ib.Tag && (retry.overFallback == nil || retry.fingerprint == state.fingerprint)
	})
	r.mu.Unlock()
}

// InboundWireFingerprint returns the canonical SHA-256 fingerprint of ib's node wire payload.
func InboundWireFingerprint(ib *model.Inbound, nodeID int) string {
	return wireFingerprint(wireInbound(ib, nodeID))
}

// RecordAdoptedInbound stamps the exact payload fingerprint after the master
// adopts a node's settings serialization.
func (r *Remote) RecordAdoptedInbound(ib *model.Inbound) {
	r.recordPushedInbound(ib)
}

// ForgetPushedInbound drops the volatile reconcile-skip fingerprint so the next
// reconcile re-sends the inbound; durable delivery baselines stay intact in DB.
func (r *Remote) ForgetPushedInbound(tag string) {
	prefix := model.NodeTagPrefix(r.node.Id)
	bare := strings.TrimPrefix(tag, prefix)
	r.mu.Lock()
	delete(r.pushedFP, bare)
	delete(r.pushedFP, prefix+bare)
	r.mu.Unlock()
}

// ForgetInbound drops everything kept under an inbound the node no longer has, in either
// tag form: a node rotating tags would otherwise grow these maps without bound.
func (r *Remote) ForgetInbound(tag string) {
	r.forgetInbound(tag, true)
}

func (r *Remote) forgetInbound(tag string, forgetRetry bool) {
	prefix := model.NodeTagPrefix(r.node.Id)
	bare := strings.TrimPrefix(tag, prefix)
	r.mu.Lock()
	defer r.mu.Unlock()
	forget := func(t string) {
		t = strings.TrimPrefix(t, prefix)
		for _, form := range []string{t, prefix + t} {
			delete(r.heldByTag, form)
			delete(r.pushedFP, form)
			if forgetRetry {
				delete(r.inboundRetries, form)
			}
		}
	}
	for central, nodeTag := range r.adoptedAliases {
		if strings.TrimPrefix(central, prefix) == bare || strings.TrimPrefix(nodeTag, prefix) == bare {
			forget(central)
			forget(nodeTag)
			delete(r.adoptedAliases, central)
		}
	}
	forget(bare)
	r.catalogVersion++
}

// AdoptInboundAlias records a deployed alias without mutating either panel.
// The runtime association is rediscovered after a master restart.
func (r *Remote) AdoptInboundAlias(ib *model.Inbound, remote RemoteInboundOption) {
	r.mu.RLock()
	established := r.adoptedAliases[ib.Tag] == remote.Tag
	r.mu.RUnlock()
	// Accept only when the row matches its durable baseline (or is genuinely unknown
	// after upgrade); differing rows hold unsent master edits and stay unstamped.
	var accept bool
	var adopted pushedInboundState
	if !established {
		state := stampPushedInbound(ib, r.node.Id)
		accept = ib.NodeDeliveredFp == "" || ib.NodeDeliveredFp == state.fingerprint
		if accept {
			adopted = state
		}
	}
	r.mu.Lock()
	r.heldByTag[remote.Tag] = heldInbound{id: remote.Id, origin: remote.OriginNodeGuid}
	r.adoptedAliases[ib.Tag] = remote.Tag
	r.catalogVersion++
	if accept {
		r.pushedFP[ib.Tag] = adopted
	}
	r.mu.Unlock()
}

func (r *Remote) AdoptedInboundAliases() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	aliases := make([]string, 0, len(r.adoptedAliases))
	for _, alias := range r.adoptedAliases {
		aliases = append(aliases, alias)
	}
	return aliases
}

// AdvancePushedInbound advances the volatile skip fingerprint only when the recorded
// pre-edit state matches prevIb; returns whether the fingerprint advanced.
func (r *Remote) AdvancePushedInbound(prevIb, ib *model.Inbound) bool {
	return r.PreparePushedInboundAdvance(prevIb, ib)()
}

// PreparePushedInboundAdvance keeps large settings blobs out of pending client batches.
func (r *Remote) PreparePushedInboundAdvance(prevIb, ib *model.Inbound) func() bool {
	tag := ib.Tag
	prevFP := wireFingerprint(wireInbound(prevIb, r.node.Id))
	next := stampPushedInbound(ib, r.node.Id)
	return func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.pushedFP[tag].fingerprint != prevFP {
			return false
		}
		r.pushedFP[tag] = next
		return true
	}
}

type pushedInboundClient struct {
	Email string `json:"email"`
}

type pushedInboundState struct {
	inboundID    int
	origin       string
	fingerprint  string
	clients      []pushedInboundClient
	clientsKnown bool
}

func stampPushedInbound(ib *model.Inbound, nodeID int) pushedInboundState {
	var settings struct {
		Clients []pushedInboundClient `json:"clients"`
	}
	err := json.Unmarshal([]byte(ib.Settings), &settings)
	return pushedInboundState{
		inboundID:    ib.Id,
		origin:       ib.OriginNodeGuid,
		fingerprint:  wireFingerprint(wireInbound(ib, nodeID)),
		clients:      settings.Clients,
		clientsKnown: err == nil,
	}
}

// A node-wide delete can remove a client from several inbounds, even when its
// reply times out. Only those previously stamped with that client can change.
func (r *Remote) forgetPushedClient(email string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for tag, state := range r.pushedFP {
		if !state.clientsKnown || slices.ContainsFunc(state.clients, func(client pushedInboundClient) bool {
			return client.Email == email
		}) {
			delete(r.pushedFP, tag)
		}
	}
}

// wireFingerprint hashes a wire payload so an unchanged inbound is cheap to detect.
func wireFingerprint(v url.Values) string {
	sum := sha256.Sum256([]byte(v.Encode()))
	return hex.EncodeToString(sum[:])
}

func (r *Remote) AddUser(ctx context.Context, ib *model.Inbound, _ map[string]any) error {
	return r.UpdateInbound(ctx, ib, ib)
}

func (r *Remote) RemoveUser(ctx context.Context, ib *model.Inbound, _ string) error {
	return r.UpdateInbound(ctx, ib, ib)
}

func remoteClientApplyResult(env *envelope, err error) (ClientApplyResult, error) {
	if err != nil || env == nil {
		return ClientApplyResult{}, err
	}
	if env.pb != nil {
		return ClientApplyResult{DownstreamPending: env.pb.GetClientApply().GetNodePending()}, nil
	}
	var result struct {
		NodePending bool `json:"nodePending"`
	}
	pending := json.Unmarshal(env.Obj, &result) == nil && result.NodePending
	return ClientApplyResult{DownstreamPending: pending}, nil
}

func (r *Remote) AddClient(ctx context.Context, ib *model.Inbound, client model.Client) (ClientApplyResult, error) {
	id, err := r.resolveRemoteID(ctx, ib)
	if err != nil {
		return ClientApplyResult{}, fmt.Errorf("remote AddClient: resolve tag %q: %w", ib.Tag, err)
	}
	return remoteClientApplyResult(r.postClientAdd(ctx, []int{id}, client.ForOtherPanel()))
}

// AddClientGroup returns the subset of inbounds acknowledged by one existing add RPC.
func (r *Remote) AddClientGroup(ctx context.Context, inbounds []*model.Inbound, client json.RawMessage) (ClientApplyResult, []bool, error) {
	var refreshErr error
	for _, ib := range inbounds {
		if id, ok := r.InboundID(ib); !ok || id <= 0 {
			_, refreshErr = r.loadInboundCatalog(ctx, nil)
			break
		}
	}
	ids := make([]int, 0, len(inbounds))
	acknowledged := make([]bool, len(inbounds))
	seen := make(map[int]struct{}, len(inbounds))
	var missing []error
	for i, ib := range inbounds {
		held, ok := r.InboundID(ib)
		id, err := r.confirmRemoteID(ctx, ib, held, ok && held > 0)
		if err != nil {
			missing = append(missing, err)
			continue
		}
		acknowledged[i] = true
		if _, duplicate := seen[id]; !duplicate {
			ids = append(ids, id)
			seen[id] = struct{}{}
		}
	}
	unresolved := errors.Join(refreshErr, errors.Join(missing...))
	if len(ids) == 0 {
		return ClientApplyResult{}, nil, unresolved
	}
	env, err := r.postClientAdd(ctx, ids, client)
	if err != nil {
		return ClientApplyResult{}, nil, errors.Join(err, unresolved)
	}
	var ack struct {
		NodePending bool `json:"nodePending"`
	}
	if env.pb != nil {
		if env.pb.Obj != nil {
			pbApply := env.pb.GetClientApply()
			if pbApply == nil {
				return ClientApplyResult{}, nil, errors.Join(errors.New("decode grouped client add acknowledgment: unexpected payload"), unresolved)
			}
			ack.NodePending = pbApply.NodePending
		}
	} else if len(env.Obj) != 0 {
		// Legacy success replies omit obj or send null.
		if err := json.Unmarshal(env.Obj, &ack); err != nil {
			return ClientApplyResult{}, nil, errors.Join(fmt.Errorf("decode grouped client add acknowledgment: %w", err), unresolved)
		}
	}
	return ClientApplyResult{DownstreamPending: ack.NodePending}, acknowledged, unresolved
}

func (r *Remote) postClientAdd(ctx context.Context, ids []int, client any) (*envelope, error) {
	if r.nodeSupportsProtobuf() {
		var pbClient *nodepb.Client
		switch c := client.(type) {
		case model.Client:
			pbClient = ClientToProto(c)
		case json.RawMessage:
			var err error
			pbClient, err = ClientJSONToProto(c)
			if err != nil {
				return nil, fmt.Errorf("encode protobuf client add: %w", err)
			}
		}
		if pbClient != nil {
			return r.do(ctx, http.MethodPost, "panel/api/clients/add", &nodepb.ClientCreateRequest{
				Client:     pbClient,
				InboundIds: IntsToInt64s(ids),
			})
		}
	}
	payload := map[string]any{"client": client, "inboundIds": ids}
	return r.do(ctx, http.MethodPost, "panel/api/clients/add", payload)
}

func (r *Remote) DeleteUser(ctx context.Context, ib *model.Inbound, email string) (ClientApplyResult, error) {
	if email == "" {
		return ClientApplyResult{}, nil
	}
	id, err := r.resolveRemoteID(ctx, ib)
	if err != nil {
		// Can't confirm the delete reached the node — surface it so the caller
		// marks the node dirty and a reconcile converges, instead of silently
		// dropping the delete and letting the next snapshot resurrect the client.
		return ClientApplyResult{}, fmt.Errorf("remote DeleteUser: resolve tag %q: %w", ib.Tag, err)
	}
	var body any = map[string]any{"inboundIds": []int{id}}
	if r.nodeSupportsProtobuf() {
		body = &nodepb.ClientDetachRequest{InboundIds: []int64{int64(id)}}
	}
	env, err := r.do(ctx, http.MethodPost,
		"panel/api/clients/"+url.PathEscape(email)+"/detach", body)
	if err == nil {
		return remoteClientApplyResult(env, nil)
	}
	var apiErr *remoteAPIError
	if errors.As(err, &apiErr) && strings.Contains(strings.ToLower(apiErr.msg), "not found") {
		return ClientApplyResult{}, nil
	}
	return ClientApplyResult{}, err
}

func (r *Remote) DeleteClient(ctx context.Context, email string) (ClientApplyResult, error) {
	return r.deleteClient(ctx, email, false)
}

// DeleteLegacyClient is used after the receiver has advertised the legacy contract.
func (r *Remote) DeleteLegacyClient(ctx context.Context, email string) (ClientApplyResult, error) {
	return r.deleteClient(ctx, email, true)
}

func (r *Remote) deleteClient(ctx context.Context, email string, legacyOnly bool) (ClientApplyResult, error) {
	if email == "" {
		return ClientApplyResult{}, nil
	}
	path := "panel/api/clients/del/" + url.PathEscape(email) + "?deleteOutcome=1"
	if email == "." || email == ".." {
		path = "panel/api/clients/del?deleteOutcome=1&email=" + url.QueryEscape(email)
	}
	if legacyOnly {
		path += "&legacyOnly=1"
	}
	env, err := r.do(ctx, http.MethodPost, path, nil)
	r.forgetPushedClient(email)
	if err != nil {
		var apiErr *remoteAPIError
		if env != nil && !slices.Contains(env.caps, wirecodec.CapClientDeleteOutcome) && errors.As(err, &apiErr) {
			absent := fmt.Sprintf("client %q not found in any inbound or client record", email)
			message := strings.TrimSpace(apiErr.msg)
			if message == absent || strings.HasSuffix(message, " ("+absent+")") || strings.HasSuffix(message, " ("+absent+"\n)") {
				return ClientApplyResult{}, errLegacyDeleteNeedsUpgrade
			}
		}
		return ClientApplyResult{}, err
	}
	return decodeClientDeleteOutcome(env, false)
}

// ClientDeleteFailure reports a queue diagnostic without paths, email addresses or peer-supplied text.
func ClientDeleteFailure(err error) string {
	var httpErr *remoteHTTPError
	var pending DeletePendingReason
	switch {
	case errors.Is(err, ErrNodeDeleteOriginalUnknown):
		return ErrNodeDeleteOriginalUnknown.Error()
	case errors.Is(err, ErrNodeDeleteBindingMismatch):
		return ErrNodeDeleteBindingMismatch.Error()
	case errors.Is(err, ErrMigratedDeleteNeedsBoundPeer):
		return ErrMigratedDeleteNeedsBoundPeer.Error()
	case errors.Is(err, ErrQuarantinedDeleteNeedsBoundPeer):
		return ErrQuarantinedDeleteNeedsBoundPeer.Error()
	case errors.Is(err, errLegacyDeleteNeedsUpgrade):
		return errLegacyDeleteNeedsUpgrade.Error()
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "client delete request canceled or timed out"
	case errors.As(err, &httpErr):
		return fmt.Sprintf("client delete request received HTTP %d", httpErr.code)
	case errors.As(err, &pending):
		return pending.Error()
	default:
		return "client delete not yet confirmed by the receiver"
	}
}

func (r *Remote) SupportsBoundClientDelete(ctx context.Context) (bool, error) {
	return r.nodeSupports(ctx, wirecodec.CapBoundClientDelete)
}

// BindClientDelete resolves the expected identity before the first destructive request.
func (r *Remote) BindClientDelete(ctx context.Context, email, identity string) (int, string, error) {
	query := url.Values{"email": {email}, "deleteBinding": {identity}}
	env, err := r.do(ctx, http.MethodGet, "panel/api/clients/get?"+query.Encode(), nil)
	if err != nil {
		var state string
		if env != nil && slices.Contains(env.caps, wirecodec.CapBoundClientDelete) {
			if env.pb != nil {
				state = env.pb.GetDeleteBinding().GetDeleteBindingState()
			} else {
				var result struct {
					State string `json:"deleteBindingState"`
				}
				if json.Unmarshal(env.Obj, &result) == nil {
					state = result.State
				}
			}
			if identity == "" && state == "original_identity_unavailable" {
				return 0, "", ErrNodeDeleteOriginalUnknown
			}
			if identity != "" && state == "receiver_identity_mismatch" {
				return 0, "", ErrNodeDeleteBindingMismatch
			}
		}
		return 0, "", err
	}
	var ack struct {
		RecordID *int   `json:"deleteRecordId"`
		Version  string `json:"deleteVersion"`
	}
	if !slices.Contains(env.caps, wirecodec.CapBoundClientDelete) {
		return 0, "", errors.New("invalid node client deletion binding")
	}
	if env.pb != nil {
		pbBind := env.pb.GetDeleteBinding()
		if pbBind == nil || pbBind.DeleteRecordId == nil {
			return 0, "", errors.New("invalid node client deletion binding")
		}
		id := int(*pbBind.DeleteRecordId)
		ack.RecordID = &id
		ack.Version = pbBind.DeleteVersion
	} else if json.Unmarshal(env.Obj, &ack) != nil {
		return 0, "", errors.New("invalid node client deletion binding")
	}
	if ack.RecordID == nil || *ack.RecordID < 0 || (*ack.RecordID > 0 && (identity == "" || len(ack.Version) != 64)) {
		return 0, "", errors.New("invalid node client deletion binding")
	}
	return *ack.RecordID, ack.Version, nil
}

func (r *Remote) DeleteBoundClient(ctx context.Context, email, identity string, recordID int) (ClientApplyResult, error) {
	query := url.Values{"email": {email}, "identity": {identity}, "recordId": {strconv.Itoa(recordID)}}
	// The method distinguishes guarded requests even if the peer is downgraded.
	env, err := r.do(ctx, http.MethodDelete, "panel/api/clients/del?"+query.Encode(), nil)
	r.forgetPushedClient(email)
	if err != nil {
		return ClientApplyResult{}, err
	}
	return decodeClientDeleteOutcome(env, true)
}

func decodeClientDeleteOutcome(env *envelope, requireTyped bool) (ClientApplyResult, error) {
	if env.pb != nil {
		var nodePending bool
		var outcome *string
		var reason DeletePendingReason
		if env.pb.Obj != nil {
			pbApply := env.pb.GetClientApply()
			if pbApply == nil {
				return ClientApplyResult{}, errors.New("decode client deletion result: unexpected payload")
			}
			nodePending = pbApply.NodePending
			outcome = pbApply.DeleteOutcome
			reason = DeletePendingReason(pbApply.DeletePendingReason)
		}
		if !requireTyped && outcome == nil && !slices.Contains(env.caps, wirecodec.CapClientDeleteOutcome) {
			return ClientApplyResult{DownstreamPending: nodePending}, nil
		}
		if outcome != nil {
			switch *outcome {
			case "pending":
				return ClientApplyResult{DownstreamPending: true, DeletePendingReason: reason}, nil
			case "applied", "verified_absent":
				if !nodePending {
					return ClientApplyResult{}, nil
				}
			}
		}
		return ClientApplyResult{}, errors.New("invalid node client deletion outcome")
	}
	var result struct {
		NodePending bool                `json:"nodePending"`
		Outcome     json.RawMessage     `json:"deleteOutcome"`
		Reason      DeletePendingReason `json:"deletePendingReason"`
	}
	if len(env.Obj) != 0 {
		if err := json.Unmarshal(env.Obj, &result); err != nil {
			return ClientApplyResult{}, fmt.Errorf("decode client deletion result: %w", err)
		}
	}
	if !requireTyped && result.Outcome == nil && !slices.Contains(env.caps, wirecodec.CapClientDeleteOutcome) {
		// Legacy success means the receiver accepted the write. Older peers do not verify runtime state.
		return ClientApplyResult{DownstreamPending: result.NodePending}, nil
	}
	switch string(result.Outcome) {
	case `"pending"`:
		return ClientApplyResult{DownstreamPending: true, DeletePendingReason: result.Reason}, nil
	case `"applied"`, `"verified_absent"`:
		if !result.NodePending {
			return ClientApplyResult{}, nil
		}
	}
	return ClientApplyResult{}, errors.New("invalid node client deletion outcome")
}

// pushedClient names the fields a plain client leaves out when blank: to the node a missing one means
// "as it was", so what the panel took from the client would stay there and come back with the next poll.
type pushedClient struct {
	model.Client
	Flow    string               `json:"flow"`
	Reverse *model.ClientReverse `json:"reverse"`
	Group   string               `json:"group"`
	AdTag   string               `json:"adTag"`
}

func pushedClientToProto(c model.Client) *nodepb.Client {
	out := ClientToProto(c)
	out.Flow, out.Group, out.AdTag = ptrStr(c.Flow), ptrStr(c.Group), ptrStr(c.AdTag)
	out.ReverseExplicitNull = c.Reverse == nil
	return out
}

// KnownSwitchParam names, in the update of one client, the switch by the node's own admin the panel knows of.
const KnownSwitchParam = "knownSwitch"

func (r *Remote) UpdateUser(ctx context.Context, ib *model.Inbound, oldEmail string, payload model.Client) (ClientApplyResult, error) {
	if oldEmail == "" {
		oldEmail = payload.Email
	}
	id, err := r.resolveRemoteID(ctx, ib)
	if err != nil {
		return ClientApplyResult{}, err
	}
	path := "panel/api/clients/update/" + url.PathEscape(oldEmail) +
		"?inboundIds=" + strconv.Itoa(id)
	if payload.KnownSwitch > 0 {
		path += "&" + KnownSwitchParam + "=" + strconv.FormatInt(payload.KnownSwitch, 10)
	}
	payload = payload.ForOtherPanel()
	var body any = pushedClient{payload, payload.Flow, payload.Reverse, payload.Group, payload.AdTag}
	if r.nodeSupportsProtobuf() {
		body = &nodepb.ClientUpdateRequest{Client: pushedClientToProto(payload)}
	}
	env, err := r.do(ctx, http.MethodPost, path, body)
	return remoteClientApplyResult(env, err)
}

func (r *Remote) RestartXray(ctx context.Context) error {
	_, err := r.do(ctx, http.MethodPost, "panel/api/server/restartXrayService", nil)
	return err
}

// SupportsDepletionCutoff distinguishes replay-safe receivers from legacy peers.
func (r *Remote) SupportsDepletionCutoff(ctx context.Context, recheckLegacy bool) (bool, error) {
	supported, err := r.nodeSupports(ctx, wirecodec.CapDepletionCutoff)
	if err != nil || supported || !recheckLegacy {
		return supported, err
	}
	if _, err := r.loadInboundCatalog(ctx, nil); err != nil {
		return false, err
	}
	return r.nodeSupports(ctx, wirecodec.CapDepletionCutoff)
}

// ConfirmDepletionCutoff uses a separate route so a downgraded peer cannot
// interpret a retry as an unconditional restart.
func (r *Remote) ConfirmDepletionCutoff(ctx context.Context, guid string, emails []string) error {
	var body any = struct {
		Guid   string   `json:"guid"`
		Emails []string `json:"emails"`
	}{Guid: guid, Emails: emails}
	if r.nodeSupportsProtobuf() {
		body = &nodepb.DropDepletedSessionsRequest{Guid: guid, Emails: emails}
	}
	env, err := r.doRequest(ctx, http.MethodPost, "panel/api/server/dropDepletedSessions", body, true)
	if err != nil {
		var apiErr *remoteAPIError
		if errors.As(err, &apiErr) && env != nil {
			switch env.Code {
			case wirecodec.DepletionDesiredStatePendingCode:
				return fmt.Errorf("%w: %w", ErrDepletionDesiredStatePending, err)
			case wirecodec.DepletionReceiverBusyCode:
				return fmt.Errorf("%w: %w", ErrDepletionReceiverBusy, err)
			}
		}
		return err
	}
	if env != nil && env.Code != "" {
		return &remoteAPIError{msg: "unexpected depletion cutoff code: " + env.Code}
	}
	return nil
}

// TryLegacyDepletionCutoff forces one whole-core cutoff for unupgraded receivers.
func (r *Remote) TryLegacyDepletionCutoff(ctx context.Context) (mayHaveDispatched bool, err error) {
	var acquired, mayHaveWritten atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// With a non-idempotent POST and no redirects, another attempt follows a known transport rejection.
		GetConn: func(string) {
			acquired.Store(false)
			mayHaveWritten.Store(false)
		},
		GotConn:      func(httptrace.GotConnInfo) { acquired.Store(true) },
		WroteHeaders: func() { mayHaveWritten.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				mayHaveWritten.Store(true)
			}
		},
		GotFirstResponseByte: func() { mayHaveWritten.Store(true) },
	})
	_, err = r.doRequest(ctx, http.MethodPost, "panel/api/server/restartXrayService", nil, true)
	if err == nil {
		return true, nil
	}
	var statusErr *remoteHTTPError
	if errors.As(err, &statusErr) {
		return statusErr.code != http.StatusUnauthorized && statusErr.code != http.StatusForbidden, err
	}
	// Cancellation can race a still-running transport write.
	interrupted := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	return mayHaveWritten.Load() || (interrupted && acquired.Load()), err
}

func (r *Remote) RestartPanel(ctx context.Context) error {
	_, err := r.do(ctx, http.MethodPost, "panel/api/setting/restartPanel", nil)
	return err
}

// UpdatePanelWithChannel triggers the node's self-updater with an optional explicit dev flag.
// A nil dev omits the field; non-nil sends explicit true or false via protobuf or form fallback.
func (r *Remote) UpdatePanelWithChannel(ctx context.Context, dev *bool) error {
	var body any
	if dev != nil {
		if r.nodeSupportsProtobuf() {
			body = &nodepb.UpdatePanelRequest{Dev: dev}
		} else {
			body = url.Values{"dev": {strconv.FormatBool(*dev)}}
		}
	}
	_, err := r.do(ctx, http.MethodPost, "panel/api/server/updatePanel", body)
	return err
}

// WebCertFiles holds a node's own web TLS certificate and key file paths.
type WebCertFiles struct {
	WebCertFile string `json:"webCertFile"`
	WebKeyFile  string `json:"webKeyFile"`
}

// GetWebCertFiles fetches the node's own web TLS certificate/key file paths so
// the central panel can offer them as the "Set Cert from Panel" default for a
// node-assigned inbound — those paths exist on the node, the central panel's
// don't. See issue #4854.
func (r *Remote) GetWebCertFiles(ctx context.Context) (*WebCertFiles, error) {
	env, err := r.do(ctx, http.MethodGet, "panel/api/server/getWebCertFiles", nil)
	if err != nil {
		return nil, err
	}
	if env.pb != nil {
		pbFiles := env.pb.GetWebCertFiles()
		if pbFiles == nil {
			return nil, errors.New("decode web cert files: missing payload")
		}
		return &WebCertFiles{WebCertFile: pbFiles.WebCertFile, WebKeyFile: pbFiles.WebKeyFile}, nil
	}
	var files WebCertFiles
	if err := json.Unmarshal(env.Obj, &files); err != nil {
		return nil, fmt.Errorf("decode web cert files: %w", err)
	}
	return &files, nil
}

// GetCertHash asks the node for the pins of a certificate file on its own disk. A file of the
// same name here is another certificate.
func (r *Remote) GetCertHash(ctx context.Context, certFile string) ([]string, error) {
	env, err := r.do(ctx, http.MethodPost, "panel/api/server/getCertHash", url.Values{"certFile": {certFile}})
	if err != nil {
		return nil, err
	}
	var hashes []string
	if err := json.Unmarshal(env.Obj, &hashes); err != nil {
		return nil, fmt.Errorf("decode certificate hashes: %w", err)
	}
	return hashes, nil
}

// GetDescendants fetches the node's read-only summaries of the nodes IT
// manages, so this panel can surface them as transitive sub-nodes in a chained
// topology (#4983). Best-effort: an old-build node without the endpoint returns
// an error the caller ignores.
func (r *Remote) GetDescendants(ctx context.Context) ([]model.NodeSummary, error) {
	env, err := r.do(ctx, http.MethodGet, "panel/api/server/descendants", nil)
	if err != nil {
		return nil, err
	}
	if env.pb != nil {
		pbList := env.pb.GetDescendants()
		if pbList == nil {
			return nil, errors.New("decode descendants: missing payload")
		}
		return NodeSummaryListFromProto(pbList), nil
	}
	out, err := json_util.DecodeCappedList[model.NodeSummary](env.Obj, maxNodeDescendants)
	if err != nil {
		return nil, fmt.Errorf("decode descendants: %w", err)
	}
	return out, nil
}

type scheduledResetKey struct{}

// WithScheduledReset has the resets made with ctx tell the node that they belong to the reset cycle.
func WithScheduledReset(ctx context.Context) context.Context {
	return context.WithValue(ctx, scheduledResetKey{}, true)
}

func IsScheduledReset(ctx context.Context) bool { return ctx.Value(scheduledResetKey{}) != nil }

func (r *Remote) ResetClientTraffic(ctx context.Context, _ *model.Inbound, email string) error {
	_, err := r.do(ctx, http.MethodPost,
		"panel/api/clients/resetTraffic/"+url.PathEscape(email), nil)
	return err
}

// ResetClientTraffics zeroes many clients on the node in one request.
func (r *Remote) ResetClientTraffics(ctx context.Context, emails []string) error {
	var body any = map[string]any{"emails": emails}
	if r.nodeSupportsProtobuf() {
		body = &nodepb.BulkResetTrafficRequest{Emails: emails}
	}
	_, err := r.do(ctx, http.MethodPost, "panel/api/clients/bulkResetTraffic", body)
	return err
}

func (r *Remote) ResetInboundTraffic(ctx context.Context, ib *model.Inbound) error {
	id, err := r.resolveRemoteID(ctx, ib)
	if err != nil {
		return fmt.Errorf("remote ResetInboundTraffic: resolve tag %q: %w", ib.Tag, err)
	}
	_, err = r.do(ctx, http.MethodPost, fmt.Sprintf("panel/api/inbounds/%d/resetTraffic", id), nil)
	return err
}

type TrafficSnapshot struct {
	StructuralRevision string
	ObservedAt         time.Time
	Inbounds           []*model.Inbound
	OnlineEmails       []string
	ManagedAliases     []string
	// HeldBackOrigin names the server some inbounds were left out of, so what the panel has of it stays.
	HeldBackOrigin string
	// RunsResetZones is a node that would report the time zone of a reset schedule it was given.
	RunsResetZones bool
	// OnlineTree is the node's GUID-keyed online subtree (its own clients under
	// its panelGuid plus every descendant under theirs). Preferred over the flat
	// OnlineEmails so the master can attribute deeply nested clients to the real
	// node across a chain (#4983). Empty when the node is an old build without
	// the per-GUID endpoint — OnlineEmails is the fallback then.
	OnlineTree map[string][]string
	// ActiveInboundTree is the GUID-keyed subtree of inbound tags that carried
	// traffic within the node's online grace window. Missing keys carry no
	// per-inbound attribution; an empty slice is a successful idle report.
	ActiveInboundTree     map[string][]string
	LegacyInboundActivity bool
	LastOnlineMap         map[string]int64
	// ConfigMark is where the node's config stands; its count is 0 from a build that does not send it.
	ConfigMark model.ConfigMark
	// HostGroups carries the node's per-inbound host overrides (TLS/SNI/
	// fingerprint), fetched only when the snapshot holds a not-yet-adopted tag.
	HostGroups []*entity.HostGroup
	// HostRules are the host rules the node binds its clients to, by email and as ids of its own.
	HostRules map[string][]int
	// HostGroupsUnknown keeps the merge from adopting an inbound, as its host rows are only taken over then.
	HostGroupsUnknown bool
}

// FetchHostGroups pulls the node's host overrides so a freshly adopted inbound
// keeps its subscription TLS/SNI/fingerprint settings on the master.
func (r *Remote) FetchHostGroups(ctx context.Context) ([]*entity.HostGroup, error) {
	env, err := r.do(ctx, http.MethodGet, "panel/api/hosts/list", nil)
	if err != nil {
		return nil, err
	}
	if env.pb != nil {
		pbGroups := env.pb.GetHostGroups()
		if pbGroups == nil {
			return nil, errors.New("decode host groups: missing payload")
		}
		return HostGroupListFromProto(pbGroups), nil
	}
	groups, err := json_util.DecodeCappedList[*entity.HostGroup](env.Obj, maxNodeHostGroups)
	if err != nil {
		return nil, fmt.Errorf("decode host groups: %w", err)
	}
	return groups, nil
}

// NodeEndpointUnsupported reports the answer of a node that is too old to have the route.
func NodeEndpointUnsupported(err error) bool {
	var status *remoteHTTPError
	return errors.As(err, &status) &&
		(status.code == http.StatusNotFound || status.code == http.StatusMethodNotAllowed)
}

// keepHostRulesApart takes the row ids of the node out of its inbounds, where they would pass for this panel's.
func keepHostRulesApart(inbounds []*model.Inbound) map[string][]int {
	var rules map[string][]int
	for _, ib := range inbounds {
		if ib == nil {
			continue
		}
		var named map[string][]int
		if ib.Settings, named = model.SettingsForOtherPanel(ib.Settings); len(named) == 0 {
			continue
		}
		if rules == nil {
			rules = make(map[string][]int, len(named))
		}
		maps.Copy(rules, named)
	}
	return rules
}

func (r *Remote) scopeServerKeys(snap *TrafficSnapshot) {
	for _, ib := range snap.Inbounds {
		if ib != nil {
			ib.OriginNodeGuid = r.node.ScopedKey(ib.OriginNodeGuid)
		}
	}
	snap.OnlineTree = scopedServerKeys(r.node, snap.OnlineTree)
	snap.ActiveInboundTree = scopedServerKeys(r.node, snap.ActiveInboundTree)
}

func scopedServerKeys[V any](node *model.Node, byServer map[string]V) map[string]V {
	if byServer == nil {
		return nil
	}
	scoped := make(map[string]V, len(byServer))
	for key, value := range byServer {
		scoped[node.ScopedKey(key)] = value
	}
	return scoped
}

func (r *Remote) fetchLegacyTrafficSnapshot(ctx context.Context) (*TrafficSnapshot, error) {
	snap := &TrafficSnapshot{LastOnlineMap: map[string]int64{}}

	envList, err := r.do(ctx, http.MethodGet, "panel/api/inbounds/list", nil)
	if err != nil {
		return nil, err
	}
	if envList.pb != nil {
		pbInbounds := envList.pb.GetInbounds()
		if pbInbounds == nil {
			return nil, errors.New("decode inbound list: missing payload")
		}
		snap.Inbounds = InboundListFromProto(pbInbounds)
	} else if snap.Inbounds, err = json_util.DecodeCappedList[*model.Inbound](envList.Obj, maxNodeInbounds); err != nil {
		return nil, fmt.Errorf("decode inbound list: %w", err)
	}

	// Prefer the GUID-keyed subtree; fall back to the flat list only when the
	// node is an old build without the per-GUID endpoint (#4983).
	envTree, err := r.do(ctx, http.MethodPost, "panel/api/clients/onlinesByGuid", nil)
	if err == nil {
		if envTree.pb != nil {
			if m := envTree.pb.GetStringListMap(); m != nil {
				snap.OnlineTree = StringListMapFromProto(m)
			}
		} else if len(envTree.Obj) > 0 {
			_ = decodeCappedValues(envTree.Obj, &snap.OnlineTree, maxNodeMapValues)
		}
	}
	if NodeEndpointUnsupported(err) {
		envOnlines, err := r.do(ctx, http.MethodPost, "panel/api/clients/onlines", nil)
		if err != nil {
			logger.Warning("remote", r.node.Name, "onlines fetch failed:", err)
		} else if envOnlines.pb != nil {
			if list := envOnlines.pb.GetStringList(); list != nil {
				snap.OnlineEmails = StringListFromProto(list)
			}
		} else if len(envOnlines.Obj) > 0 {
			_ = decodeCappedValues(envOnlines.Obj, &snap.OnlineEmails, maxNodeMapValues)
		}
	}

	envLastOnline, err := r.do(ctx, http.MethodPost, "panel/api/clients/lastOnline", nil)
	if err != nil {
		logger.Warning("remote", r.node.Name, "lastOnline fetch failed:", err)
	} else if envLastOnline.pb != nil {
		if m := envLastOnline.pb.GetLastOnlineMap(); m != nil {
			snap.LastOnlineMap = LastOnlineMapFromProto(m)
		}
	} else if len(envLastOnline.Obj) > 0 {
		_ = decodeCappedValues(envLastOnline.Obj, &snap.LastOnlineMap, maxNodeMapValues)
	}

	envActiveInbounds, err := r.do(ctx, http.MethodPost, "panel/api/clients/activeInbounds", nil)
	if err != nil {
		snap.LegacyInboundActivity = NodeEndpointUnsupported(err)
		logger.Debugf("remote %s active inbounds fetch failed: %v", r.node.Name, err)
	} else if envActiveInbounds.pb != nil {
		if m := envActiveInbounds.pb.GetStringListMap(); m != nil {
			snap.ActiveInboundTree = StringListMapFromProto(m)
		}
	} else if len(envActiveInbounds.Obj) > 0 {
		_ = decodeCappedValues(envActiveInbounds.Obj, &snap.ActiveInboundTree, maxNodeMapValues)
	}

	snap.HostRules = keepHostRulesApart(snap.Inbounds)
	r.scopeServerKeys(snap)
	return snap, nil
}

// PushGlobalClientTraffics sends this panel's aggregated per-client usage to
// the node, tagged with this panel's GUID so the node keeps one row per
// pushing master. Display/enforcement input on the node only — the node never
// folds these into the counters it reports back, so this panel's (and any
// other master's) delta accounting over the node snapshot stays intact.
func (r *Remote) PushGlobalClientTraffics(ctx context.Context, masterGuid string, traffics []*xray.ClientTraffic) error {
	var payload any = map[string]any{
		"masterGuid":    masterGuid,
		"traffics":      traffics,
		"judgesByEpoch": true,
	}
	if r.nodeSupportsProtobuf() {
		items := make([]*nodepb.ClientTraffic, len(traffics))
		for i, t := range traffics {
			if t != nil {
				items[i] = ClientTrafficToProto(*t)
			}
		}
		payload = &nodepb.PushClientTrafficsRequest{
			MasterGuid:    masterGuid,
			Traffics:      items,
			JudgesByEpoch: true,
		}
	}
	_, err := r.do(ctx, http.MethodPost, "panel/api/inbounds/pushClientTraffics", payload)
	return err
}

// routingPushTimeout covers the core config test the node runs before it answers.
const routingPushTimeout = 40 * time.Second

// RoutingRefusedError is the node's own answer to a routing push, as opposed to a
// transport failure: its token may not manage routing, or it rejected the rules.
type RoutingRefusedError struct {
	Forbidden bool
	Reason    string
}

func (e *RoutingRefusedError) Error() string {
	if e.Forbidden {
		return "the node's API token may not manage routing"
	}
	return e.Reason
}

func (r *Remote) SupportsMasterRouting(ctx context.Context) (bool, error) {
	return r.nodeSupports(ctx, wirecodec.CapMasterRouting)
}

// PushRoutingRules makes the node hold exactly these rules for this master (none
// clears them) and returns the hash the node now holds. Safe to repeat.
func (r *Remote) PushRoutingRules(ctx context.Context, masterGuid string, rules []map[string]any) (string, error) {
	if rules == nil {
		rules = []map[string]any{}
	}
	env, err := r.doWithTimeout(ctx, http.MethodPost, "panel/api/xray/masterRouting", map[string]any{
		"masterGuid": masterGuid,
		"rules":      rules,
	}, routingPushTimeout)
	var refused *remoteAPIError
	var status *remoteHTTPError
	switch {
	case errors.As(err, &refused):
		return "", &RoutingRefusedError{Reason: refused.msg}
	case errors.As(err, &status) && status.code == http.StatusForbidden:
		return "", &RoutingRefusedError{Forbidden: true}
	case err != nil:
		return "", err
	}
	var held struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(env.Obj, &held); err != nil {
		return "", fmt.Errorf("decode routing answer: %w", err)
	}
	return held.Hash, nil
}

func wireInbound(ib *model.Inbound, remoteNodeID int) url.Values {
	v := url.Values{}
	v.Set("total", strconv.FormatInt(ib.Total, 10))
	v.Set("remark", ib.Remark)
	v.Set("subSortIndex", strconv.Itoa(ib.SubSortIndex))
	v.Set("excludeFromSub", strconv.FormatBool(ib.ExcludeFromSub))
	v.Set("enable", strconv.FormatBool(ib.Enable))
	v.Set("expiryTime", strconv.FormatInt(ib.ExpiryTime, 10))
	v.Set("listen", ib.Listen)
	v.Set("port", strconv.Itoa(ib.Port))
	v.Set("protocol", string(ib.Protocol))
	v.Set("settings", compactConfigJSON(sanitizeSettingsForRemote(ib.Protocol, ib.Settings)))
	v.Set("streamSettings", compactConfigJSON(sanitizeStreamSettingsForRemote(ib.StreamSettings)))
	tag := ib.Tag
	if remoteNodeID > 0 {
		tag = strings.TrimPrefix(tag, model.NodeTagPrefix(remoteNodeID))
	}
	v.Set("tag", tag)
	v.Set("sniffing", compactConfigJSON(ib.Sniffing))
	shareAddrStrategy := strings.TrimSpace(ib.ShareAddrStrategy)
	switch shareAddrStrategy {
	case "listen", "custom":
	default:
		shareAddrStrategy = "node"
	}
	v.Set("shareAddrStrategy", shareAddrStrategy)
	v.Set("shareAddr", ib.ShareAddr)
	v.Set("disableFlow", strconv.FormatBool(ib.DisableFlow))
	if ib.TrafficReset != "" {
		v.Set("trafficReset", ib.TrafficReset)
	}
	if ib.TrafficResetDay > 0 {
		v.Set("trafficResetDay", strconv.Itoa(ib.TrafficResetDay))
	}
	if ib.TrafficResetZone != "" {
		v.Set("trafficResetZone", ib.TrafficResetZone)
	}
	v.Set("preserveClientTraffic", strconv.FormatBool(ib.PreservesClientTraffic()))
	return v
}

// sanitizeSettingsForRemote leaves out row ids of this panel, and legacy invalid VLESS testseed
// entries, so pre-upgrade master rows reconcile cleanly instead of stalling nodes.
func sanitizeSettingsForRemote(protocol model.Protocol, settings string) string {
	settings, _ = model.SettingsForOtherPanel(settings)
	if protocol == model.VLESS {
		if sanitized, ok := model.SanitizeVlessInboundTestseed(settings); ok {
			return sanitized
		}
	}
	return settings
}

// compactConfigJSON removes wire-only whitespace while retaining the original tokens.
func compactConfigJSON(raw string) string {
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return raw
	}
	return compact.String()
}

// sanitizeStreamSettingsForRemote strips file-based TLS certificate paths
// from the StreamSettings before sending to a remote node, but ONLY when
// inline certificate content (certificate / key) is also present in the same
// entry.  In that case the file paths are redundant and stripping them avoids
// confusion when the central panel's local paths don't exist on the remote.
//
// When a certificate entry contains ONLY file paths (no inline content) the
// paths are left untouched: the user explicitly entered paths that exist on
// the remote node's filesystem, and removing them would leave Xray with TLS
// configured but no certificate, causing Xray to crash on the remote node.
func sanitizeStreamSettingsForRemote(streamSettings string) string {
	if streamSettings == "" {
		return streamSettings
	}

	decoder := json.NewDecoder(strings.NewReader(streamSettings))
	decoder.UseNumber()
	var stream map[string]any
	if err := decoder.Decode(&stream); err != nil || decoder.Decode(new(any)) != io.EOF {
		return streamSettings
	}

	tlsSettings, ok := stream["tlsSettings"].(map[string]any)
	if !ok {
		return streamSettings
	}

	certificates, ok := tlsSettings["certificates"].([]any)
	if !ok {
		return streamSettings
	}

	changed := false
	for _, cert := range certificates {
		c, ok := cert.(map[string]any)
		if !ok {
			continue
		}
		// Only strip file paths when inline content is present so that the
		// remote Xray still has a valid certificate to use.
		hasCertFile := c["certificateFile"] != nil && c["certificateFile"] != ""
		hasKeyFile := c["keyFile"] != nil && c["keyFile"] != ""
		hasCertInline := isNonEmptySlice(c["certificate"])
		hasKeyInline := isNonEmptySlice(c["key"])
		if hasCertFile && hasCertInline {
			delete(c, "certificateFile")
			changed = true
		}
		if hasKeyFile && hasKeyInline {
			delete(c, "keyFile")
			changed = true
		}
	}

	if !changed {
		return streamSettings
	}
	out, err := json.Marshal(stream)
	if err != nil {
		return streamSettings
	}
	return string(out)
}

// isNonEmptySlice reports whether v is a non-nil, non-empty JSON array value.
func isNonEmptySlice(v any) bool {
	s, ok := v.([]any)
	return ok && len(s) > 0
}

func (r *Remote) FetchAllClientIps(ctx context.Context) ([]model.InboundClientIps, error) {
	env, err := r.do(ctx, http.MethodGet, "panel/api/server/clientIps", nil)
	if err != nil {
		return nil, err
	}
	if env.pb != nil {
		pbIPs := env.pb.GetInboundClientIps()
		if pbIPs == nil {
			return nil, errors.New("decode client ips: missing payload")
		}
		return InboundClientIPsFromProto(pbIPs), nil
	}
	ips, err := json_util.DecodeCappedList[model.InboundClientIps](env.Obj, maxNodeClientIPs)
	if err != nil {
		return nil, fmt.Errorf("decode client ips: %w", err)
	}
	return ips, nil
}

func (r *Remote) PushAllClientIps(ctx context.Context, ips []model.InboundClientIps) error {
	var body any = ips
	if r.nodeSupportsProtobuf() {
		body = InboundClientIPsToProto(ips)
	}
	_, err := r.do(ctx, http.MethodPost, "panel/api/server/clientIps", body)
	return err
}

// FetchClientIpsByGuid pulls the node's per-node IP attribution subtree
// (guid -> email -> observed IPs). Unlike FetchAllClientIps (the flat union the
// master also pushes back), this preserves which physical node each IP is on.
// Returns an empty map for older nodes that lack the endpoint.
func (r *Remote) FetchClientIpsByGuid(ctx context.Context) (map[string]map[string][]model.ClientIpEntry, error) {
	env, err := r.do(ctx, http.MethodPost, "panel/api/clients/clientIpsByGuid", nil)
	if err != nil {
		return nil, err
	}
	if env.pb != nil {
		if m := env.pb.GetClientIpsByGuid(); m != nil {
			return scopedServerKeys(r.node, ClientIPsByGuidFromProto(m)), nil
		}
		return map[string]map[string][]model.ClientIpEntry{}, nil
	}
	out := map[string]map[string][]model.ClientIpEntry{}
	if len(env.Obj) > 0 {
		if err := decodeCappedValues(env.Obj, &out, maxNodeMapValues); err != nil {
			return nil, fmt.Errorf("decode client ips by guid: %w", err)
		}
	}
	return scopedServerKeys(r.node, out), nil
}
