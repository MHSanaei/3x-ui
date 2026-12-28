package tsubasa

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Controller reconciles one opt-in local external core. Callers must supply a
// private runtime root and the administrator's trusted absolute executable path.
// It deliberately has no database or frontend dependencies.
type Controller struct {
	mu             sync.Mutex
	root           string
	manager        Manager
	prepared       *Prepared
	fingerprint    [32]byte
	generation     string
	startedAt      time.Time
	identity       ProcessIdentity
	probe          func(context.Context, *Prepared) error
	preflight      func(Config) error
	transportReady func(Config, int) error
	resolveBinary  func(string) (string, error)
	verifyVersion  func(context.Context, string) error
}

func NewController(privateRoot string) *Controller {
	return &Controller{root: privateRoot, probe: waitReady, preflight: checkHostPrerequisites, transportReady: checkStartedTransport, resolveBinary: ResolveTrustedBinary, verifyVersion: checkBinaryVersion}
}

func waitReady(ctx context.Context, p *Prepared) error {
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", p.SocketPath)
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/v1/about", nil)
		if e != nil {
			return e
		}
		resp, e := client.Do(req)
		if e == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Tsubasa control socket did not become ready: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// Reconcile derives enabled, unexpired peers and converges on a single
// interface. Only changes restart the external process; a failed replacement
// is closed rather than silently serving a revoked client. A nil active roster
// always stops the process. It does not start anything if validation fails.
func (c *Controller) Reconcile(ctx context.Context, d InboundDraft, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if runtime.GOOS != "linux" {
		return errors.New("Tsubasa sidecar requires Linux")
	}
	cfg, on, e := ConfigForInbound(d, now)
	if e != nil {
		_ = c.stopLocked(ctx)
		return e
	}
	if !on {
		return c.stopLocked(ctx)
	}
	resolved, e := c.resolveBinary(cfg.Binary)
	if e != nil {
		_ = c.stopLocked(ctx)
		return e
	}
	cfg.Binary = resolved
	b, e := json.Marshal(cfg)
	if e != nil {
		return errors.New("could not encode Tsubasa configuration")
	}
	fp := sha256.Sum256(b)
	if c.manager.Running() && fp == c.fingerprint {
		healthCtx, cancel := context.WithTimeout(ctx, time.Second)
		e = c.probe(healthCtx, c.prepared)
		cancel()
		if e == nil {
			e = c.transportReady(cfg, c.manager.pid())
		}
		if e == nil {
			return nil
		}
		// The process may be alive without a usable control socket. Stop it
		// before a fresh attempt rather than preserving an unhealthy listener.
		if e = c.stopLocked(ctx); e != nil {
			return e
		}
	}
	if !filepath.IsAbs(c.root) {
		_ = c.stopLocked(ctx)
		return errors.New("Tsubasa runtime root must be an absolute private directory")
	}
	if e = os.MkdirAll(c.root, 0o700); e != nil {
		return e
	}
	st, e := os.Stat(c.root)
	if e != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return errors.New("Tsubasa runtime root must be a private directory")
	}
	p, e := Prepare(c.root, cfg)
	if e != nil {
		_ = c.stopLocked(ctx)
		return e
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	e = c.verifyVersion(checkCtx, cfg.Binary)
	if e == nil {
		e = p.Check(checkCtx)
	}
	cancel()
	if e != nil {
		_ = p.Close()
		_ = c.stopLocked(ctx)
		return e
	}
	if e = c.stopLocked(ctx); e != nil {
		_ = p.Close()
		return e
	}
	if e = c.preflight(cfg); e != nil {
		_ = p.Close()
		return e
	}
	generation, err := uuid.NewRandom()
	if err != nil {
		_ = p.Close()
		return errors.New("could not create Tsubasa process generation")
	}
	startedAt := time.Now().UTC()
	if e = c.manager.Start(ctx, p); e != nil {
		_ = p.Close()
		return e
	}
	c.prepared = p
	c.fingerprint = fp
	readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	childDone := c.manager.doneSignal()
	go func() {
		select {
		case <-childDone:
			cancel()
		case <-readyCtx.Done():
		}
	}()
	if e = c.probe(readyCtx, p); e != nil {
		_ = c.stopLocked(context.Background())
		return e
	}
	if e = waitStartedTransport(readyCtx, cfg, &c.manager, c.transportReady); e != nil {
		_ = c.stopLocked(context.Background())
		return e
	}
	if !c.manager.Running() {
		_ = c.stopLocked(context.Background())
		return errors.New("Tsubasa process exited before readiness")
	}
	identity, err := readOwnedProcessIdentity(c.manager.pid())
	if err != nil || !c.manager.Running() {
		_ = c.stopLocked(context.Background())
		return errors.New("could not establish owned Tsubasa process identity")
	}
	c.generation, c.startedAt, c.identity = generation.String(), startedAt, identity
	if !c.manager.markReady(c.generation) {
		_ = c.stopLocked(context.Background())
		return errors.New("Tsubasa process exited before readiness")
	}
	return nil
}

func (c *Controller) stopLocked(ctx context.Context) error {
	e := c.manager.Stop(ctx)
	if c.prepared != nil && !c.manager.Running() {
		closeErr := c.prepared.Close()
		c.prepared = nil
		c.fingerprint = [32]byte{}
		if e == nil {
			e = closeErr
		}
	}
	if !c.manager.Running() {
		c.generation = ""
		c.startedAt = time.Time{}
		c.identity = ProcessIdentity{}
	}
	return e
}

func (c *Controller) Stop(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopLocked(ctx)
}
func (c *Controller) Running() bool { return c.manager.Running() }

// ReadyGeneration is the lock-free, ready owned generation, or empty when unconfirmed.
// Never attribute old samples to a replacement before persisting its generation.
func (c *Controller) ReadyGeneration() string { return c.manager.readyGeneration() }

func (c *Controller) Ready() bool { return c.ReadyGeneration() != "" }

// Upstream opens control before wire listeners; wait within the readiness deadline.
// A control response alone does not prove transport or range availability.
func waitStartedTransport(ctx context.Context, cfg Config, manager *Manager, check func(Config, int) error) error {
	for {
		err := check(cfg, manager.pid())
		if err == nil {
			return nil
		}
		if !manager.Running() {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// MatchesConfig fails closed during reconciliation and compares the resolved active configuration.
// It neither runs the binary nor touches the network.
func (c *Controller) MatchesConfig(d InboundDraft, now time.Time) bool {
	if !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	if c.prepared == nil || c.generation == "" || c.ReadyGeneration() != c.generation || !c.manager.Running() {
		return false
	}
	cfg, on, err := ConfigForInbound(d, now)
	if err != nil || !on {
		return false
	}
	cfg.Binary, err = c.resolveBinary(cfg.Binary)
	if err != nil {
		return false
	}
	b, err := json.Marshal(cfg)
	return err == nil && sha256.Sum256(b) == c.fingerprint
}

// checkHostPrerequisites only checks an administrator-configured host and probes advanced ports.
// It never creates TUN devices or changes routes.
func checkHostPrerequisites(cfg Config) error {
	st, err := os.Stat(cfg.Binary)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 || st.Mode().Perm()&0o022 != 0 {
		return errors.New("Tsubasa binary must be a trusted executable not writable by group or others")
	}
	tun, err := os.Stat("/dev/net/tun")
	if err != nil || tun.Mode()&os.ModeCharDevice == 0 {
		return errors.New("Tsubasa requires an administrator-provided /dev/net/tun device")
	}
	// Stop any prior owned tunnel before calling this function; an overlapping
	// pre-existing interface then belongs to another service and is a conflict.
	p, err := netip.ParsePrefix(cfg.TunnelAddress)
	if err != nil {
		return errors.New("invalid Tsubasa subnet")
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return errors.New("cannot inspect host addresses for Tsubasa subnet conflicts")
	}
	if err := checkNetworkConflicts(p, cfg.Link, addresses); err != nil {
		return err
	}
	if err := checkIPv6Prerequisites(cfg, addresses); err != nil {
		return err
	}
	return checkTransportPrerequisites(cfg)
}

func checkNetworkConflicts(p netip.Prefix, link *LinkOptions, addresses []net.Addr) error {
	pinned, hasPinned := link.PinnedIPv4()
	for _, addr := range addresses {
		q, e := netip.ParsePrefix(addr.String())
		if e != nil {
			continue
		}
		if hasPinned && pinned == q.Addr().Unmap() {
			return errors.New("Tsubasa QUIC fallback must not match a local interface address")
		}
		if p.Overlaps(q) {
			return errors.New("Tsubasa subnet overlaps an existing network interface")
		}
	}
	return nil
}

// Allow compatible patches of the tested 313 release series, not unknown
// protocol generations. Each actual start still requires successful config
// validation, host preflight and control-socket readiness checks.
func checkBinaryVersion(ctx context.Context, binary string) error {
	cmd := exec.CommandContext(ctx, binary, "-version")
	cmd.Env = cleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return errors.New("could not verify Tsubasa version")
	}
	return validateBinaryVersionOutput(string(out))
}

func validateBinaryVersionOutput(output string) error {
	unsupported := errors.New("unsupported Tsubasa executable version; requires 313.33 or later in the 313 series with wire protocol 2")
	// Upstream reports one line: tsubasa-tun 313.33 (wire protocol 2;
	// go1.27.5 linux/amd64; fec avx2). Build/FEC metadata may vary.
	line := strings.TrimSuffix(strings.TrimSuffix(output, "\n"), "\r")
	prefix, metadata, ok := strings.Cut(line, " (")
	if !ok || strings.ContainsAny(line, "\r\n") || !strings.HasSuffix(metadata, ")") {
		return unsupported
	}
	patch, ok := strings.CutPrefix(prefix, "tsubasa-tun 313.")
	if !ok {
		return unsupported
	}
	n, err := strconv.ParseUint(patch, 10, 32)
	if err != nil || n < 33 || strconv.FormatUint(n, 10) != patch {
		return unsupported
	}
	metadata = strings.TrimSuffix(metadata, ")")
	wire, build, ok := strings.Cut(metadata, "; ")
	if !ok || wire != "wire protocol 2" || strings.TrimSpace(build) == "" || strings.ContainsAny(build, "()") {
		return unsupported
	}
	return nil
}
