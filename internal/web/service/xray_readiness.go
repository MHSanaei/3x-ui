package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var (
	// Bounded cancelable readiness budget covering large configs/geodata while canceling
	// immediately on child exit, manual stop, session cutoff, revocation, or DB restore.
	xrayStartupReadinessTimeout = 15 * time.Second
	xrayStartupPollInitial      = 15 * time.Millisecond
	xrayStartupPollMax          = 100 * time.Millisecond
	processListeningSocketsFn   = xray.ProcessListeningSockets
)

type xrayExpectedListener struct {
	tag        string
	listen     string
	port       uint16
	tcp        bool
	udp        bool
	unixPath   string
	unixPadded bool
}

type xrayAPISpec struct {
	tag        string
	port       int
	hasStats   bool
	hasHandler bool
	handlerTag string
}

func parseXrayAPISpec(cfg *xray.Config) xrayAPISpec {
	if cfg == nil || len(cfg.API) == 0 {
		return xrayAPISpec{}
	}
	var parsed struct {
		Tag      string   `json:"tag"`
		Services []string `json:"services"`
	}
	if json.Unmarshal(cfg.API, &parsed) != nil {
		return xrayAPISpec{}
	}
	spec := xrayAPISpec{tag: parsed.Tag}
	if spec.tag == "" {
		spec.tag = "api"
	}
	for _, svc := range parsed.Services {
		switch svc {
		case "StatsService":
			spec.hasStats = true
		case "HandlerService":
			spec.hasHandler = true
		}
	}
	for i := range cfg.InboundConfigs {
		ib := &cfg.InboundConfigs[i]
		if ib.Tag == spec.tag && ib.Port > 0 {
			spec.port = ib.Port
		} else if spec.handlerTag == "" && ib.Tag != "" {
			spec.handlerTag = ib.Tag
		}
	}
	if spec.handlerTag == "" {
		spec.handlerTag = spec.tag
	}
	return spec
}

func expectedXrayListeners(cfg *xray.Config) []xrayExpectedListener {
	if cfg == nil {
		return nil
	}
	seen := make(map[string]int, len(cfg.InboundConfigs))
	out := make([]xrayExpectedListener, 0, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		ib := &cfg.InboundConfigs[i]
		if isNonListeningHandler(ib.Protocol) || isNonListeningStream(string(ib.StreamSettings)) {
			continue
		}
		listen := strings.TrimSpace(configListen(ib.Listen))
		if unixPath, padded, isUnix := normalizeExpectedUnixListen(listen); isUnix {
			key := fmt.Sprintf("unix:%t:%s", padded, unixPath)
			if _, ok := seen[key]; !ok {
				seen[key] = len(out)
				out = append(out, xrayExpectedListener{tag: ib.Tag, unixPath: unixPath, unixPadded: padded})
			}
			continue
		}
		if ib.Port <= 0 || ib.Port > 65535 {
			continue
		}
		bits := expectedStartupTransports(ib)
		if bits == 0 {
			continue
		}
		normListen := normalizeExpectedListen(listen)
		key := fmt.Sprintf("%s:%d", normListen, ib.Port)
		if idx, ok := seen[key]; ok {
			out[idx].tcp = out[idx].tcp || (bits&transportTCP != 0)
			out[idx].udp = out[idx].udp || (bits&transportUDP != 0)
			continue
		}
		seen[key] = len(out)
		out = append(out, xrayExpectedListener{
			tag:    ib.Tag,
			listen: normListen,
			port:   uint16(ib.Port),
			tcp:    bits&transportTCP != 0,
			udp:    bits&transportUDP != 0,
		})
	}
	return out
}

func isNonListeningHandler(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "tun", "freedom", "blackhole", "dns", "loopback":
		return true
	default:
		return false
	}
}

// isNonListeningStream reports transports like XDRIVE that poll external storage
// rather than binding a local TCP, UDP, or Unix listening socket.
func isNonListeningStream(streamSettings string) bool {
	if !containsFoldASCII(streamSettings, "xdrive") {
		return false
	}
	var ss struct {
		Network string  `json:"network"`
		Method  *string `json:"method"`
	}
	if json.Unmarshal([]byte(streamSettings), &ss) != nil {
		return false
	}
	// Mirror xray-core infra/conf/transport_internet.go: method overrides network.
	network := ss.Network
	if ss.Method != nil {
		network = *ss.Method
	}
	return strings.EqualFold(strings.TrimSpace(network), "xdrive")
}

