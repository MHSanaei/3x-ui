package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/openvpn"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
	webruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var (
	lock                 sync.Mutex
	isNeedXrayReconcile  atomic.Bool
	pendingXrayRestart   atomic.Pointer[XrayOrigin] // First trigger in the pending restart batch
	xrayApplySeq         atomic.Uint64              // Advances before each locked config build or stop
	xrayLastCompletedSeq atomic.Uint64              // Highest apply seq that completed or stopped
	isManuallyStopped    atomic.Bool                // Indicates that Xray was stopped manually from the panel
	xrayState            xrayLifecycle
)

type xrayLifecycle struct {
	mu                   sync.RWMutex
	process              *xray.Process
	launching            *xray.Process // child being verified or awaiting confirmed reap
	stopUnconfirmed      *xray.Process // previously published child whose stop has not been reaped
	result               string
	lastErr              error
	recovery             *xrayRecoveryCandidate
	rejection            *xrayCandidateRejection
	buildFailure         *xrayBuildFailure
	configEpoch          uint64
	revocationGen        uint64
	revocationClearedGen uint64
	unconfirmed          bool
	causes               heldBackCauses
	// ownershipUnverified gates API use until a verified promotion replaces it.
	ownershipUnverified bool
	startupCancel       context.CancelFunc
	startupCanceled     bool
	// A recovery launch restores a config from before a removal, so the removal cancels it.
	startupRestoresPrior bool
	stopSeq              uint64
}

// heldBackCauses keeps independent held-back reasons apart: each slot is
// cleared only by the transition that resolves that cause.
type heldBackCauses struct {
	mismatch    string
	unconfirmed string
	unreaped    string
	recovery    string
	ownership   string
	tuic        string
}

type heldBackState struct {
	causes              heldBackCauses
	ownershipUnverified bool
}

func (s *xrayLifecycle) snapshotHeldBack() heldBackState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return heldBackState{causes: s.causes, ownershipUnverified: s.ownershipUnverified}
}

func (s *xrayLifecycle) restoreHeldBack(state heldBackState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.causes = state.causes
	s.ownershipUnverified = state.ownershipUnverified
}

type xrayLaunchAuthority struct {
	stopSeq       uint64
	generation    uint64
	dropGen       uint64
	revocationGen uint64
	checkDrop     bool
	checkRevoke   bool
	recovery      bool
}

func (s *xrayLifecycle) snapshot() (*xray.Process, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.process, s.result
}

func (s *xrayLifecycle) lastError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErr
}

func (s *xrayLifecycle) replace(process *xray.Process) {
	s.mu.Lock()
	prev := s.process
	s.process = process
	if s.launching == process {
		s.launching = nil
	}
	s.stopUnconfirmed = nil
	s.result = ""
	s.lastErr = nil
	s.recovery = nil
	s.unconfirmed = false
	s.causes = heldBackCauses{}
	s.ownershipUnverified = false
	s.mu.Unlock()
	if prev != nil && prev != process {
		prev.Retire()
		webruntime.RetireLocalAPI(prev)
		retireServiceReadAPI(prev)
	}
}

func (s *xrayLifecycle) setLaunching(process *xray.Process) {
	s.mu.Lock()
	s.launching = process
	s.mu.Unlock()
}

func (s *xrayLifecycle) launchingProcess() *xray.Process {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.launching
}

func (s *xrayLifecycle) stopUnconfirmedProcess() *xray.Process {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stopUnconfirmed
}

// xrayUnreapedStopReason names an unconfirmed stop without claiming a config
// apply failure; a specific reap site may later replace it with a narrower cause.
const xrayUnreapedStopReason = "Xray process has not exited after the stop request"

func (s *xrayLifecycle) markStopUnconfirmed(process *xray.Process) {
	if process == nil || !process.IsRunning() {
		return
	}
	s.mu.Lock()
	if process.IsRunning() {
		s.stopUnconfirmed = process
		s.causes.unreaped = xrayUnreapedStopReason
	}
	s.mu.Unlock()
}

func (s *xrayLifecycle) clearStopUnconfirmed(process *xray.Process) {
	if process == nil || process.IsRunning() {
		return
	}
	s.mu.Lock()
	if s.stopUnconfirmed == process && !process.IsRunning() {
		s.stopUnconfirmed = nil
		// Only the generic cause is cleared here; a reap site's narrower cause
		// keeps its own lifecycle.
		if s.causes.unreaped == xrayUnreapedStopReason {
			s.causes.unreaped = ""
		}
	}
	s.mu.Unlock()
}

func (s *xrayLifecycle) hasUnreapedStop() bool {
	s.mu.RLock()
	child := s.stopUnconfirmed
	s.mu.RUnlock()
	return child != nil && child.IsRunning()
}

func (s *xrayLifecycle) isOwnershipUnverified() bool {
	s.mu.RLock()
	v := s.ownershipUnverified
	s.mu.RUnlock()
	return v
}

func (s *xrayLifecycle) hasUnreapedChild() bool {
	s.mu.RLock()
	launching, unconfirmedStop := s.launching, s.stopUnconfirmed
	s.mu.RUnlock()
	return (launching != nil && launching.IsRunning()) || (unconfirmedStop != nil && unconfirmedStop.IsRunning())
}

func (s *xrayLifecycle) clearLaunching(process *xray.Process) {
	if process == nil || process.IsRunning() {
		return
	}
	s.mu.Lock()
	if s.launching == process && !process.IsRunning() {
		s.launching = nil
	}
	s.mu.Unlock()
}

// checkLaunchAuthorityLocked validates all authority barriers under sessionDropMu -> s.mu.
func (s *xrayLifecycle) checkLaunchAuthorityLocked(auth xrayLaunchAuthority) error {
	if isManuallyStopped.Load() || s.stopSeq != auth.stopSeq {
		return ErrXrayNotRunning
	}
	if databaseRestoring() {
		return ErrDatabaseRestoring
	}
	if database.ConnectionGeneration() != auth.generation {
		if auth.recovery {
			return errXrayRecoveryStale
		}
		return ErrDatabaseRestoring
	}
	if auth.recovery {
		dropGen := sessionDropRequestedGen.Load()
		if pendingXraySessionDrop.Load() || (dropGen != 0 && sessionDropStillUncoveredLocked(dropGen)) {
			return errXrayRecoveryStale
		}
		if auth.checkRevoke && s.revocationGen > auth.revocationGen {
			return errXrayRecoveryStale
		}
		return nil
	}
	if (auth.checkDrop && sessionDropRequestedGen.Load() > auth.dropGen) ||
		(auth.checkRevoke && s.revocationGen > auth.revocationGen) {
		return errXrayAuthorityChanged
	}
	return nil
}

// tryPromoteLaunching atomically validates identity, liveness, authority, and ctx before publishing.
func (s *xrayLifecycle) tryPromoteLaunching(ctx context.Context, candidate *xray.Process, auth xrayLaunchAuthority, ownershipUnverified bool, ownershipReason string) error {
	sessionDropMu.Lock()
	s.mu.Lock()
	if s.launching != candidate || candidate == nil || !candidate.IsRunning() {
		s.mu.Unlock()
		sessionDropMu.Unlock()
		return errors.New("Xray exited during startup")
	}
	if err := s.checkLaunchAuthorityLocked(auth); err != nil {
		s.mu.Unlock()
		sessionDropMu.Unlock()
		return err
	}
	if s.startupCanceled {
		s.mu.Unlock()
		sessionDropMu.Unlock()
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		sessionDropMu.Unlock()
		return err
	}
	if err := serverContextErr(); err != nil {
		s.mu.Unlock()
		sessionDropMu.Unlock()
		return err
	}
	prev := s.process
	s.process = candidate
	s.launching = nil
	s.stopUnconfirmed = nil
	s.result = ""
	s.lastErr = nil
	s.recovery = nil
	s.unconfirmed = false
	s.ownershipUnverified = ownershipUnverified
	// Promotion replaces the serving process, so every prior cause is resolved;
	// only an unverified promotion carries its ownership cause forward.
	s.causes = heldBackCauses{}
	if ownershipUnverified {
		s.causes.ownership = ownershipReason
	}
	s.mu.Unlock()
	sessionDropMu.Unlock()
	if prev != nil && prev != candidate {
		prev.Retire()
		webruntime.RetireLocalAPI(prev)
		retireServiceReadAPI(prev)
	}
	return nil
}

func (s *xrayLifecycle) classifyCanceledAuthority(auth xrayLaunchAuthority) error {
	sessionDropMu.Lock()
	s.mu.Lock()
	err := s.checkLaunchAuthorityLocked(auth)
	s.mu.Unlock()
	sessionDropMu.Unlock()
	return err
}

// tryBeginRestart serializes stopSeq/manual-stop checking with clearing isManuallyStopped.
func (s *xrayLifecycle) tryBeginRestart(isForce bool, startStopSeq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isForce && s.stopSeq != startStopSeq {
		return false
	}
	if !isForce && isManuallyStopped.Load() {
		return false
	}
	isManuallyStopped.Store(false)
	return true
}

func (s *xrayLifecycle) recordFailedLaunch(process *xray.Process, err error) {
	diag := ""
	if process != nil {
		diag = sanitizeXrayDiagnostic(process.GetResult())
	}
	if diag == "" && err != nil {
		diag = sanitizeXrayDiagnostic(err.Error())
	}
	s.mu.Lock()
	if s.process == nil || !s.process.IsRunning() {
		s.result = diag
		s.lastErr = err
		// This candidate got past the checks, so an older refusal no longer says why Xray is down.
		s.causes.mismatch = ""
	}
	s.mu.Unlock()
}

func (s *xrayLifecycle) beginStartupContext(parent context.Context, restoresPrior bool) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.startupCancel = cancel
	s.startupCanceled = false
	s.startupRestoresPrior = restoresPrior
	s.mu.Unlock()
	return ctx, func() {
		s.mu.Lock()
		s.startupCancel = nil
		s.startupCanceled = false
		s.startupRestoresPrior = false
		s.mu.Unlock()
		cancel()
	}
}

func (s *xrayLifecycle) cancelStartup() {
	s.mu.Lock()
	s.startupCanceled = true
	cancel := s.startupCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelStartupForRemoval leaves a normal launch running: it takes the removal over its own
// API before it is published. Starting over on every removal never finished under a stream.
func (s *xrayLifecycle) cancelStartupForRemoval() {
	s.mu.Lock()
	if !s.startupRestoresPrior {
		s.mu.Unlock()
		return
	}
	s.startupCanceled = true
	cancel := s.startupCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *xrayLifecycle) requestStop() uint64 {
	s.mu.Lock()
	s.stopSeq++
	seq := s.stopSeq
	isManuallyStopped.Store(true)
	s.startupCanceled = true
	cancel := s.startupCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return seq
}

func (s *xrayLifecycle) currentStopSeq() uint64 {
	s.mu.RLock()
	seq := s.stopSeq
	s.mu.RUnlock()
	return seq
}

func (s *xrayLifecycle) activeCleanupProcess() *xray.Process {
	s.mu.RLock()
	unconfirmedStop, proc, launching := s.stopUnconfirmed, s.process, s.launching
	s.mu.RUnlock()
	if unconfirmedStop != nil && unconfirmedStop.IsRunning() {
		return unconfirmedStop
	}
	if proc != nil && proc.IsRunning() {
		return proc
	}
	if launching != nil && launching.IsRunning() {
		return launching
	}
	return proc
}

func (s *xrayLifecycle) hotStateUnconfirmed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.unconfirmed
}

func (s *xrayLifecycle) markHotStateUnconfirmed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unconfirmed = true
	s.causes.unconfirmed = "hot apply did not confirm the running configuration"
}

func (s *xrayLifecycle) pendingRecovery() *xrayRecoveryCandidate {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.recovery
}

func (s *xrayLifecycle) setPendingRecovery(candidate *xrayRecoveryCandidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if candidate != nil {
		s.causes.recovery = xrayRecoveryPendingReason
	} else {
		s.causes.recovery = ""
	}
	s.recovery = candidate
}

func (s *xrayLifecycle) setMismatchCause(reason string) {
	s.mu.Lock()
	s.causes.mismatch = reason
	s.mu.Unlock()
}

func (s *xrayLifecycle) clearMismatchCause() {
	s.setMismatchCause("")
}

func (s *xrayLifecycle) setTuicCause(reason string) {
	s.mu.Lock()
	s.causes.tuic = reason
	s.mu.Unlock()
}

func (s *xrayLifecycle) clearTuicCause() {
	s.setTuicCause("")
}

const xrayTuicRepairFailureReason = "Xray is running, but a TUIC relay is not ready"

// registerTuicRepairFailure records a failed relay repair without replacing
// an existing TUIC report, whose wording names how the relay degraded.
func (s *xrayLifecycle) registerTuicRepairFailure() {
	s.mu.Lock()
	if s.causes.tuic == "" {
		s.causes.tuic = xrayTuicRepairFailureReason
	}
	s.mu.Unlock()
}

func (s *xrayLifecycle) setOwnershipCause(reason string) {
	s.mu.Lock()
	s.causes.ownership = reason
	s.mu.Unlock()
}

func (s *xrayLifecycle) setUnreapedCause(reason string) {
	s.mu.Lock()
	s.causes.unreaped = reason
	s.mu.Unlock()
}

func (s *xrayLifecycle) clearUnreapedCause() {
	s.setUnreapedCause("")
}

// heldBackReason composes every unresolved cause in a fixed order; a single
// unresolved cause therefore reads exactly as that cause was recorded.
func (s *xrayLifecycle) heldBackReason() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return joinXrayReasons(
		s.causes.mismatch, s.causes.unconfirmed, s.causes.unreaped,
		s.causes.recovery, s.causes.ownership, s.causes.tuic,
	)
}

func (s *xrayLifecycle) mismatchReason() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.causes.mismatch
}

func joinXrayReasons(reasons ...string) string {
	return strings.Join(slices.DeleteFunc(reasons, func(reason string) bool { return reason == "" }), "; ")
}

// clearConfirmedApplyCauses drops only what a confirmed apply refutes: the
// mismatch and TUIC causes. Ownership and unreaped causes survive it.
func (s *xrayLifecycle) clearConfirmedApplyCauses() {
	s.mu.Lock()
	s.causes.mismatch = ""
	s.causes.tuic = ""
	s.mu.Unlock()
}

func (s *xrayLifecycle) storeResult(process *xray.Process, result string) {
	s.mu.Lock()
	if s.process == process && s.result == "" {
		s.result = result
	}
	s.mu.Unlock()
}

func currentXrayProcess() *xray.Process {
	process, _ := xrayState.snapshot()
	return process
}

// idleOnlineState holds online clients while no core of this panel has started: nodes and sidecars report
// theirs without one.
var idleOnlineState = xray.NewProcess(nil)

// onlineState is the process whose online clients count now.
func onlineState() *xray.Process {
	if process := currentXrayProcess(); process != nil {
		return process
	}
	return idleOnlineState
}

var errXrayAuthorityChanged = errors.New("Xray authorization changed during startup")

// ErrXrayNotRunning reports an operation that requires a running core when xray is stopped.
var ErrXrayNotRunning = xray.ErrXrayNotRunning

// XrayService provides business logic for Xray process management.
// It handles starting, stopping, restarting Xray, and managing its configuration.
type XrayService struct {
	inboundService         InboundService
	settingService         SettingService
	stopCore               func(*xray.Process) error
	beforeRecoveryCommit   func()
	beforePromoteLaunching func()

	trafficMu      sync.Mutex
	trafficAPI     xray.XrayAPI
	trafficProcess *xray.Process
}

// IsXrayRunning checks if the Xray process is currently running and healthy.
func (s *XrayService) IsXrayRunning() bool {
	process := currentXrayProcess()
	return process != nil && process.IsRunning() && !xrayState.hasUnreapedStop()
}

// XrayProcess returns the current Xray process instance (may be nil when Xray
// is not running). It exposes the lifecycle snapshot to callers outside this
// package (e.g. the tgbot subpackage).
func XrayProcess() *xray.Process {
	return currentXrayProcess()
}

// GetXrayErr returns the error from the Xray process, if any.
func (s *XrayService) GetXrayErr() error {
	process := currentXrayProcess()
	if process == nil {
		return xrayState.lastError()
	}

	err := process.GetErr()
	if err == nil {
		return nil
	}

	if runtime.GOOS == "windows" && err.Error() == "exit status 1" {
		// exit status 1 on Windows means that Xray process was killed
		// as we kill process to stop in on Windows, this is not an error
		return nil
	}

	return err
}

// GetHeldBackConfig returns the composed held-back diagnostic causes —
// desired-config mismatch and/or runtime degradations — or "" when none.
func (s *XrayService) GetHeldBackConfig() string {
	return xrayState.heldBackReason()
}

// refusedConfig returns why a down Xray could not be started at all: a refused config runs no
// process, so neither GetXrayErr nor GetXrayResult knows. The operator's own stop is no fault.
func (s *XrayService) refusedConfig() string {
	if isManuallyStopped.Load() {
		return ""
	}
	return xrayState.mismatchReason()
}

// GetXrayResult returns the result string from the Xray process.
func (s *XrayService) GetXrayResult() string {
	process, cachedResult := xrayState.snapshot()
	if cachedResult != "" {
		return cachedResult
	}
	if process == nil || process.IsRunning() {
		return ""
	}

	result := process.GetResult()

	if runtime.GOOS == "windows" && result == "exit status 1" {
		// exit status 1 on Windows means that Xray process was killed
		// as we kill process to stop in on Windows, this is not an error
		return ""
	}

	xrayState.storeResult(process, result)
	return result
}

