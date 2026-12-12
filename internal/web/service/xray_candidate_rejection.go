package service

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/xtls/xray-core/common/platform"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// ErrXrayCandidateDeferred reports that an automatic Xray apply was deferred by shared retry admission.
var ErrXrayCandidateDeferred = errors.New("Xray candidate is still deferred after a failed apply")

var errXrayCandidateDeferred = ErrXrayCandidateDeferred

// xrayRestoredCandidateRetries bounds how often a failed start may interrupt a recovered core.
const xrayRestoredCandidateRetries = 2

type xrayRejectionKind uint8

const (
	xrayRejectionCandidate xrayRejectionKind = iota
	xrayRejectionConfigBuild
	xrayRejectionDBTransient
)

type xrayCandidateRejection struct {
	kind          xrayRejectionKind
	config        *xray.Config
	generation    uint64
	dependencies  [32]byte
	attempts      int
	retryAt       time.Time
	restored      bool
	environmental bool
}

func (s *xrayLifecycle) deferBeforeBuild(generation uint64, now time.Time) bool {
	s.mu.RLock()
	rejected := s.rejection
	s.mu.RUnlock()
	if rejected == nil || rejected.config != nil || rejected.generation != generation || !now.Before(rejected.retryAt) {
		return false
	}
	return rejected.dependencies == xrayCandidateDependencies(nil)
}

func (s *xrayLifecycle) rejectBuildFailure(err error, generation uint64, now time.Time) {
	kind := xrayRejectionConfigBuild
	if retryableXrayRecoveryDBError(err) {
		kind = xrayRejectionDBTransient
	}
	dependencies := xrayCandidateDependencies(nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	attempts := 1
	if last := s.rejection; last != nil && last.config == nil &&
		last.kind == kind && last.generation == generation && last.dependencies == dependencies {
		attempts = min(last.attempts+1, 6)
	}
	delay := min((time.Second<<attempts)+rand.N(time.Second), time.Minute)
	s.rejection = &xrayCandidateRejection{
		kind: kind, generation: generation, dependencies: dependencies,
		attempts: attempts, retryAt: now.Add(delay),
	}
}

// HasRetryAdmissionBackoff reports whether shared retry admission currently tracks
// an active rejection backoff without a pending crash recovery.
func (s *XrayService) HasRetryAdmissionBackoff() bool {
	xrayState.mu.RLock()
	defer xrayState.mu.RUnlock()
	return xrayState.rejection != nil && xrayState.recovery == nil
}

func (s *xrayLifecycle) deferCandidate(config *xray.Config, generation uint64, keepServing bool, now time.Time) bool {
	if config == nil {
		return false
	}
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

func (s *xrayLifecycle) rejectCandidate(config *xray.Config, generation uint64, restored, environmental bool, now time.Time) {
	dependencies := xrayCandidateDependencies(config)
	s.mu.Lock()
	defer s.mu.Unlock()
	attempts := 1
	if last := s.rejection; last.sameConfig(config, generation) && last.dependencies == dependencies {
		attempts = min(last.attempts+1, 6)
		restored = restored || last.restored
	}
	// The builder owns this config. Keep a separate inbound slice because
	// runtime relay bookkeeping is allowed to update inbound metadata.
	snapshot := *config
	snapshot.InboundConfigs = slices.Clone(config.InboundConfigs)
	delay := min((time.Second<<attempts)+rand.N(time.Second), time.Minute)
	s.rejection = &xrayCandidateRejection{
		kind: xrayRejectionCandidate, config: &snapshot, generation: generation, dependencies: dependencies,
		attempts: attempts, retryAt: now.Add(delay), restored: restored, environmental: environmental,
	}
}

func (r *xrayCandidateRejection) sameConfig(config *xray.Config, generation uint64) bool {
	if r == nil || r.config == nil || config == nil || r.generation != generation || !r.config.Equals(config) {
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
	if r == nil || r.config == nil || config == nil {
		return false
	}
	return r.sameConfig(config, generation) && r.dependencies == xrayCandidateDependencies(config)
}

// File installation and TLS renewal can fix an unchanged database config.
// Hash only file metadata, without reading certificate keys or logging paths.
func xrayCandidateDependencies(config *xray.Config) [32]byte {
	binary := xray.GetBinaryPath()
	paths := map[string]struct{}{binary: {}}
	assetDir := platform.NewEnvFlag(platform.AssetLocation).GetValue(func() string { return filepath.Dir(binary) })
	assetDirs := []string{assetDir}
	if runtime.GOOS != "windows" {
		assetDirs = append(assetDirs, "/usr/local/share/xray", "/usr/share/xray", "/opt/share/xray")
	}
	asset := func(name string) {
		if name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:") {
			for _, directory := range assetDirs {
				paths[filepath.Join(directory, name)] = struct{}{}
			}
		}
	}
	asset("geoip.dat")
	asset("geosite.dat")
	if config != nil {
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
		}
	}
	sum := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		info, err := os.Stat(path)
		if err != nil {
			_, _ = fmt.Fprintf(sum, "%q unavailable\n", path)
		} else {
			_, _ = fmt.Fprintf(sum, "%q %d %d %d\n", path, info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
	}
	var digest [32]byte
	sum.Sum(digest[:0])
	return digest
}

func collectXrayCandidateFiles(value any, paths map[string]struct{}, asset func(string)) {
	switch value := value.(type) {
	case map[string]any:
		for name, field := range value {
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
		switch strings.ToLower(prefix) {
		case "ext", "ext-ip", "ext-domain", "ext-site":
			if name, _, ok := strings.Cut(rule, ":"); ok {
				asset(name)
			}
		}
	}
}

func (s *xrayLifecycle) protectRecoveredCore(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rejection != nil && s.rejection.config != nil && s.rejection.generation == generation {
		copy := *s.rejection
		copy.restored = true
		s.rejection = &copy
	}
}

func (s *xrayLifecycle) clearCandidateRejection() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejection = nil
	s.heldBack = ""
}
