package service

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/xtls/xray-core/common/platform"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// ErrXrayCandidateDeferred reports that an ordinary apply was deferred by retry admission.
var (
	ErrXrayCandidateDeferred = errors.New("Xray candidate is still deferred after a failed apply")
	errXrayCandidateDeferred = ErrXrayCandidateDeferred
	xrayNow                  = time.Now
)

type xrayPreBuildDeferredError struct {
	retryAt time.Time
}

func (e *xrayPreBuildDeferredError) Error() string { return ErrXrayCandidateDeferred.Error() }
func (e *xrayPreBuildDeferredError) Unwrap() error { return ErrXrayCandidateDeferred }

// XrayPreBuildDeferral returns the shared retry deadline when err is a cheap pre-build deferral.
func XrayPreBuildDeferral(err error) (time.Time, bool) {
	if deferred, ok := errors.AsType[*xrayPreBuildDeferredError](err); ok && deferred != nil {
		return deferred.retryAt, true
	}
	return time.Time{}, false
}

type xrayBuildFailureError struct {
	err error
}

func (e *xrayBuildFailureError) Error() string { return e.err.Error() }
func (e *xrayBuildFailureError) Unwrap() error { return e.err }

func isXrayBuildFailureError(err error) bool {
	_, ok := errors.AsType[*xrayBuildFailureError](err)
	return ok
}

// noteLocalXrayRevocation marks an unresolved local authorization revocation that must not cool down.
func noteLocalXrayRevocation(inbound *model.Inbound) {
	if inbound != nil && inbound.NodeID == nil && (inbound.Protocol != model.MTProto || mtprotoRoutesThroughXray(inbound)) {
		xrayState.noteLocalRevocation()
	}
}

// xrayRestoredCandidateRetries bounds how often a failed start may interrupt a recovered core.
const xrayRestoredCandidateRetries = 2

type xrayBuildFailureKind uint8

const (
	xrayBuildFailureConfig xrayBuildFailureKind = iota + 1
	xrayBuildFailureTransientDB
)

type xrayBuildFailure struct {
	kind         xrayBuildFailureKind
	generation   uint64
	configEpoch  uint64
	dependencies [32]byte
	attempts     int
	retryAt      time.Time
}

type xrayCandidateRejection struct {
	config        *xray.Config
	generation    uint64
	dependencies  [32]byte
	unscheduled   []string
	attempts      int
	retryAt       time.Time
	restored      bool
	environmental bool
}

func xrayRetryBackoffDelay(attempts int) time.Duration {
	return min((time.Second<<min(attempts, 6))+rand.N(time.Second), time.Minute)
}

func classifyXrayBuildFailure(err error) xrayBuildFailureKind {
	if retryableXrayRecoveryDBError(err) {
		return xrayBuildFailureTransientDB
	}
	return xrayBuildFailureConfig
}

func (s *xrayLifecycle) noteConfigChange() {
	s.mu.Lock()
	s.configEpoch++
	s.mu.Unlock()
}

func (s *xrayLifecycle) noteLocalRevocation() {
	s.mu.Lock()
	s.configEpoch++
	s.revocationGen++
	s.startupCanceled = true
	cancel := s.startupCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *xrayLifecycle) currentBuildState() (configEpoch, revocationGen uint64) {
	s.mu.RLock()
	configEpoch = s.configEpoch
	revocationGen = s.revocationGen
	s.mu.RUnlock()
	return configEpoch, revocationGen
}

func (s *xrayLifecycle) currentRevocationGen() uint64 {
	s.mu.RLock()
	gen := s.revocationGen
	s.mu.RUnlock()
	return gen
}

func (s *xrayLifecycle) clearRevocationUpTo(gen uint64) {
	s.mu.Lock()
	if gen > s.revocationClearedGen {
		s.revocationClearedGen = gen
	}
	s.mu.Unlock()
}