// GetXrayVersion returns the version of the running core, or of the installed one while none runs.
func (s *XrayService) GetXrayVersion() string {
	if process := currentXrayProcess(); process != nil && process.IsRunning() {
		return process.GetXrayVersion()
	}
	return installedCore.currentVersion()
}

// RemoveIndex removes an element at the specified index from a slice.
// Returns a new slice with the element removed.
func RemoveIndex(s []any, index int) []any {
	return append(s[:index], s[index+1:]...)
}

// GetXrayConfig retrieves and builds the Xray configuration from settings and inbounds.
func (s *XrayService) GetXrayConfig() (*xray.Config, error) {
	return s.getXrayConfig(database.GetDB(), false)
}

// GetRedactedXrayConfig builds an exportable snapshot without allocating OpenVPN bridges.
func (s *XrayService) GetRedactedXrayConfig() (*xray.Config, error) {
	return s.buildXrayConfig(database.GetDB(), false, true)
}

var panelOpenVPN openvpn.Manager

func (s *XrayService) OpenVPNManager() *openvpn.Manager { return &panelOpenVPN }

func (s *XrayService) getXrayConfig(db *gorm.DB, requireComplete bool) (*xray.Config, error) {
	return s.buildXrayConfig(db, requireComplete, false)
}

func (s *XrayService) buildXrayConfig(db *gorm.DB, requireComplete, redactOpenVPN bool) (_ *xray.Config, retErr error) {
	if ctx := db.Statement.Context; ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	forgetOutboundReach()
	templateConfig, err := getStringSetting(db, "xrayTemplateConfig")
	if err != nil {
		return nil, err
	}

	xrayConfig := &xray.Config{}
	err = json.Unmarshal([]byte(templateConfig), xrayConfig)
	if err != nil {
		return nil, err
	}
	xrayConfig.LogConfig = resolveXrayLogPaths(xrayConfig.LogConfig)
	xrayConfig.API = ensureAPIServices(xrayConfig.API)
	xrayConfig.Policy = ensureStatsPolicy(xrayConfig.Policy)
	balancerTags := balancerTargetTags(xrayConfig.RouterConfig)
	xrayConfig.RouterConfig = stripDisabledRules(normalizeRoutingTargets(xrayConfig.RouterConfig))
	// A pasted or restored template can carry pre-#6258 XHTTP keys, a pre-26.10.10 xdns mask or a
	// pre-26.9.9 quicParams.udpHop, which the core ignores, or a udphop not last, which it cannot dial.
	xrayConfig.OutboundConfigs = sanitizeVlessOutboundTestseeds(xrayConfig.OutboundConfigs)
	disabledOutbounds := dropDisabledOutbounds(xrayConfig)
	xrayConfig.OutboundConfigs = upgradeLegacyOutbounds(xrayConfig.OutboundConfigs)
	xrayConfig.OutboundConfigs = healOutboundStreams(xrayConfig.OutboundConfigs,
		liftXhttpSessionIDKeys, upgradeStreamLegacyXdns, upgradeStreamLegacyUDPHop, normalizeStreamSocketMask)
	xrayConfig.OutboundConfigs = dropXDriveOutboundsRefusedByCore(xrayConfig.OutboundConfigs)
	sanitizeVlessInboundTestseeds(xrayConfig.InboundConfigs)
	for i := range xrayConfig.InboundConfigs {
		stream := &xrayConfig.InboundConfigs[i].StreamSettings
		*stream = json_util.RawMessage(canonicalizeStream(string(*stream), streamcompat.ReplaceRefusedValues))
		if protocol := strings.ToLower(xrayConfig.InboundConfigs[i].Protocol); protocol == "socks" || protocol == string(model.Mixed) {
			if healed, ok := xray.DropUnusableSocksIP(xrayConfig.InboundConfigs[i].Settings); ok {
				logger.Warningf("Inbound %q: dropping \"ip\", it is not an IP address and Xray-core crashes on it", xrayConfig.InboundConfigs[i].Tag)
				xrayConfig.InboundConfigs[i].Settings = healed
			}
		}
	}
	// Bridge amneziawg outbounds before anything else reads OutboundConfigs;
	// the core has no amneziawg proxy and would reject the raw entry.
	if err := transformAmneziaWGOutbounds(xrayConfig); err != nil {
		return nil, err
	}
	if xray.KernelTunBlocked() {
		xrayConfig.OutboundConfigs = forceUserspaceWireGuardTun(xrayConfig.OutboundConfigs)
	}

	inbounds, err := s.inboundService.getAllInbounds(db, requireComplete)
	if err != nil {
		return nil, err
	}
	// A traffic update can move a PostgreSQL row without changing its config.
	slices.SortFunc(inbounds, func(a, b *model.Inbound) int { return cmp.Compare(a.Id, b.Id) })
	excludedClients, excludedInbounds := 0, 0
	for _, inbound := range inbounds {
		if ctx := db.Statement.Context; ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !inbound.Enable {
			continue
		}
		if inbound.NodeID != nil {
			continue
		}
		if inbound.Protocol == model.MTProto || inbound.Protocol == model.AmneziaWG || inbound.Protocol == model.TUIC ||
			inbound.Protocol == model.OpenVPN {
			continue
		}
		// A restored/hand-edited unsafe row is skipped, not allowed to take the
		// whole config and every healthy inbound down with it.
		if err := validateShadowsocksReality(inbound); err != nil {
			logger.Warningf("Xray config: skipping inbound %d: %v", inbound.Id, err)
			continue
		}
		if inbound.Protocol == model.Mixed && mixedServesAnyone(inbound.Settings) {
			logger.Warningf("Inbound %q: password authentication without an account, Xray-core serves HTTP proxy requests to anyone; add an account", inbound.Tag)
		}
		if inbound.Protocol == model.VLESS {
			// Heal raw VLESS testseed before fallback/map decoding can alter tokens or key order.
			if sanitized, ok := model.SanitizeVlessInboundTestseed(inbound.Settings); ok {
				logger.Warningf("Inbound %q: dropping invalid VLESS testseed so Xray-core falls back to defaults", inbound.Tag)
				inbound.Settings = sanitized
			}
		}
		if err := normalizeVlessFallbacks(inbound); err != nil {
			return nil, err
		}
		if err := validateVlessManagedFallbacks(db, inbound); err != nil {
			return nil, err
		}
		settings := map[string]any{}
		_ = json.Unmarshal([]byte(inbound.Settings), &settings)
		flowAllowed := !inbound.DisableFlow &&
			inboundCanEnableTlsFlow(string(inbound.Protocol), inbound.StreamSettings, inbound.Settings)
		var wireguardClientsByEmail map[string]model.Client
		if inbound.Protocol == model.WireGuard {
			inboundClients, _ := ParseInboundSettingsClients(inbound.Settings)
			if len(inboundClients) > 0 {
				wireguardClientsByEmail = make(map[string]model.Client, len(inboundClients))
				for _, client := range inboundClients {
					wireguardClientsByEmail[strings.ToLower(strings.TrimSpace(client.Email))] = client
				}
			}
		}

		dbClients, listErr := s.inboundService.clientService.ListForInbound(db, inbound.Id)
		if listErr != nil {
			return nil, listErr
		}

		clientStats := inbound.ClientStats
		enableMap := make(map[string]bool, len(clientStats))
		for _, clientTraffic := range clientStats {
			enableMap[clientTraffic.Email] = clientTraffic.Enable
		}

		ssMethod, _ := settings["method"].(string)
		finalClients := make([]any, 0, len(dbClients))
		var wgPeers []any
		excludedBefore := excludedClients
		for i := range dbClients {
			c := dbClients[i]
			if enable, exists := enableMap[c.Email]; exists && !enable {
				excludedClients++
				continue
			}
			if !c.Enable {
				continue
			}
			if err := clientCoreError(inbound.Protocol, ssMethod, c.ID, c.Password); err != nil {
				warnClientLeftOut(inbound.Tag, c.Email, err)
				continue
			}
			flow := ""
			if flowAllowed {
				flow = knownFlow(inbound.Tag, c.Email, c.Flow)
			}
			entry := map[string]any{"email": c.Email}
			switch inbound.Protocol {
			case model.VLESS:
				if c.ID != "" {
					entry["id"] = c.ID
				}
				if flow != "" {
					entry["flow"] = flow
				}
				if clientReverseTag(c.Reverse) != "" {
					entry["reverse"] = c.Reverse
				}
			case model.VMESS:
				if c.ID != "" {
					entry["id"] = c.ID
				}
				if c.Security != "" {
					entry["security"] = c.Security
				}
			case model.Trojan:
				if c.Password != "" {
					entry["password"] = c.Password
				}
				if flow != "" {
					entry["flow"] = flow
				}
			case model.Shadowsocks:
				if c.Password != "" {
					entry["password"] = c.Password
				}
			case model.Hysteria:
				if c.Auth != "" {
					entry["auth"] = c.Auth
				}
			case model.MASQUE:
				if c.Password != "" {
					entry["password"] = c.Password
				}
			case model.WireGuard:
				if inboundClient, ok := wireguardClientsByEmail[strings.ToLower(strings.TrimSpace(c.Email))]; ok {
					c.AllowedIPs = inboundClient.AllowedIPs
					c.PreSharedKey = inboundClient.PreSharedKey
					c.PublicKey = inboundClient.PublicKey
					c.WireguardDevices = inboundClient.WireguardDevices
					// #6731: a nil settings keepalive must not keep the other tunnel's value.
					if inboundClient.KeepAlive == nil {
						c.KeepAlive = nil
					} else {
						keepalive := *inboundClient.KeepAlive
						c.KeepAlive = &keepalive
					}
				}
				wgPeers = append(wgPeers, model.WireguardPeersFromClient(c)...)
				continue
			}
			finalClients = append(finalClients, entry)
		}
		if excludedClients > excludedBefore {
			excludedInbounds++
		}

		var mutated bool
		// Peers without a client list are the core's own, as a hot add hands them over.
		_, managed := settings["clients"]
		ownPeers, _ := settings["peers"].([]any)
		if inbound.Protocol == model.WireGuard && (managed || len(wgPeers) > 0 || len(ownPeers) == 0) {
			delete(settings, "clients")
			if wgPeers == nil {
				wgPeers = []any{}
			}
			settings["peers"] = wgPeers
			mutated = true
		} else if inbound.Protocol != model.WireGuard {
			mutated = managed || len(finalClients) > 0
			if mutated {
				settings["clients"] = finalClients
			}
			if inbound.Protocol == model.Shadowsocks && xray.LockShadowsocks2022(settings) {
				mutated = true
			}
		}

		if inboundCanHostFallbacks(inbound) {
			fallbacks, fbErr := s.inboundService.fallbackService.BuildFallbacksJSON(db, inbound.Id)
			if fbErr != nil {
				return nil, fbErr
			}
			if len(fallbacks) > 0 {
				generic := make([]any, 0, len(fallbacks))
				for _, f := range fallbacks {
					generic = append(generic, f)
				}
				settings["fallbacks"] = generic
				mutated = true
			}
		}

		if mutated {
			modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				return nil, err
			}
			inbound.Settings = string(modifiedSettings)
		}

		if len(inbound.StreamSettings) > 0 {
			// Unmarshal stream JSON
			var stream map[string]any
			_ = json.Unmarshal([]byte(inbound.StreamSettings), &stream)

			// Remove the "settings" field under "tlsSettings" and "realitySettings"
			tlsSettings, ok1 := stream["tlsSettings"].(map[string]any)
			realitySettings, ok2 := stream["realitySettings"].(map[string]any)
			if ok1 || ok2 {
				if ok1 {
					delete(tlsSettings, "settings")
				} else if ok2 {
					delete(realitySettings, "settings")
				}
			}

			delete(stream, "externalProxy")

			for _, repair := range repairStreamForCore(stream) {
				logger.Warningf("Inbound %q: %s", inbound.Tag, repair)
			}

			newStream, err := json.MarshalIndent(stream, "", "  ")
			if err != nil {
				return nil, err
			}
			inbound.StreamSettings = string(newStream)
		}

		if inbound.Protocol == model.Shadowsocks {
			if healed, ok := model.HealShadowsocksClientMethods(inbound.Settings); ok {
				inbound.Settings = healed
			}
		}

		inboundConfig := inbound.GenXrayInboundConfig()
		xrayConfig.InboundConfigs = append(xrayConfig.InboundConfigs, *inboundConfig)
	}
	xrayConfig.InboundConfigs = dropInboundsRefusedByXDrive(xrayConfig.InboundConfigs)

	// Merge subscription-derived outbounds (if any) into the final outbounds array.
	// These are additive: each subscription is placed before or after the template
	// outbounds based on its Prepend flag, ordered by Priority. Tags assigned by the
	// subscription service are kept stable across refreshes so that balancers and
	// routing rules continue to work.
	prepend, appendList, err := activeOutboundsSplitOn(db, templateConfig)
	if err != nil && requireComplete {
		return nil, err
	}
	if err == nil && (len(prepend) > 0 || len(appendList) > 0) {
		mergeSubscriptionOutbounds(xrayConfig, prepend, appendList)
		xrayConfig.OutboundConfigs = sanitizeVlessOutboundTestseeds(xrayConfig.OutboundConfigs)
		if err := transformAmneziaWGOutbounds(xrayConfig); err != nil {
			return nil, err
		}
	}
	unavailable, err := suppressUnavailableTargets(xrayConfig, disabledOutbounds, generatedReverseTags(xrayConfig.InboundConfigs))
	if err != nil {
		return nil, err
	}
	// An exported snapshot still shows such a config; only the core must not be given it.
	if disabledOutbounds != nil && !redactOpenVPN && !hasOutbound(xrayConfig.OutboundConfigs) {
		return nil, errNoOutboundLeft
	}
	xrayConfig.LostTargets = unavailable.lostPins(balancerTags)
	if redactOpenVPN {
		managed, err := panelOpenVPN.TransformRedacted(json.RawMessage(xrayConfig.OutboundConfigs))
		if err != nil {
			return nil, err
		}
		xrayConfig.OutboundConfigs = json_util.RawMessage(managed)
	} else {
		managed, plan, err := panelOpenVPN.Transform(json.RawMessage(xrayConfig.OutboundConfigs))
		if err != nil {
			return nil, err
		}
		defer func() {
			if retErr != nil {
				panelOpenVPN.Release(plan)
			}
		}()
		xrayConfig.OutboundConfigs = json_util.RawMessage(managed)
		xrayConfig.OpenVPN = plan
	}

	// Masters' rules join once the outbound list is final, so a rule to a subscription
	// outbound resolves, and before the bridges below put their own rules in front.
	masterRouting, err := masterRoutingRows(db)
	if err != nil {
		return nil, err
	}
	if xrayConfig.RouterConfig, err = mergeMasterRouting(xrayConfig.RouterConfig, xrayConfig.OutboundConfigs, masterRouting); err != nil {
		return nil, err
	}

	// Route opted-in local mtproto inbounds through the core's router. Each one
	// gets a loopback SOCKS bridge — tagged with the inbound's own tag so it is
	// matchable in routing rules — that its mtg sidecar dials Telegram through.
	// Done after the subscription merge so a selected subscription outbound (or
	// balancer) is a valid rule target.
	for i := range inbounds {
		inbound := inbounds[i]
		if inbound.Protocol != model.MTProto || !inbound.Enable || inbound.NodeID != nil {
			continue
		}
		if !xrayConfig.LostTargets[mtprotoEgressTag(inbound)] {
			injectMtprotoEgress(xrayConfig, inbound)
		}
	}

	// Every AmneziaWG inbound is embedded (internal/amneziawgnet: amneziawg-go
	// over a gVisor netstack, no kernel module) and relays every peer's
	// decapsulated traffic into its own loopback SOCKS5 inbound, always on —
	// unlike mtproto's bridge above, there's no opt-in gate here: once
	// traffic is decapsulated in gVisor, Xray's own freedom outbound is the
	// only way it reaches the real internet at all, not an optional extra
	// hop. Whether it goes anywhere beyond Xray's default routing is up to
	// whatever rules the admin adds through the stock Routing page, exactly
	// like routing any other protocol.
	injectAmneziawgnetSocks(xrayConfig, inbounds)
	tuicInstances := configuredTuicInstances(inbounds)
	if err := injectTuicRelay(xrayConfig, tuicInstances); err != nil {
		return nil, err
	}

	// Restores each opted-in peer's own distinct public IPv6 source identity
	// for its outbound connections — a peer that has an IPv6 address in its
	// AllowedIPs, on an inbound with IPv6Enabled, gets its own freedom
	// outbound bound to that exact address via sendThrough.
	// internal/amneziawgnet's own Manager is responsible for actually
	// aliasing that address onto the host (see v6alias.go) so the kernel
	// lets Xray bind an egress socket to it at all; this call only builds
	// the Xray-side outbound/routing-rule half.
	injectAmneziawgV6Egress(xrayConfig, inbounds)

	// Wire the panel's own HTTP traffic through the configured outbound, after
	// the subscription merge so subscription outbound tags are valid targets.
	if egressTag, err := getStringSetting(db, "panelOutbound"); err != nil {
		if requireComplete {
			return nil, err
		}
		logger.Warning("read panelOutbound setting failed:", err)
	} else if egressTag != "" && !xrayConfig.LostTargets[egressTag] {
		injectPanelEgress(xrayConfig, egressTag)
	}

	nodes, err := listOperationalNodes(db)
	if err != nil {
		if requireComplete {
			return nil, err
		}
		logger.Warning("read nodes for egress injection failed:", err)
	} else {
		injectNodeEgresses(xrayConfig, slices.DeleteFunc(nodes, func(n *model.Node) bool {
			return xrayConfig.LostTargets[n.OutboundTag]
		}))
	}

	xrayConfig.RouterConfig = dropRefusedScript(xrayConfig.RouterConfig, "routing", routingScriptRefused)
	xrayConfig.DNSConfig = dropRefusedScript(xrayConfig.DNSConfig, "dns", dnsScriptRefused)
	if excludedClients > 0 {
		logger.Infof("Xray config generated: excluded %d disabled client entries across %d inbounds", excludedClients, excludedInbounds)
	}
	return xrayConfig, nil
}