// containsFoldASCII checks whether s contains the lowercase ASCII needle without allocating.
func containsFoldASCII(s, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	if len(s) < len(needle) {
		return false
	}
	for i := 0; i <= len(s)-len(needle); i++ {
		matched := true
		for j := 0; j < len(needle); j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// normalizeExpectedUnixListen mirrors xray-core system_listener.go unix path normalization.
func normalizeExpectedUnixListen(listen string) (path string, padded, ok bool) {
	if strings.HasPrefix(listen, "@@") {
		return listen[1:], true, true
	}
	if strings.HasPrefix(listen, "@") {
		return listen, false, true
	}
	if strings.HasPrefix(listen, "/") {
		if base, _, hasPerm := strings.Cut(listen, ","); hasPerm {
			listen = base
		}
		return filepath.Clean(listen), false, true
	}
	return "", false, false
}

// expectedStartupTransports derives sockets Xray binds at startup, excluding on-demand UDP.
func expectedStartupTransports(ib *xray.InboundConfig) transportBits {
	if isXHTTP3Only(string(ib.StreamSettings)) {
		return transportUDP
	}
	switch strings.ToLower(strings.TrimSpace(ib.Protocol)) {
	case "socks", "mixed":
		// Xray binds only TCP at startup for socks/mixed; UDP ASSOCIATE sockets open on demand.
		return transportTCP
	case "dokodemo-door":
		return parseCSVTransports(settingsField(string(ib.Settings), "network"), transportTCP)
	case "tunnel":
		if n := settingsField(string(ib.Settings), "allowedNetwork"); n != nil {
			return parseCSVTransports(n, transportTCP)
		}
		return parseCSVTransports(settingsField(string(ib.Settings), "network"), transportTCP)
	default:
		return configTransports(ib)
	}
}

// isXHTTP3Only mirrors xray-core splithttp/hub.go: TLS ALPN ["h3"] binds UDP only.
func isXHTTP3Only(streamSettings string) bool {
	if streamSettings == "" {
		return false
	}
	var ss struct {
		Network     string `json:"network"`
		Security    string `json:"security"`
		TLSSettings struct {
			ALPN []string `json:"alpn"`
		} `json:"tlsSettings"`
	}
	if json.Unmarshal([]byte(streamSettings), &ss) != nil {
		return false
	}
	netName := strings.ToLower(strings.TrimSpace(ss.Network))
	if netName != "xhttp" && netName != "splithttp" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(ss.Security), "tls") {
		return false
	}
	return len(ss.TLSSettings.ALPN) == 1 && ss.TLSSettings.ALPN[0] == "h3"
}

func parseCSVTransports(raw any, fallback transportBits) transportBits {
	n, ok := raw.(string)
	if !ok || strings.TrimSpace(n) == "" {
		return fallback
	}
	var bits transportBits
	for part := range strings.SplitSeq(n, ",") {
		switch strings.TrimSpace(strings.ToLower(part)) {
		case "tcp":
			bits |= transportTCP
		case "udp":
			bits |= transportUDP
		}
	}
	if bits == 0 {
		return fallback
	}
	return bits
}

func normalizeExpectedListen(listen string) string {
	switch strings.ToLower(strings.TrimSpace(listen)) {
	case "", "0.0.0.0":
		return "0.0.0.0"
	case "::", "[::]":
		return "::"
	case "localhost":
		return "127.0.0.1"
	default:
		trimmed := strings.Trim(listen, "[]")
		if ip, err := netip.ParseAddr(trimmed); err == nil {
			return ip.Unmap().String()
		}
		return trimmed
	}
}

func missingExpectedListener(owned []xray.OwnedSocket, expected []xrayExpectedListener) string {
	for _, want := range expected {
		if want.unixPath != "" {
			if !hasOwnedUnixListener(owned, want) {
				return fmt.Sprintf("unix listener %s (%s) not bound by child", want.unixPath, want.tag)
			}
			continue
		}
		if want.tcp && !hasOwnedInetListener(owned, want, false) {
			return fmt.Sprintf("tcp listener %s:%d (%s) not bound by child", want.listen, want.port, want.tag)
		}
		if want.udp && !hasOwnedInetListener(owned, want, true) {
			return fmt.Sprintf("udp listener %s:%d (%s) not bound by child", want.listen, want.port, want.tag)
		}
	}
	return ""
}

func hasOwnedUnixListener(owned []xray.OwnedSocket, want xrayExpectedListener) bool {
	for _, s := range owned {
		if s.Network != "unix" || !s.Listening {
			continue
		}
		if want.unixPadded {
			if s.UnixPath == want.unixPath {
				return true
			}
			if strings.HasPrefix(s.UnixPath, want.unixPath) &&
				strings.Trim(s.UnixPath[len(want.unixPath):], "@") == "" {
				return true
			}
			continue
		}
		if s.UnixPath == want.unixPath {
			return true
		}
		if strings.HasPrefix(want.unixPath, "/") && filepath.Clean(s.UnixPath) == want.unixPath {
			return true
		}
	}
	return false
}

func hasOwnedInetListener(owned []xray.OwnedSocket, want xrayExpectedListener, udp bool) bool {
	wantIP, wantIPErr := netip.ParseAddr(want.listen)
	wantIPValid := wantIPErr == nil
	for _, s := range owned {
		if !s.Listening || s.LocalPort != want.port {
			continue
		}
		if udp {
			if s.Network != "udp" && s.Network != "udp6" {
				continue
			}
		} else {
			if s.Network != "tcp" && s.Network != "tcp6" {
				continue
			}
		}
		lip := s.LocalIP.Unmap()
		switch want.listen {
		case "0.0.0.0":
			if lip.IsUnspecified() {
				return true
			}
		case "::":
			if lip.IsUnspecified() && lip.Is6() {
				return true
			}
		default:
			if wantIPValid && lip == wantIP.Unmap() {
				return true
			}
		}
	}
	return false
}

// verifyXrayStartup verifies child liveness, owned listeners, and a read-only API RPC on a
// child-owned socket within one bounded cancelable deadline.
func (s *XrayService) verifyXrayStartup(ctx context.Context, candidate *xray.Process, strictOwnership bool) (bool, string, error) {
	if candidate == nil {
		return false, "", errors.New("Xray process did not start")
	}
	done := candidate.Done()
	pid := candidate.PID()
	if done == nil || pid <= 0 {
		return false, "", errors.New("Xray process did not start")
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, xrayStartupReadinessTimeout)
	defer cancel()

	cfg := candidate.GetConfig()
	apiSpec := parseXrayAPISpec(cfg)
	listeners := expectedXrayListeners(cfg)

	// Valid custom outbound-only configs have no API and no listeners to probe.
	if apiSpec.port == 0 && len(listeners) == 0 {
		if strictOwnership {
			return false, "", errors.New("Xray recovery unverified: config has no API or inbound listeners")
		}
		if err := waitXrayLiveness(deadlineCtx, candidate, done, xrayStartupWindow); err != nil {
			return false, "", err
		}
		return false, "no API or inbound listeners to verify", nil
	}

	var probeAPI *xray.XrayAPI
	defer func() {
		if probeAPI != nil {
			probeAPI.Close()
		}
	}()
	resetProbeAPI := func() {
		if probeAPI != nil {
			probeAPI.Close()
			probeAPI = nil
		}
	}

	degradeWithoutOwnership := func() (bool, string, error) {
		if !candidate.IsRunning() {
			return false, "", errors.New("Xray exited during startup")
		}
		if strictOwnership || apiSpec.port > 0 || apiSpec.hasStats || apiSpec.hasHandler {
			return false, "", fmt.Errorf("Xray startup unverified: %w", xray.ErrSocketOwnershipUnavailable)
		}
		// Custom no-API configs have no management/accounting API; confirm child liveness.
		if waitErr := waitXrayLiveness(deadlineCtx, candidate, done, xrayStartupWindow); waitErr != nil {
			return false, "", waitErr
		}
		return true, "Xray started, but OS socket ownership verification is unavailable", nil
	}

	delay := xrayStartupPollInitial
	lastReason := "waiting for child listeners"
	for {
		select {
		case <-done:
			return false, "", errors.New("Xray exited during startup")
		case <-deadlineCtx.Done():
			return false, "", formatStartupFailure(ctx, lastReason)
		default:
		}

		owned, err := processListeningSocketsFn(pid)
		if err != nil {
			if errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
				return degradeWithoutOwnership()
			}
			if !candidate.IsRunning() {
				return false, "", errors.New("Xray exited during startup")
			}
			lastReason = sanitizeXrayDiagnostic(err.Error())
		} else if missing := missingExpectedListener(owned, listeners); missing != "" {
			lastReason = missing
		} else if apiSpec.port > 0 {
			if probeAPI == nil {
				api := &xray.XrayAPI{}
				if initErr := api.InitForProcess(apiSpec.port, candidate); initErr != nil {
					if errors.Is(initErr, xray.ErrSocketOwnershipUnavailable) {
						return degradeWithoutOwnership()
					}
					lastReason = sanitizeXrayDiagnostic(initErr.Error())
				} else {
					probeAPI = api
				}
			}
			if probeAPI != nil {
				probeCtx, probeCancel := context.WithTimeout(deadlineCtx, time.Second)
				probeErr := probeAPI.ProbeReadOnly(probeCtx, apiSpec.hasStats, apiSpec.hasHandler, apiSpec.handlerTag)
				probeCancel()
				if !candidate.IsRunning() {
					return false, "", errors.New("Xray exited during startup")
				}
				if ctx.Err() != nil {
					return false, "", formatStartupFailure(ctx, lastReason)
				}
				if probeErr == nil {
					return false, "", nil
				}
				switch {
				case errors.Is(probeErr, xray.ErrSocketOwnershipUnavailable):
					return false, "", fmt.Errorf("Xray startup unverified: check local API networking and inspection permissions: %w", xray.ErrSocketOwnershipUnavailable)
				case errors.Is(probeErr, xray.ErrXrayEndpointOwnership):
					resetProbeAPI()
				}
				lastReason = xrayReadinessProbeReason(lastReason, probeErr)
			}
		} else {
			// Valid custom config without an API inbound: confirm stability after listeners bind.
			if err := waitXrayLiveness(deadlineCtx, candidate, done, 25*time.Millisecond); err != nil {
				return false, "", err
			}
			return false, "", nil
		}

		timer := time.NewTimer(delay)
		select {
		case <-done:
			timer.Stop()
			return false, "", errors.New("Xray exited during startup")
		case <-deadlineCtx.Done():
			timer.Stop()
			return false, "", formatStartupFailure(ctx, lastReason)
		case <-timer.C:
		}
		delay = min(delay*2, xrayStartupPollMax)
	}
}