func (s *xrayLifecycle) hasUnresolvedRevocation(previous *xray.Process) bool {
	if previous == nil || !previous.IsRunning() {
		return false
	}
	s.mu.RLock()
	unresolved := s.revocationGen > s.revocationClearedGen
	s.mu.RUnlock()
	return unresolved
}

func (s *xrayLifecycle) urgentLifecycleState(previous *xray.Process) bool {
	if sessionCutoffFor(previous) {
		return true
	}
	running := previous != nil && previous.IsRunning()
	s.mu.RLock()
	launching := s.launching
	stopUnconfirmed := s.stopUnconfirmed
	urgent := s.unconfirmed || s.recovery != nil || (running && s.revocationGen > s.revocationClearedGen)
	s.mu.RUnlock()
	return urgent ||
		(launching != nil && launching.IsRunning()) ||
		(stopUnconfirmed != nil && stopUnconfirmed.IsRunning()) ||
		sessionCutoffFor(launching) ||
		sessionCutoffFor(stopUnconfirmed)
}

func (s *xrayLifecycle) deferBeforeBuild(generation uint64, now time.Time) (time.Time, bool) {
	s.mu.RLock()
	bf := s.buildFailure
	epoch := s.configEpoch
	s.mu.RUnlock()
	if bf == nil || !now.Before(bf.retryAt) || bf.generation != generation || bf.configEpoch != epoch {
		return time.Time{}, false
	}
	if bf.dependencies != xrayBaseDependencies() {
		return time.Time{}, false
	}
	return bf.retryAt, true
}

func (s *xrayLifecycle) recordBuildFailure(err error, generation, configEpoch uint64, now time.Time) {
	kind := classifyXrayBuildFailure(err)
	dependencies := xrayBaseDependencies()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configEpoch != configEpoch {
		return
	}
	attempts := 1
	if last := s.buildFailure; last != nil &&
		last.kind == kind &&
		last.generation == generation &&
		last.configEpoch == configEpoch &&
		last.dependencies == dependencies {
		attempts = min(last.attempts+1, 6)
	}
	s.buildFailure = &xrayBuildFailure{
		kind:         kind,
		generation:   generation,
		configEpoch:  configEpoch,
		dependencies: dependencies,
		attempts:     attempts,
		retryAt:      now.Add(xrayRetryBackoffDelay(attempts)),
	}
}

func (s *xrayLifecycle) clearBuildFailure() {
	s.mu.Lock()
	s.buildFailure = nil
	s.mu.Unlock()
}

func (s *xrayLifecycle) deferCandidate(config *xray.Config, generation uint64, keepServing bool, now time.Time) bool {
	s.mu.RLock()
	rejected := s.rejection
	s.mu.RUnlock()
	if !rejected.matches(config, generation) {
		return false
	}
	if now.Before(rejected.retryAt) {
		return true
	}
	// A restored core only spends a small retry budget on an environmental
	// start failure; a rejected candidate waits for remediation instead.
	if !rejected.restored || !keepServing {
		return false
	}
	if !rejected.environmental {
		return true
	}
	return rejected.attempts > xrayRestoredCandidateRetries
}