// PanelEgressInboundTag is the tag of the loopback SOCKS inbound injected into
// the generated config when a panel outbound is configured. The panel's own
// HTTP clients dial through it to egress via the chosen outbound.
const PanelEgressInboundTag = "panel-egress"

// PanelEgressPublicInboundTag is the bridge for an address that someone else names. It speaks Trojan because Xray
// refuses private addresses to what enters that way, when it connects, unless the outbound's own rules allow them.
const PanelEgressPublicInboundTag = "panel-egress-public"

// panelEgressBasePort is the first port tried for the egress bridge; ports
// already taken by other inbounds in the generated config are skipped.
const panelEgressBasePort = 62790

// injectPanelEgress appends the panel's two loopback inbounds and their routing rule only when
// outboundTag resolves in the final outbound or balancer set. Otherwise the
// entire injection is skipped. Generated state is hot-appliable and never
// modifies the stored template or restarts the core.
func injectPanelEgress(cfg *xray.Config, outboundTag string) {
	for i := range cfg.InboundConfigs {
		if tag := cfg.InboundConfigs[i].Tag; tag == PanelEgressInboundTag || tag == PanelEgressPublicInboundTag {
			logger.Warning("panel egress: inbound tag [", tag, "] already exists, skipping injection")
			return
		}
	}

	// The rule must exist before the inbound takes traffic, otherwise the
	// bridge would silently egress through the default outbound instead.
	routing := map[string]any{}
	if len(cfg.RouterConfig) > 0 {
		if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
			logger.Warning("panel egress: routing section is unparsable, skipping injection:", err)
			return
		}
	}
	if !routingTargetExists(routing, cfg.OutboundConfigs, outboundTag) {
		logger.Warning("panel egress: target tag [", outboundTag, "] not found, skipping injection")
		return
	}
	rules, _ := routing["rules"].([]any)
	rule := map[string]any{
		"type":       "field",
		"inboundTag": []any{PanelEgressInboundTag, PanelEgressPublicInboundTag},
	}
	// The configured tag may name a routing balancer instead of a concrete
	// outbound. A field rule can target either, so emit the matching key —
	// balancerTag load-balances the panel's own traffic across the balancer's
	// outbounds, while a plain outbound tag keeps the original behavior.
	if routingTagIsBalancer(routing, outboundTag) {
		rule["balancerTag"] = outboundTag
	} else {
		rule["outboundTag"] = outboundTag
	}
	routing["rules"] = append([]any{rule}, rules...)
	newRouting, err := json.Marshal(routing)
	if err != nil {
		logger.Warning("panel egress: failed to rebuild routing section, skipping injection:", err)
		return
	}
	// The user has no email, so that Xray keeps no traffic counter for it.
	publicSettings, err := json.Marshal(map[string]any{
		"clients": []any{map[string]any{"password": tuic.RelayPassword(PanelEgressPublicInboundTag)}},
	})
	if err != nil {
		logger.Warning("panel egress: failed to build the public bridge, skipping injection:", err)
		return
	}
	cfg.RouterConfig = json_util.RawMessage(newRouting)

	used := make(map[int]struct{}, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		used[cfg.InboundConfigs[i].Port] = struct{}{}
	}
	port := panelEgressBasePort
	for _, bridge := range []xray.InboundConfig{
		{Tag: PanelEgressInboundTag, Protocol: "socks", Settings: json_util.RawMessage(`{"auth":"noauth","udp":false}`)},
		{Tag: PanelEgressPublicInboundTag, Protocol: "trojan", Settings: json_util.RawMessage(publicSettings)},
	} {
		for {
			if _, taken := used[port]; !taken {
				break
			}
			port++
		}
		used[port] = struct{}{}
		bridge.Listen, bridge.Port, bridge.PanelBridge = json_util.RawMessage(`"127.0.0.1"`), port, true
		cfg.InboundConfigs = append(cfg.InboundConfigs, bridge)
	}
}

func outboundTagExists(outbounds json_util.RawMessage, tag string) bool {
	if tag != "" {
		for _, outbound := range readOutboundTargets(outbounds) {
			if outbound.Tag == tag {
				return true
			}
		}
	}
	return false
}

func routingTargetExists(routing map[string]any, outbounds json_util.RawMessage, tag string) bool {
	return routingTagIsBalancer(routing, tag) || outboundTagExists(outbounds, tag)
}

// NodeEgressInboundTag returns the loopback SOCKS inbound tag for a given node.
func NodeEgressInboundTag(nodeID int) string {
	return fmt.Sprintf("node-egress-%d", nodeID)
}

// nodeEgressBasePort is the first port tried for node egress bridges.
const nodeEgressBasePort = 62800

// injectNodeEgresses appends a loopback SOCKS inbound per enabled node that has
// an OutboundTag, and prepends a routing rule sending that inbound's traffic to
// the selected outbound tag. These bridges are hot-appliable.
func injectNodeEgresses(cfg *xray.Config, nodes []*model.Node) {
	routing := map[string]any{}
	if len(cfg.RouterConfig) > 0 {
		if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
			logger.Warning("node egress: routing section is unparsable, skipping injection:", err)
			return
		}
	}

	used := make(map[int]struct{}, len(cfg.InboundConfigs))
	usedTags := make(map[string]struct{}, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		used[cfg.InboundConfigs[i].Port] = struct{}{}
		usedTags[cfg.InboundConfigs[i].Tag] = struct{}{}
	}

	rules, _ := routing["rules"].([]any)
	newRules := make([]any, 0)

	for _, n := range nodes {
		if !n.Enable || n.OutboundTag == "" {
			continue
		}
		if !routingTargetExists(routing, cfg.OutboundConfigs, n.OutboundTag) {
			logger.Warning("node egress: target tag [", n.OutboundTag, "] not found, skipping node [", n.Id, "]")
			continue
		}
		tag := NodeEgressInboundTag(n.Id)
		if _, exists := usedTags[tag]; exists {
			logger.Warning("node egress: inbound tag [", tag, "] already exists, skipping")
			continue
		}
		usedTags[tag] = struct{}{}

		rule := map[string]any{
			"type":       "field",
			"inboundTag": []any{tag},
		}
		if routingTagIsBalancer(routing, n.OutboundTag) {
			rule["balancerTag"] = n.OutboundTag
		} else {
			rule["outboundTag"] = n.OutboundTag
		}
		newRules = append(newRules, rule)

		port := nodeEgressBasePort + n.Id
		for {
			if _, taken := used[port]; !taken {
				break
			}
			port++
		}
		used[port] = struct{}{}

		cfg.InboundConfigs = append(cfg.InboundConfigs, xray.InboundConfig{
			Listen:   json_util.RawMessage(`"127.0.0.1"`),
			Port:     port,
			Protocol: "socks",
			Settings: json_util.RawMessage(`{"auth":"noauth","udp":false}`),
			Tag:      tag,
		})
	}

	if len(newRules) == 0 {
		return
	}
	routing["rules"] = append(newRules, rules...)
	newRouting, err := json.Marshal(routing)
	if err != nil {
		logger.Warning("node egress: failed to rebuild routing section, skipping injection:", err)
		return
	}
	cfg.RouterConfig = json_util.RawMessage(newRouting)
}

// routingTagIsBalancer reports whether tag names a balancer in the parsed
// routing section. The panel-egress rule targets a balancer via balancerTag and
// a concrete outbound via outboundTag, so the caller picks the key from this.
func routingTagIsBalancer(routing map[string]any, tag string) bool {
	if tag == "" {
		return false
	}
	balancers, ok := routing["balancers"].([]any)
	if !ok {
		return false
	}
	for _, b := range balancers {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		if t, ok := bm["tag"].(string); ok && t == tag {
			return true
		}
	}
	return false
}

// mtprotoEgressSocksSettings is the loopback SOCKS server a routed mtproto
// inbound exposes for its mtg sidecar to dial Telegram through. mtg makes plain
// TCP connections, so UDP is left off (matching the panel egress bridge).
const mtprotoEgressSocksSettings = `{"auth":"noauth","udp":false}`

// mtprotoEgressTag is the target an inbound's Telegram traffic is pinned to, or "" without one.
func mtprotoEgressTag(inbound *model.Inbound) string {
	var settings struct {
		RouteThroughXray bool   `json:"routeThroughXray"`
		OutboundTag      string `json:"outboundTag"`
	}
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil || !settings.RouteThroughXray {
		return ""
	}
	return settings.OutboundTag
}

// injectMtprotoEgress wires one routed mtproto inbound into the generated
// config after any selected outbound resolves in the final target set. Invalid
// selected targets or routing data skip the entire injection; without a selected
// outbound, the bridge retains default-route behavior. Generated state remains
// hot-appliable, leaves the stored template untouched, and never forces a full
// Xray restart. Mirrors injectPanelEgress.
func injectMtprotoEgress(cfg *xray.Config, inbound *model.Inbound) {
	var parsed struct {
		RouteThroughXray bool   `json:"routeThroughXray"`
		RouteXrayPort    int    `json:"routeXrayPort"`
		OutboundTag      string `json:"outboundTag"`
	}
	if err := json.Unmarshal([]byte(inbound.Settings), &parsed); err != nil {
		return
	}
	if !parsed.RouteThroughXray || parsed.RouteXrayPort <= 0 || inbound.Tag == "" {
		return
	}
	tag := inbound.Tag
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Tag == tag {
			logger.Warning("mtproto egress: inbound tag [", tag, "] already present in generated config, skipping bridge")
			return
		}
	}

	if parsed.OutboundTag != "" {
		routing := map[string]any{}
		if len(cfg.RouterConfig) > 0 {
			if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
				logger.Warning("mtproto egress: routing section is unparsable, skipping injection:", err)
				return
			}
		}
		if !routingTargetExists(routing, cfg.OutboundConfigs, parsed.OutboundTag) {
			logger.Warning("mtproto egress: target tag [", parsed.OutboundTag, "] not found, skipping injection")
			return
		}
		rules, _ := routing["rules"].([]any)
		rule := map[string]any{
			"type":       "field",
			"inboundTag": []any{tag},
		}
		if routingTagIsBalancer(routing, parsed.OutboundTag) {
			rule["balancerTag"] = parsed.OutboundTag
		} else {
			rule["outboundTag"] = parsed.OutboundTag
		}
		routing["rules"] = append([]any{rule}, rules...)
		newRouting, err := json.Marshal(routing)
		if err != nil {
			logger.Warning("mtproto egress: failed to rebuild routing section, skipping injection:", err)
			return
		}
		cfg.RouterConfig = json_util.RawMessage(newRouting)
	}

	cfg.InboundConfigs = append(cfg.InboundConfigs, xray.InboundConfig{
		Listen:   json_util.RawMessage(`"127.0.0.1"`),
		Port:     parsed.RouteXrayPort,
		Protocol: "socks",
		Settings: json_util.RawMessage(mtprotoEgressSocksSettings),
		Tag:      tag,
	})
}

// Peers resolve DNS inside the tunnel, so domain rules match only via sniffing; routeOnly
// keeps the dial on the peer's IP, else Telegram's FakeTLS (IP + foreign SNI) breaks.
const amneziawgEgressSniffingSettings = `{"enabled":true,"destOverride":["http","tls","quic","fakedns"],"routeOnly":true}`

// injectAmneziawgnetSocks gives every enabled AmneziaWG inbound with at
// least one qualifying peer its own loopback SOCKS5 inbound for the
// embedded (amneziawg-go) relay path (internal/amneziawgnet) -- always on,
// since there is no alternative datapath once traffic is decapsulated in
// gVisor: Xray's own freedom outbound is how it reaches the real internet at
// all (see internal/amneziawgnet/relay.go's doc comment, Finding 3 of the
// migration plan). Tagged with the inbound's own real tag: it's already
// selectable in the panel's stock Routing page (InboundService.GetInboundTags
// is protocol-blind), and per-inbound traffic totals
// (internal/web/service/inbound_traffic.go's addClientTraffic) match by
// exact tag -- reusing it isn't a style choice.
func injectAmneziawgnetSocks(cfg *xray.Config, inbounds []*model.Inbound) {
	existingTags := make(map[string]struct{}, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		existingTags[cfg.InboundConfigs[i].Tag] = struct{}{}
	}

	for _, inbound := range inbounds {
		if inbound.Protocol != model.AmneziaWG || !inbound.Enable || inbound.NodeID != nil {
			continue
		}
		inst, ok := amneziawg.InstanceFromInbound(inbound)
		if !ok {
			continue
		}
		// Kernel-mode inbounds forward in the kernel and never dial Xray, so a
		// relay inbound for them would listen forever with nothing behind it.
		if inst.KernelMode {
			continue
		}
		if _, taken := existingTags[inbound.Tag]; taken {
			logger.Warning("amneziawgnet socks: inbound tag [", inbound.Tag, "] already present in generated config, skipping its relay inbound")
			continue
		}

		emails := make([]string, 0, len(inst.Peers))
		for _, p := range inst.Peers {
			if p.Email != "" {
				emails = append(emails, p.Email)
			}
		}
		if len(emails) == 0 {
			continue
		}

		settings, err := amneziawgnet.SocksInboundSettings(emails, amneziawgnet.SocksPassword())
		if err != nil {
			logger.Warning("amneziawgnet socks: building settings for inbound [", inbound.Tag, "]: ", err)
			continue
		}

		existingTags[inbound.Tag] = struct{}{}
		cfg.InboundConfigs = append(cfg.InboundConfigs, xray.InboundConfig{
			Listen:   json_util.RawMessage(`"127.0.0.1"`),
			Port:     amneziawgnet.SOCKSPortForInbound(inbound.Id),
			Protocol: "socks",
			Settings: json_util.RawMessage(settings),
			Sniffing: json_util.RawMessage(amneziawgEgressSniffingSettings),
			Tag:      inbound.Tag,
		})
	}
}

// Keep sniffed domains available for routing without replacing the requested destination.
const tuicEgressSniffingSettings = `{"enabled":true,"destOverride":["http","tls","quic","fakedns"],"routeOnly":true}`

func injectTuicRelay(cfg *xray.Config, instances []tuic.Instance) error {
	existingTags := map[string]struct{}{"api": {}}
	var api struct {
		Tag string `json:"tag"`
	}
	if len(cfg.API) > 0 {
		if err := json.Unmarshal(cfg.API, &api); err != nil {
			return err
		}
		if api.Tag != "" {
			existingTags[api.Tag] = struct{}{}
		}
	}
	for i := range cfg.InboundConfigs {
		existingTags[cfg.InboundConfigs[i].Tag] = struct{}{}
	}
	var userLevel uint32
	policyReady := false
	for _, inst := range instances {
		if _, taken := existingTags[inst.Tag]; taken {
			logger.Warningf("tuic: skipping inbound %d: relay tag conflicts with another inbound", inst.Id)
			continue
		}
		emails := make([]string, 0, len(inst.Clients))
		for _, client := range inst.Clients {
			if client.Email != "" {
				emails = append(emails, client.Email)
			}
		}
		if !policyReady {
			var err error
			userLevel, err = tuicRelayPolicyLevel(cfg)
			if err != nil {
				return fmt.Errorf("tuic relay: policy: %w", err)
			}
			policyReady = true
		}
		emails = distinctRelayEmails(inst.Id, emails)
		settings, err := tuic.RelayInboundSettings(emails, userLevel)
		if err != nil {
			return fmt.Errorf("tuic relay: inbound %d: %w", inst.Id, err)
		}
		existingTags[inst.Tag] = struct{}{}
		cfg.InboundConfigs = append(cfg.InboundConfigs, xray.InboundConfig{
			Listen:        json_util.RawMessage(`"127.0.0.1"`),
			Port:          tuic.RelayPortForInbound(inst.Id),
			Protocol:      "trojan",
			TuicRelay:     true,
			TuicInboundID: inst.Id,
			Settings:      json_util.RawMessage(settings),
			Sniffing:      json_util.RawMessage(tuicEgressSniffingSettings),
			Tag:           inst.Tag,
		})
	}
	return nil
}

// distinctRelayEmails keeps one of the emails that differ only in case: Xray's user index ignores
// case, and a second one would stop the whole core from starting.
func distinctRelayEmails(inboundID int, emails []string) []string {
	slices.Sort(emails)
	seen := make(map[string]struct{}, len(emails))
	return slices.DeleteFunc(slices.Compact(emails), func(email string) bool {
		key := strings.ToLower(email)
		if _, taken := seen[key]; taken {
			logger.Warningf("tuic: inbound %d: a client is excluded: its email differs from another one only in case", inboundID)
			return true
		}
		seen[key] = struct{}{}
		return false
	})
}