func xrayReadinessProbeReason(previous string, err error) string {
	const ownershipUnproved = "API endpoint ownership could not be verified (check loopback NAT)"
	const probeFailed = "API readiness probe failed"
	if errors.Is(err, xray.ErrXrayEndpointOwnership) {
		return ownershipUnproved
	}
	switch code := status.Code(err); code {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
		// A locally generated status may carry no new evidence about the endpoint.
		if previous == ownershipUnproved {
			return previous
		}
	case codes.Unknown:
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if previous == ownershipUnproved {
				return previous
			}
		}
	default:
		return fmt.Sprintf("%s (%s)", probeFailed, code)
	}
	return probeFailed
}

func waitXrayLiveness(ctx context.Context, candidate *xray.Process, done <-chan struct{}, window time.Duration) error {
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case <-done:
		return errors.New("Xray exited during startup")
	case <-ctx.Done():
		return fmt.Errorf("Xray startup canceled: %w", ctx.Err())
	case <-timer.C:
		if !candidate.IsRunning() {
			return errors.New("Xray exited during startup")
		}
		return nil
	}
}

func formatStartupFailure(parentCtx context.Context, reason string) error {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return fmt.Errorf("Xray startup canceled: %w", parentCtx.Err())
	}
	return fmt.Errorf("Xray did not become ready within %s: %s", xrayStartupReadinessTimeout, sanitizeXrayDiagnostic(reason))
}

// sanitizeXrayDiagnostic returns a bounded, single-line message free of config or credential payloads.
func sanitizeXrayDiagnostic(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	lower := strings.ToLower(s)
	for _, sensitive := range []string{"password", "privatekey", "presharedkey", "secret", `"clients"`, `"id":`} {
		if strings.Contains(lower, sensitive) {
			return "Xray process failed (details redacted)"
		}
	}
	return common.CutText(s, 180)
}