func cloneSafeAssetNames(names []string) []string {
	seen := map[string]struct{}{}
	for _, name := range names {
		if isSafeXrayAssetName(name) {
			seen[name] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (s *xrayLifecycle) rejectCandidate(config *xray.Config, generation uint64, restored, environmental bool, now time.Time) {
	s.rejectCandidateWithUnscheduled(config, generation, restored, environmental, nil, now)
}

func (s *xrayLifecycle) rejectCandidateWithUnscheduled(config *xray.Config, generation uint64, restored, environmental bool, unscheduled []string, now time.Time) {
	nextUnscheduled := cloneSafeAssetNames(unscheduled)
	s.mu.RLock()
	last := s.rejection
	s.mu.RUnlock()
	prevUnchanged := last != nil && last.matches(config, generation)
	if prevUnchanged && len(nextUnscheduled) == 0 && len(last.unscheduled) > 0 {
		nextUnscheduled = slices.Clone(last.unscheduled)
	}
	dependencies := xrayCandidateDependenciesWithUnscheduled(config, nextUnscheduled)
	s.mu.Lock()
	defer s.mu.Unlock()
	attempts := 1
	if cur := s.rejection; cur != nil && cur.sameConfig(config, generation) {
		if (cur == last && prevUnchanged) || cur.dependencies == xrayCandidateDependenciesWithUnscheduled(config, cur.unscheduled) {
			attempts = min(cur.attempts+1, 6)
			restored = restored || cur.restored
			if len(nextUnscheduled) == 0 && len(cur.unscheduled) > 0 {
				nextUnscheduled = slices.Clone(cur.unscheduled)
				dependencies = xrayCandidateDependenciesWithUnscheduled(config, nextUnscheduled)
			}
		}
	}
	// The builder owns this config. Keep a separate inbound slice because
	// runtime relay bookkeeping is allowed to update inbound metadata.
	snapshot := *config
	snapshot.InboundConfigs = slices.Clone(config.InboundConfigs)
	delay := xrayRetryBackoffDelay(attempts)
	s.rejection = &xrayCandidateRejection{
		config: &snapshot, generation: generation, dependencies: dependencies,
		unscheduled: nextUnscheduled, attempts: attempts, retryAt: now.Add(delay),
		restored: restored, environmental: environmental,
	}
}

func (r *xrayCandidateRejection) sameConfig(config *xray.Config, generation uint64) bool {
	if r == nil || r.generation != generation || !r.config.Equals(config) {
		return false
	}
	for i, ib := range config.InboundConfigs {
		prior := r.config.InboundConfigs[i]
		if ib.TuicRelay != prior.TuicRelay || ib.TuicInboundID != prior.TuicInboundID {
			return false
		}
	}
	return true
}

func (r *xrayCandidateRejection) matches(config *xray.Config, generation uint64) bool {
	return r.sameConfig(config, generation) && r.dependencies == xrayCandidateDependenciesWithUnscheduled(config, r.unscheduled)
}

// xrayAssetDirs lists where the core looks for an asset, its own asset folder first.
func xrayAssetDirs() []string {
	binary := xray.GetBinaryPath()
	dirs := []string{platform.NewEnvFlag(platform.AssetLocation).GetValue(func() string { return filepath.Dir(binary) })}
	if runtime.GOOS != "windows" {
		dirs = append(dirs, "/usr/local/share/xray", "/usr/share/xray", "/opt/share/xray")
	}
	return dirs
}

func xrayBaseDependencyPaths() (map[string]struct{}, func(string)) {
	binaryPath := xray.GetBinaryPath()
	if resolved, _, err := xray.ResolveExecutablePath(binaryPath); err == nil {
		binaryPath = resolved
	}
	paths := map[string]struct{}{binaryPath: {}}
	assetDirs := xrayAssetDirs()
	asset := xrayAssetPathAdder(paths, assetDirs)
	asset("geoip.dat")
	asset("geosite.dat")
	return paths, asset
}

func xrayAssetPathAdder(paths map[string]struct{}, dirs []string) func(string) {
	return func(name string) {
		if isSafeXrayAssetName(name) {
			for _, directory := range dirs {
				paths[filepath.Join(directory, name)] = struct{}{}
			}
		}
	}
}

func hashDependencyPaths(paths, geodataAssets map[string]struct{}) [32]byte {
	sum := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		info, err := os.Stat(path)
		if err != nil {
			_, _ = fmt.Fprintf(sum, "%q unavailable\n", path)
		} else {
			_, _ = fmt.Fprintf(sum, "%q %d %d %d\n", path, info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
	}
	// The core only needs these to exist: a refresh replaces a regular file with another
	// and leaves startup eligibility as it was.
	for _, path := range slices.Sorted(maps.Keys(geodataAssets)) {
		if _, ordinary := paths[path]; ordinary {
			continue
		}
		info, err := os.Stat(path)
		switch {
		case err != nil:
			_, _ = fmt.Fprintf(sum, "%q unavailable\n", path)
		case info.Mode().IsRegular():
			_, _ = fmt.Fprintf(sum, "%q regular\n", path)
		default:
			_, _ = fmt.Fprintf(sum, "%q nonregular\n", path)
		}
	}
	var digest [32]byte
	sum.Sum(digest[:0])
	return digest
}

func xrayBaseDependencies() [32]byte {
	paths, _ := xrayBaseDependencyPaths()
	return hashDependencyPaths(paths, nil)
}

// File installation and TLS renewal can fix an unchanged database config.
// Hash only file metadata, without reading certificate keys or logging paths.
func xrayCandidateDependencies(config *xray.Config) [32]byte {
	return xrayCandidateDependenciesWithUnscheduled(config, nil)
}

func xrayCandidateDependenciesWithUnscheduled(config *xray.Config, unscheduled []string) [32]byte {
	paths, asset := xrayBaseDependencyPaths()
	scanXrayConfigFiles(config, paths, func(name string, _ bool) { asset(name) })
	presenceOnly := map[string]struct{}{}
	addPresence := xrayAssetPathAdder(presenceOnly, xrayAssetDirs())
	visitScheduledGeofiles(config, addPresence)
	for _, name := range unscheduled {
		addPresence(name)
	}
	return hashDependencyPaths(paths, presenceOnly)
}

// scanXrayConfigFiles finds ordinary certificate and geo database dependencies. A database is
// shipped when a geoip: or geosite: rule implies it: every build carries those two.
func scanXrayConfigFiles(config *xray.Config, paths map[string]struct{}, asset func(name string, shipped bool)) {
	if config == nil {
		return
	}
	scan := func(raw []byte) {
		var value any
		if json.Unmarshal(raw, &value) == nil {
			collectXrayCandidateFiles(value, paths, asset)
		}
	}
	for _, raw := range [][]byte{config.RouterConfig, config.DNSConfig, config.Transport, config.OutboundConfigs} {
		scan(raw)
	}
	for _, inbound := range config.InboundConfigs {
		scan(inbound.StreamSettings)
		// domainsExcluded and ipsExcluded take the same geo tokens as a routing rule.
		scan(inbound.Sniffing)
	}
}

func collectXrayCandidateFiles(value any, paths map[string]struct{}, asset func(name string, shipped bool)) {
	switch value := value.(type) {
	case map[string]any:
		for name, field := range value {
			// DNS hosts carry their domain rule in the key.
			collectXrayCandidateFiles(name, paths, asset)
			switch strings.ToLower(name) {
			case "certificatefile", "keyfile":
				if path, ok := field.(string); ok && path != "" {
					paths[path] = struct{}{}
				}
			default:
				collectXrayCandidateFiles(field, paths, asset)
			}
		}
	case []any:
		for _, entry := range value {
			collectXrayCandidateFiles(entry, paths, asset)
		}
	case string:
		prefix, rule, found := strings.Cut(value, ":")
		if !found {
			return
		}
		// The core strips any leading "!" of an ip rule before it reads the prefix.
		switch strings.ToLower(strings.TrimLeft(prefix, "!")) {
		case "ext", "ext-ip", "ext-domain", "ext-site":
			if name, _, ok := strings.Cut(rule, ":"); ok {
				asset(name, false)
			}
		case "geoip":
			asset("geoip.dat", true)
		case "geosite":
			asset("geosite.dat", true)
		}
	}
}

func (s *xrayLifecycle) protectRecoveredCore(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rejection != nil && s.rejection.generation == generation {
		copy := *s.rejection
		copy.restored = true
		s.rejection = &copy
	}
}

func (s *xrayLifecycle) clearCandidateRejection() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejection = nil
	s.buildFailure = nil
	// An accepted candidate refutes only the mismatch cause; ownership,
	// TUIC, unreaped, unconfirmed, and recovery causes keep their own slots.
	s.causes.mismatch = ""
}