// Relay authentication carries routing identity; native TUIC owns client accounting and source IPs.
// Copy session limits from level 0, but disable Xray's duplicate traffic and loopback online stats.
func tuicRelayPolicyLevel(cfg *xray.Config) (uint32, error) {
	var policy map[string]json.RawMessage
	if len(cfg.Policy) > 0 {
		if err := json.Unmarshal(cfg.Policy, &policy); err != nil {
			return 0, err
		}
	}
	if policy == nil {
		policy = make(map[string]json.RawMessage)
	}
	var levels map[uint32]json.RawMessage
	if raw, ok := policy["levels"]; ok {
		if err := json.Unmarshal(raw, &levels); err != nil {
			return 0, err
		}
	}
	if levels == nil {
		levels = make(map[uint32]json.RawMessage)
	}
	var relayPolicy map[string]json.RawMessage
	if raw, ok := levels[0]; ok {
		if err := json.Unmarshal(raw, &relayPolicy); err != nil {
			return 0, err
		}
	}
	if relayPolicy == nil {
		relayPolicy = make(map[string]json.RawMessage)
	}
	for _, key := range []string{"statsUserUplink", "statsUserDownlink", "statsUserOnline"} {
		relayPolicy[key] = json.RawMessage("false")
	}
	// Xray reads a Trojan user's level as a byte.
	level := uint32(math.MaxUint8)
	for {
		if _, exists := levels[level]; !exists {
			break
		}
		if level == 0 {
			return 0, errors.New("no free user policy level")
		}
		level--
	}
	raw, err := json.Marshal(relayPolicy)
	if err != nil {
		return 0, err
	}
	levels[level] = raw
	policy["levels"], err = json.Marshal(levels)
	if err != nil {
		return 0, err
	}
	cfg.Policy, err = json.Marshal(policy)
	return level, err
}

// amneziawgV6EgressTag returns the stable, globally-unique freedom outbound
// tag for one peer's IPv6 source-identity egress. Stable across config
// regenerations (a pure function of two stable identifiers), so
// internal/xray/hot_diff.go's tag-keyed outbound/routing diffing recognizes
// "unchanged" rather than remove+recreate on every poll. The inbound.Id
// prefix is defense in depth, not load-bearing on its own: email is already
// enforced globally unique across the whole panel's client table
// (model.ClientRecord.Email has a gorm uniqueIndex) — kept anyway since it
// costs nothing and makes the tag self-describing, matching
// NodeEgressInboundTag's own style.
func amneziawgV6EgressTag(inboundID int, email string) string {
	return fmt.Sprintf("amneziawg-v6-%d-%s", inboundID, email)
}

// amneziawgV6EgressSettings carries the template's private-range egress block:
// the per-peer rule is matched ahead of the routing-level geoip:private rule.
func amneziawgV6EgressSettings() map[string]any {
	return map[string]any{
		"finalRules": []any{
			map[string]any{"action": "block", "ip": []any{"geoip:private"}},
			map[string]any{"action": "allow"},
		},
	}
}

// injectAmneziawgV6Egress gives every enabled, non-node-hosted AmneziaWG
// peer with an IPv6 AllowedIPs entry its own single-purpose freedom
// outbound, bound via sendThrough to that exact address, plus a routing
// rule sending only that peer's IPv6-destined traffic through it — restoring the
// per-client public IPv6 identity the hard cutover temporarily dropped
// (Phase 3.5 of the migration plan). Scoped to outbound source identity
// only: it depends on internal/amneziawgnet's own alias mechanism actually
// giving the host that address at the OS level (see v6alias.go's
// V6AliasesActive, the exact same gate this function uses below) — without
// that, sendThrough fails to bind and every connection through it errors
// outright (freedom.go's dial failure); there is no fallback outbound.
//
// The routing rule matches both inboundTag and user: SocksInboundSettings
// (used by injectAmneziawgnetSocks above) already authenticates each
// connection as the peer's own email via stock SOCKS5 auth, and a stock
// Xray SOCKS5 inbound sets that connection's stats/routing identity from
// the authenticated username — so "user" reliably isolates exactly one
// peer's traffic, the same building block Finding 3 of the migration plan
// already established for per-client stats.
//
// Modeled on injectNodeEgresses (the established N-per-slice inbound+rule
// precedent, not injectAmneziawgnetSocks itself, which only ever emits a
// single inbound and never touches outbounds/routing) and
// mergeSubscriptionOutbounds's unmarshal-append-remarshal pattern for
// cfg.OutboundConfigs. Synthetic rules are prepended ahead of whatever's
// already in the routing rules array, the same pattern injectNodeEgresses/
// injectMtprotoEgress already use for their own always-must-win infra
// rules — this never touches the admin's own saved Routing-page rule
// order.
func injectAmneziawgV6Egress(cfg *xray.Config, inbounds []*model.Inbound) {
	// Protocol is checked alongside Tag, not just Tag alone: a tag collision
	// with some unrelated (non-socks) inbound must not be mistaken for this
	// instance's own relay having been created.
	liveInboundTags := make(map[string]struct{}, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Protocol == "socks" {
			liveInboundTags[cfg.InboundConfigs[i].Tag] = struct{}{}
		}
	}

	var existingOutbounds []any
	if len(cfg.OutboundConfigs) > 0 {
		if err := json.Unmarshal(cfg.OutboundConfigs, &existingOutbounds); err != nil {
			logger.Warning("amneziawg v6 egress: outbounds section is unparsable, skipping injection:", err)
			return
		}
	}
	usedOutboundTags := make(map[string]struct{}, len(existingOutbounds))
	for _, o := range existingOutbounds {
		if m, ok := o.(map[string]any); ok {
			if t, ok := m["tag"].(string); ok {
				usedOutboundTags[t] = struct{}{}
			}
		}
	}

	routing := map[string]any{}
	if len(cfg.RouterConfig) > 0 {
		if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
			logger.Warning("amneziawg v6 egress: routing section is unparsable, skipping injection:", err)
			return
		}
	}
	rules, _ := routing["rules"].([]any)
	newRules := make([]any, 0)
	newOutbounds := make([]any, 0)

	for _, inbound := range inbounds {
		if inbound.Protocol != model.AmneziaWG || !inbound.Enable || inbound.NodeID != nil {
			continue
		}
		if _, live := liveInboundTags[inbound.Tag]; !live {
			// The relay inbound itself wasn't created this pass (e.g. a tag
			// collision inside injectAmneziawgnetSocks) -- no SOCKS5 inbound
			// exists for hot_diff.go's inboundTag match to ever fire against.
			continue
		}
		inst, ok := amneziawg.InstanceFromInbound(inbound)
		if !ok || !amneziawgnet.V6AliasesActive(inst) {
			continue
		}
		for _, p := range inst.Peers {
			if p.Email == "" {
				continue
			}
			v6 := amneziawg.FirstIPv6(p.AllowedIPs)
			if v6 == "" {
				continue
			}
			tag := amneziawgV6EgressTag(inbound.Id, p.Email)
			if _, taken := usedOutboundTags[tag]; taken {
				logger.Warning("amneziawg v6 egress: outbound tag [", tag, "] already exists, skipping peer [", p.Email, "]")
				continue
			}
			usedOutboundTags[tag] = struct{}{}
			newOutbounds = append(newOutbounds, map[string]any{
				"tag":         tag,
				"protocol":    "freedom",
				"sendThrough": v6,
				"settings":    amneziawgV6EgressSettings(),
			})
			newRules = append(newRules, map[string]any{
				"type":        "field",
				"inboundTag":  []any{inbound.Tag},
				"user":        []any{p.Email},
				"ip":          []any{"::/0"},
				"outboundTag": tag,
			})
		}
	}

	if len(newOutbounds) == 0 {
		return
	}

	merged := make([]any, 0, len(existingOutbounds))
	merged = append(merged, existingOutbounds...)
	merged = append(merged, newOutbounds...)
	combined, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		logger.Warning("amneziawg v6 egress: failed to rebuild outbounds section, skipping injection:", err)
		return
	}
	cfg.OutboundConfigs = json_util.RawMessage(combined)

	routing["rules"] = append(newRules, rules...)
	newRouting, err := json.Marshal(routing)
	if err != nil {
		logger.Warning("amneziawg v6 egress: failed to rebuild routing section, skipping injection:", err)
		return
	}
	cfg.RouterConfig = json_util.RawMessage(newRouting)
}

// mergeSubscriptionOutbounds appends the subscription outbounds to the
// OutboundConfigs array of the xray config. It works on the already-unmarshaled
// template so that manually configured outbounds are never overwritten.
//
// Safety: if we cannot parse the template's outbounds array, we leave
// OutboundConfigs exactly as it came from the template (we do not inject
// subscription outbounds). This prevents us from accidentally dropping the
// user's manually configured outbounds when the template is in a weird state.
func mergeSubscriptionOutbounds(cfg *xray.Config, prepend, appendList []any) {
	if len(prepend) == 0 && len(appendList) == 0 {
		return
	}
	var templateOutbounds []json.RawMessage
	if len(cfg.OutboundConfigs) > 0 {
		if err := json.Unmarshal(cfg.OutboundConfigs, &templateOutbounds); err != nil {
			// Corrupt template outbounds — do not touch the field at all.
			// The user will see problems on Xray start / next save.
			return
		}
	}

	// Template outbounds take tag priority (must not be altered by injected subscriptions).
	usedTags := make(map[string]bool)
	for _, item := range templateOutbounds {
		var outbound outboundTarget
		if json.Unmarshal(item, &outbound) == nil && outbound.Tag != "" {
			usedTags[outbound.Tag] = true
		}
	}

	prependClean := dedupeSubscriptionOutboundList(prepend, usedTags)
	appendClean := dedupeSubscriptionOutboundList(appendList, usedTags)

	var merged []any
	merged = append(merged, prependClean...)
	for _, item := range templateOutbounds {
		merged = append(merged, item)
	}
	merged = append(merged, appendClean...)
	combined, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return
	}
	cfg.OutboundConfigs = json_util.RawMessage(combined)
}

// ensureAPIServices guarantees the gRPC services the panel depends on are
// listed in the generated config's api block: HandlerService and StatsService
// have always been required for inbound/user management and traffic polling,
// and RoutingService enables hot routing reload on templates saved before it
// was added to the default template. The stored template itself is not
// modified — only the generated runtime config.
func ensureAPIServices(api json_util.RawMessage) json_util.RawMessage {
	if len(api) == 0 {
		// No api block means the panel's API integration is deliberately
		// disabled; don't resurrect it behind the user's back.
		return api
	}
	var parsed map[string]any
	if err := json.Unmarshal(api, &parsed); err != nil {
		return api
	}
	services, _ := parsed["services"].([]any)
	// The core reads the names in any case and exits when one service is registered twice.
	have := make(map[string]bool, len(services))
	for _, svc := range services {
		if name, ok := svc.(string); ok {
			have[strings.ToLower(name)] = true
		}
	}
	added := false
	for _, name := range []string{"HandlerService", "StatsService", "RoutingService"} {
		if !have[strings.ToLower(name)] {
			services = append(services, name)
			added = true
		}
	}
	if !added {
		return api
	}
	parsed["services"] = services
	out, err := json.Marshal(parsed)
	if err != nil {
		return api
	}
	return out
}

// ensureStatsPolicy guarantees every policy level in the generated config has
// statsUserOnline enabled, so the core tracks per-email online IPs for the
// panel's online view and access-log-free IP limiting. Generated clients carry
// no explicit level, so level "0" is created when absent. The flag is panel
// infrastructure and is forced on even over an explicit false in the template,
// same as the api services above. An entirely missing or unparsable policy
// block is left alone; the stored template itself is never modified — only the
// generated runtime config.
func ensureStatsPolicy(policy json_util.RawMessage) json_util.RawMessage {
	if len(policy) == 0 {
		return policy
	}
	var parsed map[string]any
	if err := json.Unmarshal(policy, &parsed); err != nil {
		return policy
	}
	levels, _ := parsed["levels"].(map[string]any)
	if levels == nil {
		levels = make(map[string]any)
	}
	if _, ok := levels["0"]; !ok {
		levels["0"] = map[string]any{}
	}
	changed := false
	for _, raw := range levels {
		level, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if enabled, ok := level["statsUserOnline"].(bool); !ok || !enabled {
			level["statsUserOnline"] = true
			changed = true
		}
	}
	if !changed {
		return policy
	}
	parsed["levels"] = levels
	out, err := json.Marshal(parsed)
	if err != nil {
		return policy
	}
	return out
}

// caseVariantKeys returns every key of parsed that equals want ignoring case,
// lowest first so the fold is deterministic when several variants are present.
func caseVariantKeys(parsed map[string]any, want string) []string {
	var keys []string
	for key := range parsed {
		if strings.EqualFold(key, want) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func resolveXrayLogPaths(logCfg json_util.RawMessage) json_util.RawMessage {
	if len(logCfg) == 0 {
		return logCfg
	}
	var parsed map[string]any
	if err := json.Unmarshal(logCfg, &parsed); err != nil {
		return logCfg
	}
	changed := false
	for _, key := range []string{"access", "error"} {
		// xray-core decodes this object with encoding/json, whose case-insensitive
		// field match makes "Access" reach AccessLog too — fold every variant.
		variants := caseVariantKeys(parsed, key)
		value, hasValue := parsed[key]
		for _, variant := range variants {
			if variant == key {
				continue
			}
			if !hasValue {
				value, hasValue = parsed[variant], true
			}
			delete(parsed, variant)
			changed = true
		}
		v, ok := value.(string)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || strings.EqualFold(trimmed, "none") {
			if changed {
				parsed[key] = v
			}
			continue
		}
		base := path.Base(filepath.ToSlash(trimmed))
		if base == "" || base == "." || base == ".." || base == "/" {
			continue
		}
		confined := filepath.Join(config.GetLogFolder(), base)
		if confined == trimmed {
			continue
		}
		parsed[key] = confined
		changed = true
	}
	if !changed {
		return logCfg
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return logCfg
	}
	return out
}

// stripDisabledRules removes routing rules marked `enabled: false` from the
// generated runtime config and strips panel-only keys (`enabled`, `comment`)
// from the rest, since xray-core has no such fields. The internal api rule is
// always kept (see isApiRule) so traffic stats can't be toggled off. The stored
// template is untouched — only the generated config is filtered.
func stripDisabledRules(routerCfg json_util.RawMessage) json_util.RawMessage {
	if len(routerCfg) == 0 {
		return routerCfg
	}
	var parsed map[string]any
	if err := json.Unmarshal(routerCfg, &parsed); err != nil {
		return routerCfg
	}
	rules, ok := parsed["rules"].([]any)
	if !ok || len(rules) == 0 {
		return routerCfg
	}

	var activeRules []any
	changed := false
	for _, rawRule := range rules {
		rule, ok := rawRule.(map[string]any)
		if !ok {
			activeRules = append(activeRules, rawRule)
			continue
		}

		if enabledRaw, exists := rule["enabled"]; exists {
			// The internal api rule carries traffic stats and must never be
			// dropped, even if it was somehow marked disabled.
			enabled, ok := enabledRaw.(bool)
			if ok && !enabled && !isApiRule(rule) {
				changed = true
				continue
			}
			delete(rule, "enabled")
			changed = true
		}
		if _, exists := rule["comment"]; exists {
			delete(rule, "comment")
			changed = true
		}
		activeRules = append(activeRules, rule)
	}

	if !changed {
		return routerCfg
	}

	parsed["rules"] = activeRules
	out, err := json.Marshal(parsed)
	if err != nil {
		return routerCfg
	}
	return out
}

var (
	serviceReadAPIMu      sync.Mutex
	serviceReadAPIPort    int
	serviceReadAPIProcess *xray.Process
	serviceReadAPIClient  *xray.XrayAPI
)

func serviceReadAPIForProcess(port int, process *xray.Process) (*xray.XrayAPI, error) {
	if xrayState.isOwnershipUnverified() {
		return nil, xray.ErrSocketOwnershipUnavailable
	}
	if process == nil || process.Retired() {
		return nil, ErrXrayNotRunning
	}
	serviceReadAPIMu.Lock()
	defer serviceReadAPIMu.Unlock()
	if serviceReadAPIClient != nil && serviceReadAPIPort == port && serviceReadAPIProcess == process && serviceReadAPIClient.IsConnectedFor(process) {
		return serviceReadAPIClient, nil
	}
	if serviceReadAPIClient != nil {
		serviceReadAPIClient.CloseConn()
		serviceReadAPIClient = nil
		serviceReadAPIPort = 0
		serviceReadAPIProcess = nil
	}
	api := &xray.XrayAPI{}
	if err := api.InitForProcess(port, process); err != nil {
		return nil, err
	}
	serviceReadAPIClient = api
	serviceReadAPIPort = port
	serviceReadAPIProcess = process
	return api, nil
}

func evictServiceReadAPI(api *xray.XrayAPI) {
	if api == nil {
		return
	}
	serviceReadAPIMu.Lock()
	if serviceReadAPIClient == api {
		serviceReadAPIClient = nil
		serviceReadAPIPort = 0
		serviceReadAPIProcess = nil
	}
	serviceReadAPIMu.Unlock()
	api.CloseConn()
}

func retireServiceReadAPI(process *xray.Process) {
	if process == nil {
		return
	}
	serviceReadAPIMu.Lock()
	var victim *xray.XrayAPI
	if serviceReadAPIProcess == process {
		victim = serviceReadAPIClient
		serviceReadAPIClient = nil
		serviceReadAPIPort = 0
		serviceReadAPIProcess = nil
	}
	serviceReadAPIMu.Unlock()
	if victim != nil {
		victim.CloseConn()
	}
}

func (s *XrayService) lockTraffic(ctx context.Context) error {
	if ctx.Done() == nil {
		s.trafficMu.Lock()
		return nil
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !s.trafficMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// GetXrayTraffic fetches the current traffic statistics from the running Xray process.
func (s *XrayService) GetXrayTraffic() ([]*xray.Traffic, []*xray.ClientTraffic, error) {
	traffic, clientTraffic, _, err := s.GetXrayTrafficWithProcess()
	return traffic, clientTraffic, err
}

// GetXrayTrafficWithProcess fetches traffic and returns the exact producing process.
func (s *XrayService) GetXrayTrafficWithProcess() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, error) {
	traffic, clientTraffic, process, _, err := s.GetXrayTrafficWithCoverage()
	return traffic, clientTraffic, process, err
}

// GetXrayTrafficWithCoverage fetches traffic with producing process and local presence family coverage.
func (s *XrayService) GetXrayTrafficWithCoverage() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
	return s.GetXrayTrafficWithCoverageContext(context.Background())
}

// GetXrayTrafficWithCoverageContext is GetXrayTrafficWithCoverage with its wait and its queries bounded by ctx.
func (s *XrayService) GetXrayTrafficWithCoverageContext(ctx context.Context) ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
	if err := s.lockTraffic(ctx); err != nil {
		return nil, nil, nil, xray.TrafficCoverage{}, err
	}
	defer s.trafficMu.Unlock()

	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		err := ErrXrayNotRunning
		logger.Debug("Attempted to fetch Xray traffic, but Xray is not running:", err)
		return nil, nil, nil, xray.TrafficCoverage{}, err
	}
	if s.trafficProcess != process {
		s.trafficAPI.Close()
		s.trafficAPI.ResetTrafficForManagedProcess()
		s.trafficProcess = process
	}
	if xrayState.isOwnershipUnverified() {
		return nil, nil, nil, xray.TrafficCoverage{}, xray.ErrSocketOwnershipUnavailable
	}
	if !s.trafficAPI.IsConnectedFor(process) {
		if err := s.trafficAPI.InitForProcess(process.GetAPIPort(), process); err != nil {
			logger.Debug("Failed to initialize Xray API:", err)
			return nil, nil, nil, xray.TrafficCoverage{}, err
		}
	}

	traffic, clientTraffic, coverage, err := s.trafficAPI.GetTrafficWithCoverageContext(ctx)
	if err != nil {
		s.trafficAPI.CloseConn()
		logger.Debug("Failed to fetch Xray traffic:", err)
		return nil, nil, nil, xray.TrafficCoverage{}, err
	}
	// A restarted core can reuse this port between the family RPCs.
	if currentXrayProcess() != process || process.Retired() {
		return nil, nil, nil, xray.TrafficCoverage{}, errors.New("Xray process changed during traffic collection")
	}
	return traffic, clientTraffic, process, coverage, nil
}

