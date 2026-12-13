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

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var (
	xrayStartupReadinessTimeout = 5 * time.Second
	xrayStartupPollInitial      = 15 * time.Millisecond
	xrayStartupPollMax          = 100 * time.Millisecond
)

type xrayExpectedListener struct {
	tag      string
	listen   string
	port     uint16
	tcp      bool
	udp      bool
	v6Only   bool
	unixPath string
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
		listen := strings.TrimSpace(configListen(ib.Listen))
		if strings.HasPrefix(listen, "/") || strings.HasPrefix(listen, "@") {
			key := "unix:" + listen
			if _, ok := seen[key]; !ok {
				seen[key] = len(out)
				out = append(out, xrayExpectedListener{tag: ib.Tag, unixPath: listen})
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
		v6Only := streamV6Only(string(ib.StreamSettings))
		normListen := normalizeExpectedListen(listen)
		key := fmt.Sprintf("%s:%d:%t", normListen, ib.Port, v6Only)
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
			v6Only: v6Only,
		})
	}
	return out
}

func expectedStartupTransports(ib *xray.InboundConfig) transportBits {
	switch ib.Protocol {
	case "socks", "mixed":
		// Xray binds only TCP at startup for socks/mixed; UDP ASSOCIATE sockets open on demand.
		return transportTCP
	case "dokodemo-door":
		if n, ok := settingsField(string(ib.Settings), "network").(string); ok && n != "" {
			var bits transportBits
			for part := range strings.SplitSeq(n, ",") {
				switch strings.TrimSpace(strings.ToLower(part)) {
				case "tcp":
					bits |= transportTCP
				case "udp":
					bits |= transportUDP
				}
			}
			if bits != 0 {
				return bits
			}
		}
		return transportTCP
	default:
		return configTransports(ib)
	}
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
			if !hasOwnedUnixListener(owned, want.unixPath) {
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

func hasOwnedUnixListener(owned []xray.OwnedSocket, wantPath string) bool {
	cleaned := wantPath
	if strings.HasPrefix(wantPath, "/") {
		cleaned = filepath.Clean(wantPath)
	}
	for _, s := range owned {
		if s.Network != "unix" || !s.Listening {
			continue
		}
		if s.UnixPath == wantPath || s.UnixPath == cleaned {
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
			if lip.IsUnspecified() && (lip.Is4() || !want.v6Only) {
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
func (s *XrayService) verifyXrayStartup(ctx context.Context, candidate *xray.Process) error {
	if candidate == nil {
		return errors.New("Xray process did not start")
	}
	done := candidate.Done()
	pid := candidate.PID()
	if done == nil || pid <= 0 {
		return errors.New("Xray process did not start")
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, xrayStartupReadinessTimeout)
	defer cancel()

	cfg := candidate.GetConfig()
	apiSpec := parseXrayAPISpec(cfg)
	listeners := expectedXrayListeners(cfg)

	// Valid custom outbound-only configs have no API and no listeners to probe.
	if apiSpec.port == 0 && len(listeners) == 0 {
		return waitXrayLiveness(deadlineCtx, candidate, done, xrayStartupWindow)
	}

	delay := xrayStartupPollInitial
	lastReason := "waiting for child listeners"
	for {
		select {
		case <-done:
			return errors.New("Xray exited during startup")
		case <-deadlineCtx.Done():
			return formatStartupFailure(ctx, deadlineCtx, lastReason)
		default:
		}

		owned, err := xray.ProcessListeningSockets(pid)
		if err != nil {
			if !candidate.IsRunning() {
				return errors.New("Xray exited during startup")
			}
			if errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
				return fmt.Errorf("Xray startup unverified: %s", sanitizeXrayDiagnostic(err.Error()))
			}
			lastReason = sanitizeXrayDiagnostic(err.Error())
		} else if missing := missingExpectedListener(owned, listeners); missing != "" {
			lastReason = missing
		} else if apiSpec.port > 0 {
			probeErr := probeXrayAPIReadiness(deadlineCtx, candidate, apiSpec)
			if probeErr == nil {
				if !candidate.IsRunning() {
					return errors.New("Xray exited during startup")
				}
				return nil
			}
			if errors.Is(probeErr, xray.ErrXrayEndpointOwnership) {
				lastReason = "API endpoint is owned by a different process"
			} else if errors.Is(probeErr, xray.ErrSocketOwnershipUnavailable) {
				if !candidate.IsRunning() {
					return errors.New("Xray exited during startup")
				}
				return fmt.Errorf("Xray startup unverified: %s", sanitizeXrayDiagnostic(probeErr.Error()))
			} else {
				lastReason = "API readiness probe failed"
			}
		} else {
			// Valid custom config without an API inbound: confirm stability after listeners bind.
			if err := waitXrayLiveness(deadlineCtx, candidate, done, 25*time.Millisecond); err != nil {
				return err
			}
			return nil
		}

		timer := time.NewTimer(delay)
		select {
		case <-done:
			timer.Stop()
			return errors.New("Xray exited during startup")
		case <-deadlineCtx.Done():
			timer.Stop()
			return formatStartupFailure(ctx, deadlineCtx, lastReason)
		case <-timer.C:
		}
		delay = min(delay*2, xrayStartupPollMax)
	}
}

func probeXrayAPIReadiness(ctx context.Context, candidate *xray.Process, spec xrayAPISpec) error {
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	api := &xray.XrayAPI{}
	if err := api.InitForProcess(spec.port, candidate); err != nil {
		return err
	}
	defer api.Close()
	return api.ProbeReadOnly(probeCtx, spec.hasStats, spec.hasHandler, spec.handlerTag)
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

func formatStartupFailure(parentCtx, deadlineCtx context.Context, reason string) error {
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
	if len(s) > 180 {
		return s[:180]
	}
	return s
}
