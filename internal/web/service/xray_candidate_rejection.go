package service

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var errXrayCandidateDeferred = errors.New("Xray candidate is still deferred after a failed apply")

// xrayRestoredCandidateRetries bounds how often a failed start may interrupt a recovered core.
const xrayRestoredCandidateRetries = 2

type xrayCandidateRejection struct {
	config        *xray.Config
	generation    uint64
	dependencies  [32]byte
	attempts      int
	retryAt       time.Time
	restored      bool
	environmental bool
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
		config: &snapshot, generation: generation, dependencies: dependencies,
		attempts: attempts, retryAt: now.Add(delay), restored: restored, environmental: environmental,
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
	return r.sameConfig(config, generation) && r.dependencies == xrayCandidateDependencies(config)
}

// File installation and TLS renewal can fix an unchanged database config.
// Hash only file metadata, without reading certificate keys or logging paths.
func xrayCandidateDependencies(config *xray.Config) [32]byte {
	sum := sha256.New()
	file := func(path string) {
		if path == "" {
			return
		}
		info, err := os.Stat(path)
		if err != nil {
			_, _ = fmt.Fprintf(sum, "%q unavailable\n", path)
		} else {
			_, _ = fmt.Fprintf(sum, "%q %d %d %d\n", path, info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
	}
	file(xray.GetBinaryPath())
	for _, ib := range config.InboundConfigs {
		var stream struct {
			TLSSettings struct {
				Certificates []struct {
					CertificateFile string
					KeyFile         string
				}
			}
		}
		if json.Unmarshal(ib.StreamSettings, &stream) != nil {
			continue
		}
		for _, cert := range stream.TLSSettings.Certificates {
			file(cert.CertificateFile)
			file(cert.KeyFile)
		}
	}
	var digest [32]byte
	sum.Sum(digest[:0])
	return digest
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
	s.heldBack = ""
}