// GetOnlineUsers returns connection-based online users (email + source IPs)
// from the running core's online-stats API. ok=false means the API is not
// available — xray isn't running or the core predates the online-stats RPCs —
// and callers must use the legacy traffic-delta / access-log paths. The
// capability is probed lazily per process: an Unimplemented answer pins this
// core as unsupported until the next restart, while transient errors leave the
// capability undecided so a flaky poll can't lock in legacy mode.
func (s *XrayService) GetOnlineUsers() ([]xray.OnlineUser, bool, error) {
	users, ok, _, err := s.GetOnlineUsersWithProcess()
	return users, ok, err
}

// GetOnlineUsersWithProcess queries connection-based online users and returns the verified process.
func (s *XrayService) GetOnlineUsersWithProcess() ([]xray.OnlineUser, bool, *xray.Process, error) {
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		return nil, false, nil, nil
	}
	if process.OnlineAPISupport() == xray.OnlineAPIUnsupported {
		return nil, false, process, nil
	}
	if xrayState.isOwnershipUnverified() {
		return nil, false, nil, xray.ErrSocketOwnershipUnavailable
	}
	api, err := serviceReadAPIForProcess(process.GetAPIPort(), process)
	if err != nil {
		logger.Debug("Failed to initialize Xray API:", err)
		return nil, false, nil, err
	}

	users, err := api.GetOnlineUsers()
	if status.Code(err) == codes.Unavailable {
		evictServiceReadAPI(api)
	}
	// A restarted core can reuse this port while the RPC is in flight.
	if currentXrayProcess() != process || process.Retired() || !process.IsRunning() {
		return nil, false, nil, errors.New("Xray process changed during online-users query")
	}
	if err != nil {
		if xray.IsUnimplementedErr(err) {
			process.SetOnlineAPISupport(xray.OnlineAPIUnsupported)
			logger.Info("xray core does not support the online-stats API; falling back to traffic-delta onlines and access-log IP limit")
			return nil, false, process, nil
		}
		logger.Debug("Failed to fetch Xray online users:", err)
		return nil, false, nil, err
	}
	if process.OnlineAPISupport() == xray.OnlineAPIUnknown {
		process.SetOnlineAPISupport(xray.OnlineAPISupported)
		logger.Info("xray core supports the online-stats API; using connection-based onlines and access-log-free IP limit")
	}
	return users, true, process, nil
}

// BalancerStatus is the live view of one balancer for the panel UI. Running
// is false when the balancer isn't present in the running core (e.g. xray is
// stopped or the balancer hasn't been saved/applied yet).
type BalancerStatus struct {
	Tag      string   `json:"tag"`
	Running  bool     `json:"running"`
	Override string   `json:"override"`
	Selected []string `json:"selected"`
}

// GetBalancersStatus queries the running core for the live state of the
// given balancer tags. Per-tag failures are reported as Running=false rather
// than failing the whole call, so the UI can render saved-but-not-applied
// balancers alongside live ones.
func (s *XrayService) GetBalancersStatus(tags []string) ([]BalancerStatus, error) {
	statuses := make([]BalancerStatus, 0, len(tags))
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		for _, tag := range tags {
			statuses = append(statuses, BalancerStatus{Tag: tag})
		}
		return statuses, nil
	}
	api, err := serviceReadAPIForProcess(process.GetAPIPort(), process)
	if err != nil {
		return nil, err
	}

	for _, tag := range tags {
		info, err := api.GetBalancerInfo(tag)
		if err != nil {
			if status.Code(err) == codes.Unavailable {
				evictServiceReadAPI(api)
			}
			logger.Debug("get balancer info [", tag, "] failed:", err)
			statuses = append(statuses, BalancerStatus{Tag: tag})
			continue
		}
		statuses = append(statuses, BalancerStatus{
			Tag:      tag,
			Running:  true,
			Override: info.Override,
			Selected: info.Selected,
		})
	}
	return statuses, nil
}

// OverrideBalancer forces balancer tag onto target in the running core; an empty
// target clears it. The panel keeps it across routing reloads until Xray restarts.
func (s *XrayService) OverrideBalancer(tag, target string) error {
	// Serialized with config applies, so the target is checked against the config the core runs.
	lock.Lock()
	defer lock.Unlock()
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		return ErrXrayNotRunning
	}
	api, err := serviceReadAPIForProcess(process.GetAPIPort(), process)
	if err != nil {
		return err
	}
	err = balancerOverrides.set(process, api, tag, target)
	if status.Code(err) == codes.Unavailable {
		evictServiceReadAPI(api)
	}
	return err
}

// TestRoute asks the running core which outbound its router picks for the
// described connection.
func (s *XrayService) TestRoute(req xray.RouteTestRequest) (*xray.RouteTestResult, error) {
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		return nil, ErrXrayNotRunning
	}
	api, err := serviceReadAPIForProcess(process.GetAPIPort(), process)
	if err != nil {
		return nil, err
	}
	res, err := api.TestRoute(req)
	if status.Code(err) == codes.Unavailable {
		evictServiceReadAPI(api)
	}
	return res, err
}

// RestartXray reconciles the running Xray process with the current desired
// config. When isForce is false it first tries to apply the changes through
// the Xray gRPC API without restarting the process (inbounds, outbounds and
// routing rules/balancers are hot-reloadable); only changes the core cannot
// take at runtime — or a force request — stop and restart the process.
func (s *XrayService) RestartXray(isForce bool) error {
	origin := XrayOriginConfigChange
	if isForce {
		origin = XrayOriginManual
	}
	minSupersedingSeq := xrayApplySeq.Load()
	err := s.RestartXrayFrom(isForce, origin)
	if !isForce && err != nil && !isManuallyStopped.Load() &&
		(errors.Is(err, ErrXrayCandidateDeferred) || isXrayBuildFailureError(err)) &&
		xrayLastCompletedSeq.Load() <= minSupersedingSeq &&
		xrayState.pendingRecovery() == nil {
		s.SetToNeedReconcile()
	}
	return err
}

// RestartXrayFrom records the initiating operation while applying the usual restart policy.
func (s *XrayService) RestartXrayFrom(isForce bool, origin XrayOrigin) error {
	return s.restartXrayFrom(isForce, origin, "", false)
}

func urgentRestartOrigin(origin XrayOrigin) bool {
	return origin == XrayOriginInboundMoveCompleted || origin == XrayOriginDatabaseRestore || origin == XrayOriginClientDepletion
}

// dropSessions replaces a running core whatever its config says: only a new process
// ends the sessions of clients the API has already removed.
// beforeRestartLockAcquire is an optional test hook invoked in restartXrayFromForDropGen
// after pre-lock work and immediately before acquiring the global Xray lifecycle lock.
var beforeRestartLockAcquire atomic.Pointer[func()]

func (s *XrayService) restartXrayFrom(isForce bool, origin, trigger XrayOrigin, dropSessions bool) error {
	return s.restartXrayFromForDropGen(isForce, origin, trigger, dropSessions, 0, false)
}

func (s *XrayService) restartXrayFromForDropGen(isForce bool, origin, trigger XrayOrigin, dropSessions bool, dropTargetGen uint64, skipWhenDropCovered bool) error {
	startStopSeq := xrayState.currentStopSeq()
	if !isForce && isManuallyStopped.Load() {
		return nil
	}
	if !isForce && !dropSessions && !urgentRestartOrigin(origin) && !xrayState.urgentLifecycleState(currentXrayProcess()) {
		if retryAt, deferred := xrayState.deferBeforeBuild(database.ConnectionGeneration(), xrayNow()); deferred {
			return &xrayPreBuildDeferredError{retryAt: retryAt}
		}
	}
	// Committed traffic maintenance can take the Xray lock to update the live snapshot.
	if _, _, err := s.inboundService.AddTraffic(nil, nil); err != nil {
		logger.Warning("traffic maintenance before Xray restart failed:", err)
	}
	if hook := beforeRestartLockAcquire.Load(); hook != nil && *hook != nil {
		(*hook)()
	}
	lock.Lock()
	defer lock.Unlock()
	if isForce && xrayState.currentStopSeq() != startStopSeq {
		return nil
	}
	if dropSessions && dropTargetGen > 0 && !sessionDropStillUncovered(dropTargetGen) {
		if skipWhenDropCovered {
			oldPID, _ := currentXrayProcess().LifecycleState()
			logger.Infof("xray lifecycle event=coalesced origin=%s reason=already_covered old_pid=%d",
				origin, oldPID)
			return nil
		}
		dropSessions = false
	}
	if skipWhenDropCovered {
		if previous := currentXrayProcess(); (previous == nil || !previous.IsRunning()) && !xrayState.hasUnreapedChild() {
			return nil
		}
	}
	preDropGen := sessionDropRequestedGen.Load()
	return s.restartXrayFromLockedWithStopSeq(isForce, origin, trigger, dropSessions, preDropGen, nil, startStopSeq)
}

const xrayStartupWindow = 250 * time.Millisecond

func (s *XrayService) restartXrayFromLocked(isForce bool, origin, trigger XrayOrigin, dropSessions bool, preDropGen uint64, preConfig *xray.Config) error {
	return s.restartXrayFromLockedWithStopSeq(isForce, origin, trigger, dropSessions, preDropGen, preConfig, xrayState.currentStopSeq())
}

func (s *XrayService) restartXrayFromLockedWithStopSeq(isForce bool, origin, trigger XrayOrigin, dropSessions bool, preDropGen uint64, preConfig *xray.Config, startStopSeq uint64) (retErr error) {
	logger.Debug("restart Xray, force:", isForce)
	if !xrayState.tryBeginRestart(isForce, startStopSeq) {
		return nil
	}
	start := time.Now()
	previous := currentXrayProcess()
	oldPID, _ := previous.LifecycleState()
	event := xray.LifecycleEvent{Origin: string(origin), Trigger: string(trigger), Force: isForce, OldPID: oldPID, HotApply: "not_attempted", Reason: "config_change"}
	if isForce {
		event.Reason = "forced"
	}
	defer func() {
		if event.Event == "" {
			return
		}
		event.Duration = time.Since(start)
		_, event.Exit = previous.LifecycleState()
		event.Log(event.Event == "start_failed" || event.Event == "recovery_deferred" || event.Event == "restored" || event.Event == "apply_failed" || event.Event == "config_rejected" || event.StopResult == "failed")
	}()

	reaped, reapedUnconfirmed, reapErr := s.reapUnreapedChildrenLocked()
	if !reaped {
		event.StopResult = "failed"
		event.Event, event.Reason = "restart_failed", "stop_failed"
		return reapErr
	}
	startDropGen := preDropGen
	if startDropGen == 0 {
		startDropGen = sessionDropRequestedGen.Load()
	}

	generation := database.ConnectionGeneration()
	// Only a live request counts: a bare generation gap belongs to a restart
	// that already consumed it, so acting on it would stop an unrelated core.
	cutoffRequired := dropSessions || sessionCutoffFor(previous)
	requiresCutoff := cutoffRequired ||
		origin == XrayOriginInboundMoveCompleted || origin == XrayOriginDatabaseRestore
	recoveryAllowed := !requiresCutoff
	pending := xrayState.pendingRecovery()
	hadPendingRecovery := pending != nil
	var builtOpenVPN *openvpn.Plan
	var launchOpenVPN []*openvpn.Plan
	stoppedCore := false
	defer func() {
		if builtOpenVPN != nil {
			panelOpenVPN.Release(builtOpenVPN)
		}
		for _, plan := range launchOpenVPN {
			panelOpenVPN.Release(plan)
		}
		if (stoppedCore || hadPendingRecovery) && xrayState.pendingRecovery() == nil && !xrayState.hasUnreapedChild() {
			if p := currentXrayProcess(); p == nil || !p.IsRunning() {
				panelOpenVPN.Apply(nil)
			}
		}
	}()
	if pending != nil && (!recoveryAllowed || pending.generation != generation || s.IsXrayRunning()) {
		xrayState.setPendingRecovery(nil)
		pending = nil
	}
	if pending != nil && (!isForce || origin == XrayOriginWatchdog) {
		if recovered, err := s.attemptXrayRecovery(pending, &event); recovered != nil || err != nil {
			if event.Event == "" {
				event.Event, event.Reason = "start_failed", "recovery_failed"
			}
			return err
		}
		pending = nil
	}

	xrayConfig := preConfig
	var err error
	var applySeq uint64
	buildEpoch, buildRevocationGen := xrayState.currentBuildState()
	if xrayConfig == nil {
		if !isForce && !requiresCutoff && !urgentRestartOrigin(origin) &&
			!xrayState.hotStateUnconfirmed() && !xrayState.hasUnresolvedRevocation(previous) {
			if retryAt, deferred := xrayState.deferBeforeBuild(generation, xrayNow()); deferred {
				return &xrayPreBuildDeferredError{retryAt: retryAt}
			}
		}
		applySeq = xrayApplySeq.Add(1)
		xrayConfig, err = s.GetXrayConfig()
		if err == nil && xrayConfig != nil {
			builtOpenVPN = xrayConfig.OpenVPN
		}
	}
	if err != nil {
		xrayState.setMismatchCause(fmt.Sprintf("config refused: %v", err))
		if previous != nil && previous.IsRunning() {
			event.NewPID = oldPID
			if xrayState.hotStateUnconfirmed() || requiresCutoff {
				exited, stopErr := s.stopAndCheckCoreExit(previous)
				if exited {
					stoppedCore = true
					event.NewPID, event.StopResult = 0, "stopped"
					xrayState.clearRevocationUpTo(buildRevocationGen)
				} else {
					event.StopResult = "failed"
				}
				err = errors.Join(err, stopErr)
			}
		}
		if event.StopResult != "failed" {
			xrayState.recordBuildFailure(err, generation, buildEpoch, xrayNow())
			if preConfig == nil {
				err = &xrayBuildFailureError{err: err}
			}
		}
		event.Event, event.Reason = "config_rejected", "invalid_config"
		return err
	}
	xrayState.clearBuildFailure()

	process := previous
	wasRunning := process != nil && process.IsRunning()
	unconfirmed := wasRunning && xrayState.hotStateUnconfirmed()
	var priorConfig *xray.Config
	if wasRunning {
		priorConfig = process.GetConfig()
	}
	configUnchanged := wasRunning && !unconfirmed && priorConfig.Equals(xrayConfig)
	// A credential or peer the live runtime still grants but the desired config
	// no longer does is a fresh-auth revoke. Confirmed API removals are excluded.
	authLost, outsideSnapshot := false, false
	if wasRunning && !unconfirmed {
		authLost, outsideSnapshot = process.AuthorizationLoss(xrayConfig, configUnchanged)
	}
	// A refused candidate must not keep a client the operator revoked served.
	if wasRunning && !requiresCutoff && !configUnchanged && !unconfirmed {
		if s.restartDropsClients(xray.DropsServedClients(priorConfig, xrayConfig)) {
			cutoffRequired, requiresCutoff, recoveryAllowed = true, true, false
			event.HotApply = string(hotClientsRemoved)
		}
	}
	// A running core with a required cutoff is admitted even while a rejected
	// candidate cools down; a down core keeps its cooldown so crash recovery runs.
	liveCutoff := wasRunning && requiresCutoff
	candidateStartFailed := false
	var trackedUnscheduled []string
	if !isForce && !unconfirmed && !liveCutoff && !authLost &&
		xrayState.deferCandidate(xrayConfig, generation, wasRunning && !requiresCutoff, xrayNow()) {
		return ErrXrayCandidateDeferred
	}
	defer func() {
		switch {
		case event.Event == "config_rejected" && event.Reason == "bind_conflict":
			// The bind guard already preserves the core. An external listener
			// can release the port without changing any config or tracked file.
		case event.StopResult == "failed" || (event.Event == "apply_failed" && event.Reason == "tuic_relay_unready") ||
			errors.Is(retErr, ErrXrayNotRunning) || errors.Is(retErr, ErrDatabaseRestoring) ||
			errors.Is(retErr, errXrayAuthorityChanged) || errors.Is(retErr, context.Canceled):
			// Do not quarantine a failed stop cleanup, a degraded TUIC relay, or a superseded startup.
		case retErr != nil:
			xrayState.rejectCandidateWithUnscheduled(xrayConfig, generation, event.Event == "restored", candidateStartFailed, trackedUnscheduled, xrayNow())
		case event.Event == "started" || event.Event == "restarted" || event.Event == "hot_applied" || configUnchanged:
			xrayState.clearCandidateRejection()
			xrayState.clearRevocationUpTo(buildRevocationGen)
			if applySeq > 0 {
				xrayLastCompletedSeq.Store(applySeq)
			}
		}
	}()
	refuse := func(err error) error {
		if !wasRunning {
			return err
		}
		if !unconfirmed && !requiresCutoff && !authLost {
			// The preflight can outlast a direct credential mutation.
			lost, _ := process.AuthorizationLoss(xrayConfig, configUnchanged)
			if !lost {
				return err
			}
		}
		// An RPC may already have changed the live handlers. A rejected cold
		// candidate cannot turn the old config pointer into a confirmed runtime.
		invalidateTuicRelayReadiness(priorConfig)
		invalidateTuicRelayReadiness(xrayConfig)
		exited, stopErr := s.stopAndCheckCoreExit(process)
		if !exited {
			event.Event, event.Reason, event.StopResult = "restart_failed", "stop_failed", "failed"
			xrayState.setMismatchCause("candidate rejected and the previous Xray process did not stop")
			return errors.Join(err, stopErr)
		}
		event.NewPID, event.StopResult = 0, "stopped"
		stoppedCore = true
		reason := "candidate rejected; previous Xray handlers could not be kept safely"
		if !unconfirmed && requiresCutoff {
			reason = "candidate rejected; a required session cutoff stopped the previous Xray process"
		}
		xrayState.setMismatchCause(reason)
		if unconfirmed && !requiresCutoff {
			_, recoveryErr := s.attemptXrayRecovery(&xrayRecoveryCandidate{config: priorConfig, generation: generation}, &event)
			err = errors.Join(err, recoveryErr)
		}
		if p := currentXrayProcess(); p == nil || !p.IsRunning() {
			xrayState.clearRevocationUpTo(buildRevocationGen)
		}
		return err
	}
	preflight := func() error {
		// The core's own test only says no: its output can quote credentials. Name a bad rule here.
		if err := xray.ValidateRouting(xrayConfig.RouterConfig); err != nil {
			reason := "config refused: " + err.Error()
			xrayState.setMismatchCause(reason)
			event.Event, event.Reason = "config_rejected", "invalid_routing_rule"
			return errors.New(reason)
		}
		if err := xray.PreflightConfig(xrayConfig); err != nil {
			reason := preflightRefusal(err, xrayConfig, trackedUnscheduled)
			xrayState.setMismatchCause(reason)
			event.Event, event.Reason = "config_rejected", "core_config_test"
			return errors.New(reason)
		}
		return nil
	}
	// A pending restart stays armed for the next tick: the config built here
	// can predate the write behind it, so restarting an unchanged core gains nothing.
	if !isForce && !requiresCutoff && !authLost && configUnchanged {
		if isManuallyStopped.Load() || xrayState.currentStopSeq() != startStopSeq {
			return ErrXrayNotRunning
		}
		logger.Debug("It does not need to restart Xray")
		// Deleting an outbound that was already disabled changes only this, not the core's own config.
		if !maps.Equal(priorConfig.LostTargets, xrayConfig.LostTargets) {
			process.SetConfig(xrayConfig)
		}
		panelOpenVPN.Apply(xrayConfig.OpenVPN)
		// Matching snapshots refute a stale-config report either way; the
		// repair below then confirms or re-registers the TUIC cause.
		xrayState.clearMismatchCause()
		return repairTuicRelaysRecorded(process, xrayConfig)
	}

	// A database the panel downloads on first use is fetched outside this lock, and
	// the candidate waits for it: without the file the core would only fail to load it.
	var geoErr error
	if unconfirmed || liveCutoff || authLost {
		// Skip optional legacy version probing only when a running core needs immediate cutoff.
		geoErr = s.awaitGeofiles(xrayConfig)
	} else {
		trackedUnscheduled, geoErr = s.awaitGeofilesForInstalledBinary(xrayConfig)
	}
	if geoErr != nil {
		xrayState.setMismatchCause(geoErr.Error())
		if previous != nil && previous.IsRunning() {
			event.NewPID = oldPID
		}
		event.Event, event.Reason = "config_rejected", "geofile_missing"
		return refuse(geoErr)
	}

	// Recheck node-local certificate files before either mutating the running
	// handlers or replacing the core. They may have changed since admission.
	for _, inbound := range xrayConfig.InboundConfigs {
		if err := validateInboundTLSCertificates(string(inbound.StreamSettings), true); err != nil {
			refused := fmt.Errorf("inbound on port %d: %w", inbound.Port, err)
			xrayState.setMismatchCause(refused.Error())
			if previous != nil && previous.IsRunning() {
				event.NewPID = oldPID
			}
			event.Event, event.Reason = "config_rejected", "invalid_inbound_tls"
			return refuse(refused)
		}
	}

	if wasRunning {
		event.NewPID = oldPID
		// A config the core cannot bind never replaces one that works: its failed
		// start exits the core, and the watchdog would then loop on it forever.
		conflicts := bindConflicts(xrayConfig, process.GetConfig())
		if len(conflicts) == 0 {
			conflicts = v6OnlyPairConflicts(xrayConfig, process.GetConfig())
		}
		if len(conflicts) == 0 {
			conflicts = unbindableSockets(xrayConfig, process.GetConfig())
		}
		if len(conflicts) > 0 {
			refused := fmt.Sprintf("config refused: %s", conflicts[0])
			for _, conflict := range conflicts {
				logger.Error("xray config refused:", conflict.String())
			}
			// The refusal is otherwise invisible: the operator's request
			// succeeded, so the status page has to carry the stale state.
			xrayState.setMismatchCause(refused)
			event.Event, event.Reason = "config_rejected", "bind_conflict"
			return refuse(fmt.Errorf("xray %s", refused))
		}
		if !isForce && !requiresCutoff && !configUnchanged && !unconfirmed && !outsideSnapshot {
			var failure hotApplyFailure
			outcome, err := s.applyHotConfig(process, xrayConfig, &failure)
			if failure.step != "" {
				event.HotApplyStep, event.HotApplyCode = failure.step, failure.code()
				logger.Info(failure.cause())
			}
			event.HotApply = string(outcome)
			if failure.uncertain {
				unconfirmed = true
				xrayState.markHotStateUnconfirmed()
			}
			if err != nil && !failure.uncertain {
				event.Event, event.Reason = "apply_failed", "hot_apply_failed"
				if failure.step == "prepare_inbound" {
					xrayState.setMismatchCause("Xray rejected a candidate inbound during its config build")
					event.Event, event.Reason = "config_rejected", "inbound_build"
				}
				return refuse(err)
			}
			if outcome == hotApplied {
				if isManuallyStopped.Load() || xrayState.currentStopSeq() != startStopSeq {
					return ErrXrayNotRunning
				}
				event.Event = "hot_applied"
				return nil
			}
			event.Reason = string(outcome)
			if outcome == hotClientsRemoved {
				cutoffRequired, requiresCutoff, recoveryAllowed = true, true, false
			}
			if outcome == hotFailed {
				event.Reason = "hot_apply_failed"
			}
		}
		if cutoffRequired && !isForce {
			event.Reason = string(hotClientsRemoved)
			if origin == XrayOriginInboundMoveCompleted {
				event.Reason = string(origin)
			}
		}
		if err := preflight(); err != nil {
			return refuse(err)
		}
		invalidateTuicRelayReadiness(process.GetConfig())
		invalidateTuicRelayReadiness(xrayConfig)
		exited, stopErr := s.stopAndCheckCoreExit(process)
		if !exited {
			// A stale desired config stays held back on stop failure; an unchanged
			// config is exactly what runs, so its stop failure drops the mismatch.
			if configUnchanged {
				xrayState.clearMismatchCause()
			} else {
				xrayState.setMismatchCause(fmt.Sprintf("config apply failed: %v", stopErr))
			}
			event.StopResult = "failed"
			event.Event, event.Reason = "restart_failed", "stop_failed"
			return stopErr
		}
		stoppedCore = true
		switch {
		case stopErr == nil:
			event.StopResult = "stopped"
		case errors.Is(stopErr, ErrXrayNotRunning):
			event.StopResult = "already_exited"
		default:
			event.StopResult = "failed"
			if origin == XrayOriginInboundMoveCompleted {
				event.Event, event.Reason = "restart_failed", "stop_failed"
				return stopErr
			}
		}
	} else if conflicts := bindConflicts(xrayConfig, nil); len(conflicts) > 0 {
		// Nothing is running to protect and the core is the authority on what it
		// can bind: start it and let its own error name the port it lost.
		logger.Warning("xray config may not start:", conflicts[0].String())
	} else if conflicts := v6OnlyPairConflicts(xrayConfig, nil); len(conflicts) > 0 {
		logger.Warning("xray config may not start:", conflicts[0].String())
	}

	if !wasRunning {
		if err := preflight(); err != nil {
			if reapedUnconfirmed {
				xrayState.setMismatchCause("candidate rejected; previous Xray handlers could not be kept safely")
			}
			return err
		}
	}
	if !wasRunning && !isForce {
		if origin == XrayOriginWatchdog && oldPID != 0 {
			event.Reason = "crash_recovery"
		} else {
			event.Reason = "core_not_running"
		}
	}
	invalidateTuicRelayReadiness(xrayConfig)
	process = xray.NewProcess(xrayConfig)
	auth := xrayLaunchAuthority{
		stopSeq:       startStopSeq,
		generation:    generation,
		dropGen:       startDropGen,
		revocationGen: buildRevocationGen,
		checkDrop:     true,
		checkRevoke:   true,
	}
	serving := &launchedState{
		config: xrayConfig, applySeq: applySeq, configEpoch: buildEpoch,
		dropGen: startDropGen, revocationGen: buildRevocationGen,
	}
	takeRemovals := func(ctx context.Context, core *xray.Process) (hotApplyFailure, error) {
		var failure hotApplyFailure
		next, err := s.applyChangesToLaunchedCore(ctx, core, &failure)
		if err != nil {
			return failure, err
		}
		launchOpenVPN = append(launchOpenVPN, next.config.OpenVPN)
		next.grantedRemovedClient = next.grantedRemovedClient || serving.grantedRemovedClient
		serving, applySeq = next, next.applySeq
		return failure, nil
	}
	stopFailed, unverifiedReason, err := s.startAndVerifyCandidate(process, false, nil, nil, auth,
		func(ctx context.Context, core *xray.Process) error {
			_, err := takeRemovals(ctx, core)
			return err
		})
	event.NewPID, _ = process.LifecycleState()
	if err != nil {
		if stopFailed {
			event.StopResult = "failed"
			event.Event, event.Reason = "restart_failed", "stop_failed"
			return err
		}
		event.Event = "start_failed"
		if errors.Is(err, errXrayAuthorityChanged) {
			s.SetToNeedReconcile()
		}
		if errors.Is(err, ErrXrayNotRunning) || errors.Is(err, ErrDatabaseRestoring) || errors.Is(err, errXrayAuthorityChanged) {
			event.Reason = "authority_changed"
			return err
		}
		candidateStartFailed = true
		if errors.Is(err, xray.ErrSocketOwnershipUnavailable) {
			event.Reason = "ownership_unverified"
			xrayState.setOwnershipCause("Xray startup unverified: OS socket ownership verification is unavailable")
			return err
		}
		if !isManuallyStopped.Load() && xrayState.currentStopSeq() == startStopSeq &&
			database.ConnectionGeneration() == generation &&
			sessionDropRequestedGen.Load() <= startDropGen &&
			xrayState.currentRevocationGen() <= buildRevocationGen {
			if recoveryAllowed && priorConfig != nil {
				pending = &xrayRecoveryCandidate{config: priorConfig, generation: generation}
			}
			if pending != nil {
				if _, recoveryErr := s.attemptXrayRecovery(pending, &event); recoveryErr != nil {
					err = errors.Join(err, recoveryErr)
				}
			}
		}
		return err
	}
	// A removal that landed while earlier ones were applied found no published core either.
	if sessionDropRequestedGen.Load() > serving.dropGen || xrayState.currentRevocationGen() > serving.revocationGen {
		if failure, err := takeRemovals(context.Background(), process); err != nil {
			logger.Info("xray launch: a removal made during startup is left to the next reconcile:", err)
			if failure.uncertain {
				xrayState.markHotStateUnconfirmed()
			}
		}
	}
	if curEpoch, _ := xrayState.currentBuildState(); curEpoch != serving.configEpoch {
		s.SetToNeedReconcile()
	}
	coveredDropGen := preDropGen
	if serving.config != xrayConfig && !serving.grantedRemovedClient {
		// This core is newer than every request up to its config and never granted what they removed.
		coveredDropGen = serving.dropGen
	}
	markSessionDropCovered(coveredDropGen)
	if serving.grantedRemovedClient && restartAfterClientRemoval() {
		// The removed client could connect before the removal; only a replacement ends that session.
		markSessionDropPending()
	}
	xrayState.clearRevocationUpTo(serving.revocationGen)
	if applySeq > 0 {
		xrayLastCompletedSeq.Store(applySeq)
	}

	panelOpenVPN.Apply(serving.config.OpenVPN)
	if err := publishTuicRelayReadiness(serving.config); err != nil {
		// Retain the verified core so reconcile repairs the degraded TUIC relay without restarting Xray.
		event.Event, event.Reason = "apply_failed", "tuic_relay_unready"
		xrayState.setTuicCause("Xray started, but a TUIC relay is not ready")
		s.SetToNeedReconcile()
		return err
	}
	if unverifiedReason != "" {
		event.Reason = "ownership_unverified"
	}
	event.Event = "started"
	if event.StopResult == "stopped" {
		event.Event = "restarted"
	}

	return nil
}

// ReapUnreapedXray retries stopping any unreaped child without launching a replacement core.
func (s *XrayService) ReapUnreapedXray() {
	if !xrayState.hasUnreapedChild() {
		return
	}
	lock.Lock()
	_, _, _ = s.reapUnreapedChildrenLocked()
	lock.Unlock()
}

// reapUnreapedChildrenLocked ensures any failed stop or launching child exits before continuing.
func (s *XrayService) reapUnreapedChildrenLocked() (reaped, reapedUnconfirmed bool, err error) {
	if stuck := xrayState.stopUnconfirmedProcess(); stuck != nil {
		unconfirmed := xrayState.hotStateUnconfirmed()
		if !stuck.IsRunning() {
			xrayState.clearStopUnconfirmed(stuck)
			reapedUnconfirmed = unconfirmed
		} else {
			exited, stopErr := s.stopAndCheckCoreExit(stuck)
			if !exited {
				xrayState.setUnreapedCause("previous Xray process has not exited")
				return false, false, stopErr
			}
			reapedUnconfirmed = unconfirmed
		}
	}
	child := xrayState.launchingProcess()
	if child == nil {
		xrayState.clearUnreapedCause()
		return true, reapedUnconfirmed, nil
	}
	if !child.IsRunning() {
		xrayState.clearLaunching(child)
		xrayState.clearUnreapedCause()
		return true, reapedUnconfirmed, nil
	}
	exited, stopErr := s.stopAndCheckCoreExit(child)
	if exited {
		xrayState.clearLaunching(child)
		xrayState.clearUnreapedCause()
		return true, reapedUnconfirmed, nil
	}
	xrayState.setUnreapedCause("previous failed Xray process has not exited")
	return false, reapedUnconfirmed, stopErr
}

// startAndVerifyCandidate launches candidate, verifies readiness and authority, then promotes it
// atomically or reaps it. applyRemovals takes a removal made during the startup out of it first.
func (s *XrayService) startAndVerifyCandidate(
	candidate *xray.Process,
	strictOwnership bool,
	fence func(func() error) error,
	postVerify func(context.Context) error,
	auth xrayLaunchAuthority,
	applyRemovals func(context.Context, *xray.Process) error,
) (stopFailed bool, unverifiedReason string, err error) {
	dbCtx, cancelDB := databaseWorkContext(xrayStartupReadinessTimeout + 10*time.Second)
	defer cancelDB()
	verifyCtx, finishVerify := xrayState.beginStartupContext(dbCtx, auth.recovery)
	defer finishVerify()

	wrappedFence := func(launch func() error) error {
		xrayState.setLaunching(candidate)
		return launch()
	}
	if fence != nil {
		wrappedFence = func(launch func() error) error {
			return fence(func() error {
				xrayState.setLaunching(candidate)
				return launch()
			})
		}
	}
	var ownershipUnverified bool
	err = candidate.StartFenced(wrappedFence)
	if err == nil {
		ownershipUnverified, unverifiedReason, err = s.verifyXrayStartup(verifyCtx, candidate, strictOwnership)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if authErr := xrayState.classifyCanceledAuthority(auth); authErr != nil {
				err = authErr
			} else if errors.Is(dbCtx.Err(), context.Canceled) && databaseRestoring() {
				err = ErrDatabaseRestoring
			}
		}
	}
	if err == nil && postVerify != nil {
		err = postVerify(verifyCtx)
	}
	if err == nil && s.beforePromoteLaunching != nil {
		s.beforePromoteLaunching()
	}
	if err == nil {
		heldBackReason := ""
		if ownershipUnverified {
			heldBackReason = unverifiedReason
		}
		err = xrayState.tryPromoteLaunching(verifyCtx, candidate, auth, ownershipUnverified, heldBackReason)
		if errors.Is(err, errXrayAuthorityChanged) && applyRemovals != nil {
			if applyErr := applyRemovals(verifyCtx, candidate); applyErr != nil {
				logger.Info("xray launch: a removal made during startup needs a new launch:", applyErr)
			} else {
				auth.checkDrop, auth.checkRevoke = false, false
				err = xrayState.tryPromoteLaunching(verifyCtx, candidate, auth, ownershipUnverified, heldBackReason)
			}
		}
		if err == nil {
			return false, unverifiedReason, nil
		}
		if (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) &&
			errors.Is(dbCtx.Err(), context.Canceled) && databaseRestoring() {
			err = ErrDatabaseRestoring
		}
	}
	if candidate.IsRunning() {
		exited, stopErr := s.stopAndCheckCoreExit(candidate)
		if !exited {
			xrayState.setUnreapedCause("new Xray process failed startup verification and could not be stopped")
			return true, "", errors.Join(err, stopErr)
		}
	}
	xrayState.clearLaunching(candidate)
	xrayState.recordFailedLaunch(candidate, err)
	return false, "", err
}

func retainsPriorXrayConfig(desired, prior *xray.Config) bool {
	if len(desired.InboundConfigs) <= len(prior.InboundConfigs) {
		return false
	}
	tags := make(map[string]struct{}, len(prior.InboundConfigs))
	for _, ib := range prior.InboundConfigs {
		tags[ib.Tag] = struct{}{}
	}
	retained := *desired
	retained.InboundConfigs = make([]xray.InboundConfig, 0, len(prior.InboundConfigs))
	for _, ib := range desired.InboundConfigs {
		if _, ok := tags[ib.Tag]; ok {
			retained.InboundConfigs = append(retained.InboundConfigs, ib)
		}
	}
	if !retained.Equals(prior) {
		return false
	}
	for i, ib := range prior.InboundConfigs {
		keep := retained.InboundConfigs[i]
		if ib.TuicRelay != keep.TuicRelay || ib.TuicInboundID != keep.TuicInboundID {
			return false
		}
	}
	return true
}

// outgoingTrafficTimeout bounds how long a core that stopped answering can delay its own stop.
const outgoingTrafficTimeout = 2 * time.Second

var outgoingTrafficCollector func(context.Context) error

// SetOutgoingTrafficCollector registers what reads a serving core's last counters before it stops.
// It runs under the lifecycle lock, so it must not take that lock or write to the database.
func SetOutgoingTrafficCollector(collect func(context.Context) error) {
	outgoingTrafficCollector = collect
}

func collectOutgoingTraffic(process *xray.Process) {
	if outgoingTrafficCollector == nil || process == nil || process != currentXrayProcess() || !process.IsRunning() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), outgoingTrafficTimeout)
	defer cancel()
	if err := outgoingTrafficCollector(ctx); err != nil {
		logger.Warning("read the final Xray traffic before stopping the core failed, usage since the last poll is lost:", err)
	}
}

// stopAndCheckCoreExit confirms that cmd.Wait has reaped the core before
// callers replace it or acknowledge that its sessions have been closed.
func (s *XrayService) stopAndCheckCoreExit(process *xray.Process) (bool, error) {
	collectOutgoingTraffic(process)
	stop := s.stopCore
	if stop == nil {
		stop = (*xray.Process).Stop
	}
	err := stop(process)
	exited := !process.IsRunning()
	if exited && process != nil {
		process.Retire()
		webruntime.RetireLocalAPI(process)
		retireServiceReadAPI(process)
		xrayState.clearStopUnconfirmed(process)
		xrayState.clearLaunching(process)
	}
	if !exited {
		if process == currentXrayProcess() {
			xrayState.markStopUnconfirmed(process)
		}
		if err == nil {
			err = errors.New("previous Xray core has not exited")
		}
	}
	return exited, err
}

// restartToDropClients reports whether a diff that strands clients must be
// applied by restarting instead of through the API.
func (s *XrayService) restartToDropClients(diff *xray.HotDiff) bool {
	return diff != nil && s.restartDropsClients(diff.DropsUsers())
}

// restartDropsClients reports whether the operator asked a restart to end the
// sessions of clients the new config stopped authorizing.
func (s *XrayService) restartDropsClients(drops bool) bool {
	if !drops {
		return false
	}
	restart, err := s.settingService.GetRestartXrayOnClientDisable()
	if err != nil {
		logger.Warning("get RestartXrayOnClientDisable failed:", err)
		return false
	}
	return restart
}

// recordHotApplyResult folds one hot-apply outcome into the held-back causes.
// A snapshot behind desired stays an apply failure even after TUIC reconciliation.
func (s *XrayService) recordHotApplyResult(process *xray.Process, newCfg *xray.Config, failure *hotApplyFailure, outcome hotApplyOutcome, applyErr error) {
	if applyErr != nil {
		s.SetToNeedReconcile()
		active := process.GetConfig().Equals(newCfg)
		if active {
			// An active desired snapshot refutes any prior mismatch report.
			xrayState.clearMismatchCause()
		}
		// A deferred or rolled-back relay update keeps the previous relay
		// serving; a ready snapshot also clears any prior TUIC cause.
		relayUnavailable := failure != nil && failure.step == "reconcile_tuic" &&
			len(unavailableTuicRepairs(process.GetConfig())) > 0
		switch {
		case failure != nil && failure.step == "reconcile_tuic" && active:
			if relayUnavailable {
				xrayState.setTuicCause("Xray config applied, but a TUIC relay is not ready")
			} else {
				xrayState.clearTuicCause()
			}
		case failure != nil && failure.step == "reconcile_tuic":
			xrayState.setMismatchCause(fmt.Sprintf("config apply failed: %v", applyErr))
			if relayUnavailable {
				xrayState.setTuicCause(xrayTuicRepairFailureReason)
			} else {
				xrayState.clearTuicCause()
			}
		case failure != nil && failure.step == "repair_tuic_relays":
			if !active {
				xrayState.setMismatchCause(fmt.Sprintf("config apply failed: %v", applyErr))
			}
			xrayState.registerTuicRepairFailure()
		case !active:
			// Only an inactive desired config is a held-back apply; a repair
			// failure on the already-active config is retried without flip-flop.
			xrayState.setMismatchCause(fmt.Sprintf("config apply failed: %v", applyErr))
		}
	}
	if outcome == hotApplied {
		xrayState.clearConfirmedApplyCauses()
	}
}

// applyHotConfig reconciles over gRPC while holding the package lock.
// An uncertain mutation needs a cold transition even when the RPC returned an error.
func (s *XrayService) applyHotConfig(process *xray.Process, newCfg *xray.Config, failure *hotApplyFailure) (outcome hotApplyOutcome, applyErr error) {
	defer func() {
		s.recordHotApplyResult(process, newCfg, failure, outcome, applyErr)
	}()
	oldCfg := process.GetConfig()
	diff, ok := xray.ComputeHotDiff(oldCfg, newCfg)
	if !ok {
		return hotUnsupported, nil
	}
	if diff.Empty() {
		if err := repairUnavailableTuicRelays(process, newCfg); err != nil {
			*failure = hotApplyFailure{step: "repair_tuic_relays", err: err}
			return hotFailed, err
		}
		process.SetConfig(newCfg)
		panelOpenVPN.Apply(newCfg.OpenVPN)
		persistHotConfig(process)
		return hotApplied, nil
	}
	// Before xray-core 26.12.22 (#7545) RemoveUser drops the credential only, so a
	// disabled or deleted client needs the restart this setting asks for.
	if s.restartToDropClients(diff) {
		return hotClientsRemoved, nil
	}

	if tuicRequiresOrdinaryRemoval(oldCfg, diff.TuicRelayChanges) {
		return hotUnsupported, nil
	}
	apiPort := process.GetAPIPort()
	if apiPort <= 0 || xrayState.isOwnershipUnverified() {
		if len(diff.TuicRelayChanges) > 0 {
			return hotAPIUnavailable, errors.New("TUIC relay update requires the Xray HandlerService API")
		}
		return hotAPIUnavailable, nil
	}
	// A dedicated client: trafficAPI may be in use by traffic polling on other
	// service instances and is reset around restarts.
	hotAPI := xray.XrayAPI{}
	if err := hotAPI.InitForProcess(apiPort, process); err != nil {
		*failure = hotApplyFailure{step: "api_init", err: err}
		if len(diff.TuicRelayChanges) > 0 {
			return hotAPIUnavailable, err
		}
		return hotAPIUnavailable, nil
	}
	defer hotAPI.Close()

	staged, relayErr := reconcileTuicHotConfig(process, &hotAPI, oldCfg, newCfg, diff.TuicRelayChanges)
	defer staged.finish()
	effective := staged.effective
	intermediate := *oldCfg
	intermediate.InboundConfigs = nil
	for _, inbound := range oldCfg.InboundConfigs {
		if !inbound.TuicRelay {
			intermediate.InboundConfigs = append(intermediate.InboundConfigs, inbound)
		}
	}
	for _, inbound := range effective.InboundConfigs {
		if inbound.TuicRelay {
			intermediate.InboundConfigs = append(intermediate.InboundConfigs, inbound)
		}
	}
	ordinary, hot := xray.ComputeHotDiff(&intermediate, effective)
	if !hot || len(ordinary.TuicRelayChanges) > 0 {
		rollbackErr := staged.rollback(process, &hotAPI)
		relayErr = errors.Join(relayErr, rollbackErr)
		err := errors.Join(relayErr, errors.New("independent Xray changes could not be planned after TUIC reconciliation"))
		*failure = hotApplyFailure{step: "plan_hot_diff", err: err, uncertain: rollbackErr != nil}
		return hotFailed, err
	}
	*failure = applyXrayHotDiffForProcess(process, &hotAPI, ordinary)
	if failure.step != "" {
		rollbackErr := staged.rollback(process, &hotAPI)
		relayErr = errors.Join(relayErr, rollbackErr)
		failure.uncertain = failure.uncertain || rollbackErr != nil
		if failure.step == "prepare_inbound" && !errors.Is(failure.err, xray.ErrAPIRequestTooLarge) {
			return hotFailed, errors.Join(failure.err, relayErr)
		}
		if relayErr != nil {
			return hotFailed, relayErr
		}
		return hotFailed, nil
	}
	if ordinary.ChangesEgress() {
		webruntime.ReconnectBridgedNodes()
	}
	balancerOverrides.reapply(process, &hotAPI, effective)
	process.SetConfig(effective)
	panelOpenVPN.Apply(effective.OpenVPN)
	persistHotConfig(process)
	if relayErr != nil {
		*failure = hotApplyFailure{step: "reconcile_tuic", err: relayErr}
		return hotFailed, relayErr
	}
	return hotApplied, nil
}

func applyXrayHotDiff(hotAPI *xray.XrayAPI, diff *xray.HotDiff) hotApplyFailure {
	return applyXrayHotDiffForProcess(nil, hotAPI, diff)
}

func applyXrayHotDiffForProcess(process *xray.Process, hotAPI *xray.XrayAPI, diff *xray.HotDiff) hotApplyFailure {
	inboundAdds := make([]func(*xray.XrayAPI) error, len(diff.AddedInbounds))
	for i, added := range diff.AddedInbounds {
		add, err := xray.PrepareAddInbound(added.JSON)
		if err != nil {
			return hotApplyFailure{step: "prepare_inbound", err: err}
		}
		inboundAdds[i] = add
	}
	outboundAdds := make([]func(*xray.XrayAPI) error, len(diff.AddedOutbounds))
	for i, outbound := range diff.AddedOutbounds {
		add, err := xray.PrepareAddOutbound(outbound)
		if err != nil {
			return hotApplyFailure{step: "prepare_outbound", err: err}
		}
		outboundAdds[i] = add
	}
	var applyRouting func(*xray.XrayAPI) error
	if diff.RoutingConfig != nil {
		var err error
		applyRouting, err = xray.PrepareApplyRoutingConfig(withOpenBridges(process, diff.RoutingConfig))
		if err != nil {
			return hotApplyFailure{step: "prepare_routing", err: err}
		}
	}
	served := servedHysteriaUsers(hotAPI, diff.AddedUsers)
	// Removals first so changed handlers and port swaps never collide with
	// the additions that follow.
	for _, u := range diff.RemovedUsers {
		var err error
		var confirmRemoval func()
		key, _ := u.User["publicKey"].(string)
		if u.Protocol == string(model.WireGuard) && key != "" {
			confirmRemoval = process.ConfirmPeerRemoval(u.Tag, key)
			err = hotAPI.RemoveWireguardPeer(u.Tag, key)
		} else {
			confirmRemoval = process.ConfirmUserRemoval(u.Tag, u.Email)
			if u.Protocol == string(model.WireGuard) {
				err = hotAPI.RemoveWireguardUsers(u.Tag, u.Email)
			} else if !served[taggedEmail{u.Tag, u.Email}] {
				err = hotAPI.RemoveUser(u.Tag, u.Email)
				if xray.UserRemovalConfirmed(err) {
					err = nil
				}
			}
		}
		if err != nil {
			return hotApplyFailure{step: "remove_user", subject: "[" + u.Email + "] from [" + u.Tag + "]", err: err, uncertain: true}
		}
		confirmRemoval()
	}
	for _, tag := range diff.RemovedInboundTags {
		if err := hotAPI.DelInbound(tag); err != nil && !xray.HandlerRemovalConfirmed(err) {
			return hotApplyFailure{step: "remove_inbound", subject: "[" + tag + "]", err: err, uncertain: true}
		}
		process.ForgetInboundAuthorization(tag)
	}
	for _, tag := range diff.RemovedOutboundTags {
		if err := hotAPI.DelOutbound(tag); err != nil && !xray.HandlerRemovalConfirmed(err) {
			return hotApplyFailure{step: "remove_outbound", subject: "[" + tag + "]", err: err, uncertain: true}
		}
	}
	for i, ob := range diff.AddedOutbounds {
		if err := addOutboundReconciling(hotAPI, ob, outboundAdds[i]); err != nil {
			return hotApplyFailure{step: "add_outbound", err: err, uncertain: true}
		}
	}
	for i, added := range diff.AddedInbounds {
		if err := addInboundReconciling(process, hotAPI, added.Inbound, inboundAdds[i]); err != nil {
			return hotApplyFailure{step: "add_inbound", err: err, uncertain: true}
		}
	}
	for _, u := range diff.AddedUsers {
		var err error
		if !served[taggedEmail{u.Tag, u.Email}] {
			err = addUserReconciling(process, hotAPI, u)
		}
		if xray.UserAddMayHaveApplied(err) {
			process.RecordServedUser(u.Tag, u.Protocol, u.User)
		}
		if err != nil {
			return hotApplyFailure{step: "add_user", subject: "[" + u.Email + "] to [" + u.Tag + "]", err: err, uncertain: true}
		}
	}
	if applyRouting != nil {
		if err := applyRouting(hotAPI); err != nil {
			return hotApplyFailure{step: "apply_routing", err: err, uncertain: true}
		}
	}
	return hotApplyFailure{}
}

// persistHotConfig refreshes config.json after a hot apply; a write failure is
// logged only, since the running core already has the change.
func persistHotConfig(process *xray.Process) {
	if err := process.PersistConfig(); err != nil {
		logger.Warning("hot apply: failed to update config.json:", err)
	}
}

type taggedEmail struct{ tag, email string }

// servedHysteriaUsers finds the added users whose only live account is already the wanted one.
// Hysteria accepts a repeated add, and the sessions of the first then outlive the user (#7923).
func servedHysteriaUsers(api *xray.XrayAPI, added []xray.UserOp) map[taggedEmail]bool {
	served := make(map[taggedEmail]bool)
	live := make(map[string]map[string][]xray.HysteriaUser)
	for _, u := range added {
		// Elsewhere the repeated add also brings back a client whose shared login went with another one.
		if u.Protocol != string(model.Hysteria) {
			continue
		}
		users, listed := live[u.Tag]
		if !listed {
			var err error
			if users, err = api.HysteriaUsers(u.Tag); err != nil {
				logger.Warning("hot apply: cannot tell which clients the core already serves:", err)
				users = nil
			}
			live[u.Tag] = users
		}
		if slices.Equal(users[u.Email], []xray.HysteriaUser{xray.WantedHysteriaUser(u.User)}) {
			served[taggedEmail{u.Tag, u.Email}] = true
		}
	}
	return served
}

// addUserReconciling adds a user, and on an email conflict (the user was
// already applied through the runtime API) replaces the existing user instead.
func addUserReconciling(process *xray.Process, api *xray.XrayAPI, u xray.UserOp) error {
	err := api.AddUser(u.Protocol, u.Tag, u.User)
	if err == nil || u.Protocol == string(model.WireGuard) || !xray.IsUserExistsErr(err) {
		return err
	}
	confirmRemoval := process.ConfirmUserRemoval(u.Tag, u.Email)
	if delErr := api.RemoveUser(u.Tag, u.Email); delErr != nil && !xray.UserRemovalConfirmed(delErr) {
		return delErr
	}
	confirmRemoval()
	return api.AddUser(u.Protocol, u.Tag, u.User)
}

// addInboundReconciling adds an inbound, and on a tag conflict (the handler
// was already created through the runtime API while the stored snapshot was
// stale) replaces the existing handler instead.
func addInboundReconciling(process *xray.Process, api *xray.XrayAPI, inbound *xray.InboundConfig, send func(*xray.XrayAPI) error) error {
	add := func() error {
		err := send(api)
		if process != nil && xray.InboundAddMayHaveApplied(err) {
			process.RecordServedInbound(inbound)
		}
		return err
	}
	err := add()
	if err == nil || !xray.IsExistingTagErr(err) {
		return err
	}
	if inbound.Tag == "" {
		return err
	}
	if delErr := api.DelInbound(inbound.Tag); delErr != nil && !xray.HandlerRemovalConfirmed(delErr) {
		return delErr
	}
	process.ForgetInboundAuthorization(inbound.Tag)
	return add()
}

// addOutboundReconciling mirrors addInboundReconciling for outbounds.
func addOutboundReconciling(api *xray.XrayAPI, outbound []byte, send func(*xray.XrayAPI) error) error {
	err := send(api)
	if err == nil || !xray.IsExistingTagErr(err) {
		return err
	}
	var meta struct {
		Tag string `json:"tag"`
	}
	if jsonErr := json.Unmarshal(outbound, &meta); jsonErr != nil || meta.Tag == "" {
		return err
	}
	if delErr := api.DelOutbound(meta.Tag); delErr != nil && !xray.HandlerRemovalConfirmed(delErr) {
		return delErr
	}
	return send(api)
}

// StopXray stops the running Xray process.
func (s *XrayService) StopXray() error {
	return s.StopXrayFrom(XrayOriginManual)
}

// StopXrayFrom records the outcome of a stop initiated by the panel.
func (s *XrayService) StopXrayFrom(origin XrayOrigin) error {
	// Signal stop and cancel any in-flight startup probe before waiting on the lifecycle lock.
	xrayState.requestStop()
	lock.Lock()
	defer lock.Unlock()
	defer panelOpenVPN.Close()
	isManuallyStopped.Store(true)
	xrayLastCompletedSeq.Store(xrayApplySeq.Add(1))
	xrayState.setPendingRecovery(nil)
	stopRevGen := xrayState.currentRevocationGen()
	logger.Debug("Attempting to stop Xray...")
	process := currentXrayProcess()
	launching := xrayState.launchingProcess()
	stuckStop := xrayState.stopUnconfirmedProcess()
	procRunning := process != nil && process.IsRunning()
	launchRunning := launching != nil && launching != process && launching.IsRunning()
	stuckRunning := stuckStop != nil && stuckStop != process && stuckStop != launching && stuckStop.IsRunning()
	if !procRunning && !launchRunning && !stuckRunning {
		if launching != nil {
			xrayState.clearLaunching(launching)
		}
		if stuckStop != nil {
			xrayState.clearStopUnconfirmed(stuckStop)
		}
		xrayState.clearRevocationUpTo(stopRevGen)
		xrayState.clearUnreapedCause()
		return ErrXrayNotRunning
	}
	start := time.Now()
	var err error
	var primary *xray.Process
	if procRunning {
		primary = process
		if _, stopErr := s.stopAndCheckCoreExit(process); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
	}
	if stuckRunning {
		if primary == nil {
			primary = stuckStop
		}
		if _, stopErr := s.stopAndCheckCoreExit(stuckStop); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
	}
	if launchRunning {
		if primary == nil {
			primary = launching
		}
		exited, stopErr := s.stopAndCheckCoreExit(launching)
		if exited {
			xrayState.clearLaunching(launching)
		} else {
			err = errors.Join(err, stopErr)
		}
	}
	stillRunning := (process != nil && process.IsRunning()) ||
		(launching != nil && launching.IsRunning()) ||
		(stuckStop != nil && stuckStop.IsRunning())
	if !stillRunning {
		xrayState.clearRevocationUpTo(stopRevGen)
		xrayState.clearUnreapedCause()
	}
	pid, exit := primary.LifecycleState()
	event := xray.LifecycleEvent{
		Event: "stopped", Origin: string(origin), Reason: "stop_requested", OldPID: pid,
		Duration: time.Since(start), Exit: exit, HotApply: "not_attempted",
	}
	if err != nil {
		event.Event = "stop_failed"
		if primary.IsRunning() {
			event.NewPID = pid
		}
	}
	event.Log(err != nil)
	return err
}

// SetToNeedRestart marks that Xray needs to be restarted.
func (s *XrayService) SetToNeedRestart() {
	s.SetToNeedRestartFrom(XrayOriginConfigChange)
}

// SetToNeedRestartFrom preserves the first trigger across coalesced requests.
func (s *XrayService) SetToNeedRestartFrom(origin XrayOrigin) {
	forgetOutboundReach()
	if pendingXrayRestart.CompareAndSwap(nil, new(origin)) {
		logger.Debug("xray_lifecycle_request origin=pending_restart trigger=" + string(origin))
	}
}

// SetToNeedReconcile schedules config reconciliation without forcing an unchanged core to restart.
func (s *XrayService) SetToNeedReconcile() {
	forgetOutboundReach()
	isNeedXrayReconcile.Store(true)
}

// ReconcileNow applies a change at once instead of at the 30 s tick. A core that is
// down only stays flagged: starting it is the tick's job.
func (s *XrayService) ReconcileNow() {
	s.SetToNeedReconcile()
	if s.IsXrayRunning() {
		s.ApplyPendingRestart()
	}
}

// GetXrayAPIPort returns the port the local xray process is listening on
// for its gRPC HandlerService, or 0 when xray isn't currently running.
// Exposed for the runtime package's LocalRuntime adapter without a
// service-package import cycle.
func (s *XrayService) GetXrayAPIPort() int {
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() || xrayState.hasUnreapedStop() || xrayState.isOwnershipUnverified() {
		return 0
	}
	return process.GetAPIPort()
}

// IsNeedRestartAndSetFalse checks if restart is needed and resets the flag to false.
func (s *XrayService) IsNeedRestartAndSetFalse() bool {
	return pendingXrayRestart.Swap(nil) != nil
}

// ApplyPendingRestart re-arms the original flags when applying fails, so the next tick retries; a
// reconcile retry never becomes a restart, which would disconnect unrelated clients.
func (s *XrayService) ApplyPendingRestart() {
	defer s.retryRemoteSessionDrop()
	// Defer ordinary pending work without consuming flags while a pre-build failure cools down.
	if !isManuallyStopped.Load() && !pendingXraySessionDrop.Load() &&
		(pendingXrayRestart.Load() != nil || isNeedXrayReconcile.Load()) &&
		!xrayState.urgentLifecycleState(currentXrayProcess()) {
		if _, deferred := xrayState.deferBeforeBuild(database.ConnectionGeneration(), xrayNow()); deferred {
			return
		}
	}
	reconcile := isNeedXrayReconcile.Swap(false)
	pending := pendingXrayRestart.Swap(nil)
	consumedDepletion, dropTargetGen := consumePendingSessionDrop()
	minSupersedingSeq := xrayApplySeq.Load()
	depleted := consumedDepletion && (s.IsXrayRunning() || xrayState.hasUnreapedChild())
	if (pending == nil && !reconcile && !depleted) || isManuallyStopped.Load() {
		s.ReapUnreapedXray()
		return
	}
	origin := XrayOriginConfigChange
	var trigger XrayOrigin
	switch {
	case pending != nil:
		origin, trigger = XrayOriginPendingRestart, *pending
	case depleted:
		origin = XrayOriginClientDepletion
	}
	skipWhenDropCovered := pending == nil && !reconcile
	if err := s.restartXrayFromForDropGen(false, origin, trigger, depleted, dropTargetGen, skipWhenDropCovered); err != nil {
		if !errors.Is(err, ErrXrayCandidateDeferred) {
			logger.Error("reconcile xray failed:", err)
		}
		if depleted && sessionDropStillUncovered(dropTargetGen) {
			markSessionDropPending()
		}
		if xrayLastCompletedSeq.Load() <= minSupersedingSeq && !isManuallyStopped.Load() {
			if pending != nil {
				pendingXrayRestart.CompareAndSwap(nil, pending)
			}
			if reconcile {
				s.SetToNeedReconcile()
			}
		}
	}
}

// DidXrayCrash checks if Xray crashed by verifying it's not running and wasn't manually stopped.
func (s *XrayService) DidXrayCrash() bool {
	return !s.IsXrayRunning() && !isManuallyStopped.Load()
}

// liftXhttpSessionIDKeys renames the legacy XHTTP session keys
// (sessionPlacement/sessionKey) to the v26.6.22 #6258 names
// (sessionIDPlacement/sessionIDKey) inside a streamSettings map. xray-core kept
// no fallback for the old names, so a config stored before the rename would be
// silently ignored by the engine. Returns true if it changed anything.
func liftXhttpSessionIDKeys(stream map[string]any) bool {
	xhttp, ok := stream["xhttpSettings"].(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for legacy, renamed := range map[string]string{
		"sessionPlacement": "sessionIDPlacement",
		"sessionKey":       "sessionIDKey",
	} {
		v, has := xhttp[legacy]
		if !has {
			continue
		}
		if _, exists := xhttp[renamed]; !exists {
			xhttp[renamed] = v
		}
		delete(xhttp, legacy)
		changed = true
	}
	return changed
}

// upgradeLegacyOutbounds heals a template that skipped the seeder and the save path (a restored
// backup, a direct DB edit): one outbound in a removed shape stops the whole core.
func upgradeLegacyOutbounds(raw json_util.RawMessage) json_util.RawMessage {
	upgraded, _ := outboundcompat.UpgradeList(raw, outboundcompat.Upgrade)
	return upgraded
}

// healOutboundStreams applies every heal to each outbound's streamSettings, returning the
// original bytes when none changed anything so the hot-reload diff sees no edit.
func healOutboundStreams(raw json_util.RawMessage, heals ...func(stream map[string]any) bool) json_util.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var outbounds []map[string]any
	if err := json.Unmarshal(raw, &outbounds); err != nil {
		return raw
	}
	changed := false
	for _, ob := range outbounds {
		if stream, ok := ob["streamSettings"].(map[string]any); ok {
			for _, heal := range heals {
				if heal(stream) {
					changed = true
				}
			}
		}
	}
	if !changed {
		return raw
	}
	if rewritten, err := json.Marshal(outbounds); err == nil {
		return rewritten
	}
	return raw
}

// dropInboundsRefusedByXDrive keeps out an XDRIVE inbound stored before xray-core 26.10.17 made it
// VLESS-encryption only (#7182); the core would refuse the whole config and stop every inbound.
func dropInboundsRefusedByXDrive(inbounds []xray.InboundConfig) []xray.InboundConfig {
	return slices.DeleteFunc(inbounds, func(ib xray.InboundConfig) bool {
		err := validateXDriveInbound(ib.Protocol, string(ib.Settings), string(ib.StreamSettings))
		if err != nil {
			logger.Warningf("Inbound %q: not started, %v", ib.Tag, err)
		}
		return err != nil
	})
}

// sanitizeVlessInboundTestseeds strips invalid testseed entries from template
// VLESS inbounds so legacy rows cannot panic Xray-core's XtlsPadding (#7693).
func sanitizeVlessInboundTestseeds(inbounds []xray.InboundConfig) {
	for i := range inbounds {
		if !strings.EqualFold(inbounds[i].Protocol, string(model.VLESS)) {
			continue
		}
		if sanitized, ok := xray.SanitizeVLESSInboundTestseed(inbounds[i].Settings); ok {
			logger.Warningf("Inbound %q: dropping invalid VLESS testseed so Xray-core falls back to defaults", inbounds[i].Tag)
			inbounds[i].Settings = json_util.RawMessage(sanitized)
		}
	}
}

// sanitizeVlessOutboundTestseeds drops invalid VLESS testseed values from
// template or subscription outbounds, keeping original bytes when unchanged (#7693).
func sanitizeVlessOutboundTestseeds(raw json_util.RawMessage) json_util.RawMessage {
	sanitized, tags := xray.SanitizeVLESSOutboundsTestseed(raw)
	for _, tag := range tags {
		logger.Warningf("Outbound %q: dropping invalid VLESS testseed so Xray-core falls back to defaults", tag)
	}
	return json_util.RawMessage(sanitized)
}

// dropXDriveOutboundsRefusedByCore keeps out an XDRIVE outbound stored before xray-core 26.10.17
// required VLESS encryption on it (#7182), which would stop the whole core at startup.
func dropXDriveOutboundsRefusedByCore(raw json_util.RawMessage) json_util.RawMessage {
	var outbounds []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &outbounds) != nil {
		return raw
	}
	kept := make([]json.RawMessage, 0, len(outbounds))
	for _, ob := range outbounds {
		var probe struct {
			Tag            string `json:"tag"`
			StreamSettings struct {
				Network string `json:"network"`
			} `json:"streamSettings"`
		}
		if json.Unmarshal(ob, &probe) == nil && probe.StreamSettings.Network == "xdrive" {
			if err := xray.ValidateOutboundConfig(ob); err != nil {
				logger.Warningf("Outbound %q: not started, xray-core refuses it: %v", probe.Tag, err)
				continue
			}
		}
		kept = append(kept, ob)
	}
	if len(kept) == len(outbounds) {
		return raw
	}
	if rewritten, err := json.Marshal(kept); err == nil {
		return rewritten
	}
	return raw
}

// routingScriptRefused mirrors xray-core 26.10.17's RouterConfig.Build (#7136): a routing
// "script" replaces rules and domainStrategy, so the core refuses a config holding both.
func routingScriptRefused(routing map[string]any) bool {
	script, _ := routing["script"].(string)
	rules, _ := routing["rules"].([]any)
	return script != "" && (routing["domainStrategy"] != nil || len(rules) > 0)
}

// dnsScriptRefused mirrors xray-core 26.10.17's DNSConfig.Build (#7136): a dns "script" refuses the
// fallback and parallel switches, and any server scoped by domains, skipFallback or finalQuery.
func dnsScriptRefused(dns map[string]any) bool {
	if script, _ := dns["script"].(string); script == "" {
		return false
	}
	for _, key := range []string{"disableFallback", "disableFallbackIfMatch", "enableParallelQuery"} {
		if on, _ := dns[key].(bool); on {
			return true
		}
	}
	servers, _ := dns["servers"].([]any)
	return slices.ContainsFunc(servers, func(entry any) bool {
		server, _ := entry.(map[string]any)
		skipFallback, _ := server["skipFallback"].(bool)
		finalQuery, _ := server["finalQuery"].(bool)
		return hasDNSDomains(server["domains"]) || skipFallback || finalQuery
	})
}

func hasDNSDomains(domains any) bool {
	switch v := domains.(type) {
	case []any:
		return len(v) > 0
	case string:
		return v != ""
	}
	return false
}

// dropRefusedScript drops a section's Lua "script" the core would refuse, logging why: the
// panel's own rules and DNS settings stay, since its stats path depends on the api rule.
func dropRefusedScript(raw json_util.RawMessage, section string, refused func(map[string]any) bool) json_util.RawMessage {
	var parsed map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &parsed) != nil || !refused(parsed) {
		return raw
	}
	logger.Warningf("%s: ignoring \"script\" %v, xray-core refuses it beside this %s section's other settings", section, parsed["script"], section)
	delete(parsed, "script")
	if rewritten, err := json.Marshal(parsed); err == nil {
		return rewritten
	}
	return raw
}

func upgradeStreamLegacyXdns(stream map[string]any) bool {
	return maskcompat.UpgradeLegacyXdns(stream["finalmask"])
}

func upgradeStreamLegacyUDPHop(stream map[string]any) bool {
	return maskcompat.UpgradeLegacyUDPHop(stream["finalmask"])
}

func normalizeStreamSocketMask(stream map[string]any) bool {
	return maskcompat.NormalizeSocketMask(stream["finalmask"])
}

// forceUserspaceWireGuardTun moves every WireGuard outbound to the gVisor TUN (#6796) and
// warns for each one it moves off a kernel TUN.
func forceUserspaceWireGuardTun(raw json_util.RawMessage) json_util.RawMessage {
	rewritten, moved := xray.ForceUserspaceWireGuardTun(raw)
	for _, tag := range moved {
		logger.Warningf("Outbound %q: kernel TUN cannot be set up here, running WireGuard on the userspace TUN instead (#6796)", tag)
	}
	return rewritten
}
