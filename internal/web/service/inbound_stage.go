package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

var (
	// ErrInboundStageTooLarge reports a staged manifest or payload exceeding negotiated bounds.
	ErrInboundStageTooLarge = errors.New("staged inbound config exceeds negotiated bounds")
	// ErrInboundStageBusy reports receiver stage slot, spool budget, or commit saturation.
	ErrInboundStageBusy = errors.New("receiver staging capacity is busy")
	// ErrInboundStageStale reports an expired, unknown, wrong-generation, or drifted stage/baseline.
	ErrInboundStageStale = errors.New("staged inbound handle or target baseline is stale")
	// ErrInboundStageIntegrity reports a chunk order, length, offset, or digest mismatch.
	ErrInboundStageIntegrity = errors.New("staged inbound chunk or payload integrity check failed")
	// ErrInboundStageInvalid reports a malformed or unsupported staged inbound request.
	ErrInboundStageInvalid = errors.New("staged inbound request is invalid")
	// ErrInboundStageForbidden reports an authenticated caller attempting to use another caller's handle.
	ErrInboundStageForbidden = errors.New("staged inbound handle belongs to a different credential")
)

// InboundStageCaller binds every staged handle to the authenticated peer identity.
type InboundStageCaller struct {
	CredentialHash string
	UserID         int
	MasterGuid     string
}

// InboundStageLimits holds receiver-enforced bounds for staged inbound transfers.
type InboundStageLimits struct {
	MaxTotalBytes      int64
	MaxChunkBytes      int
	MaxChunks          int
	MaxMemberships     int
	MaxMetadataBytes   int
	MaxNonRosterTokens int
	MaxClientTokens    int
	MaxActivePerSender int
	MaxActiveGlobal    int
	MaxSpoolBytes      int64
	TTL                time.Duration
}

// DefaultInboundStageLimits returns the conservative V1 receiver limits.
func DefaultInboundStageLimits() InboundStageLimits {
	return InboundStageLimits{
		MaxTotalBytes:      wirecodec.StageMaxTotalBytes,
		MaxChunkBytes:      wirecodec.StageMaxChunkBytes,
		MaxChunks:          wirecodec.StageMaxChunks,
		MaxMemberships:     wirecodec.StageMaxMemberships,
		MaxMetadataBytes:   wirecodec.StageMaxMetadataBytes,
		MaxNonRosterTokens: wirecodec.StageMaxNonRosterTokens,
		MaxClientTokens:    wirecodec.StageMaxClientTokens,
		MaxActivePerSender: wirecodec.StageMaxActivePerSender,
		MaxActiveGlobal:    wirecodec.StageMaxActiveGlobal,
		MaxSpoolBytes:      wirecodec.StageMaxSpoolBytes,
		TTL:                time.Duration(wirecodec.StageTTLSeconds) * time.Second,
	}
}

type stageTargetKey struct {
	op        nodepb.InboundStageOperation
	targetID  int
	targetTag string
}

type inboundStageBaseline struct {
	exists      bool
	inboundID   int
	tag         string
	protocol    model.Protocol
	snapshotRev string
	stateSum    [32]byte
	digest      string
}

type inboundStageEntry struct {
	handle              string
	caller              InboundStageCaller
	receiverGuid        string
	bootID              string
	dbGen               uint64
	op                  nodepb.InboundStageOperation
	targetID            int
	targetTag           string
	revisionFingerprint string
	totalBytes          int64
	chunkSize           int
	chunkCount          int
	payloadSHA256       string
	membershipCount     int
	baseline            inboundStageBaseline
	spoolPath           string
	nextChunkIndex      int
	receivedBytes       int64
	chunkHashes         []string
	inUse               bool
	aborted             bool
	admitted            bool
	detached            bool
	ready               bool
	timer               *time.Timer
	timerGen            uint64
	expiresAt           time.Time
}

type inboundStageReceipt struct {
	handle            string
	caller            InboundStageCaller
	dbGen             uint64
	payloadSHA256     string
	totalBytes        int64
	outcome           InboundApplyOutcome
	createdAt         time.Time
	lastAppliedTarget stageTargetKey
}

type inboundStageRelease struct {
	path  string
	bytes int64
}

const (
	inboundStageLockFile         = ".lock"
	maxInboundStageReceipts      = 16
	stagePostCommitVerifyTimeout = 10 * time.Second
)

// InboundStageManager coordinates disposable private-spool inbound staging without DB tables.
type InboundStageManager struct {
	mu                 sync.Mutex
	spoolInitMu        sync.Mutex
	limits             InboundStageLimits
	bootID             string
	customSpoolDir     string
	spoolRoot          string
	spoolDir           string
	spoolLock          *os.File
	spoolReady         bool
	spoolUsers         int
	closePending       bool
	abortGen           uint64
	beforeBeginReserve func() // test barrier hook; nil in production
	now                func() time.Time
	stages             map[string]*inboundStageEntry
	byTarget           map[stageTargetKey]string
	reserved           int64
	pendingReleases    map[string]int64
	requestGate        chan struct{}
	commitGate         chan struct{}
	receipts           map[string]*inboundStageReceipt
	byApplied          map[stageTargetKey]*inboundStageReceipt
}

var defaultInboundStageManager = NewInboundStageManager("", DefaultInboundStageLimits())

// DefaultInboundStageManager returns the process-wide bounded stage manager.
func DefaultInboundStageManager() *InboundStageManager {
	return defaultInboundStageManager
}

// NewInboundStageManager constructs an isolated stage manager for production or tests.
func NewInboundStageManager(spoolDir string, limits InboundStageLimits) *InboundStageManager {
	if limits.MaxActiveGlobal <= 0 {
		limits = DefaultInboundStageLimits()
	}
	return &InboundStageManager{
		limits:          limits,
		bootID:          randomStageHex(16),
		customSpoolDir:  spoolDir,
		spoolDir:        spoolDir,
		now:             time.Now,
		stages:          make(map[string]*inboundStageEntry),
		byTarget:        make(map[stageTargetKey]string),
		pendingReleases: make(map[string]int64),
		requestGate:     make(chan struct{}, max(1, limits.MaxActiveGlobal)),
		commitGate:      make(chan struct{}, 1),
		receipts:        make(map[string]*inboundStageReceipt),
		byApplied:       make(map[stageTargetKey]*inboundStageReceipt),
	}
}

// AbortAllInboundStages drops every active stage and removes owned spool files on DB restore.
func AbortAllInboundStages() {
	defaultInboundStageManager.AbortAll()
}

// AbortAll removes all active stages, receipts, and owned spool files not currently in use.
func (m *InboundStageManager) AbortAll() {
	var releases []inboundStageRelease
	m.mu.Lock()
	for _, entry := range m.stages {
		m.stopTimerLocked(entry)
		if entry.admitted {
			// An admitted serialized write owns its outcome; cleanup waits for finish.
			continue
		}
		entry.aborted = true
		if entry.inUse {
			continue
		}
		if path, ok := m.detachEntryLocked(entry); ok {
			releases = append(releases, inboundStageRelease{path: path, bytes: entry.totalBytes})
		}
	}
	clear(m.receipts)
	clear(m.byApplied)
	m.abortGen++
	m.closePending = true
	releases = append(releases, m.drainPendingReleasesLocked()...)
	m.mu.Unlock()
	m.releaseFiles(releases)
}

// Close marks the manager for lock release once all active operations and file cleanups drain.
func (m *InboundStageManager) Close() {
	m.mu.Lock()
	m.closePending = true
	m.abortGen++
	m.mu.Unlock()
	m.releaseSpoolLockIfIdle()
}

func (m *InboundStageManager) releaseSpoolLockIfIdle() {
	m.spoolInitMu.Lock()
	defer m.spoolInitMu.Unlock()
	m.mu.Lock()
	if !m.spoolQuiescentLocked() || m.spoolLock == nil {
		m.mu.Unlock()
		return
	}
	lockFile := m.spoolLock
	m.spoolLock = nil
	m.spoolReady = false
	m.spoolRoot = ""
	if m.customSpoolDir == "" {
		m.spoolDir = ""
	}
	m.closePending = false
	m.mu.Unlock()
	_ = unlockStageDir(lockFile)
	_ = lockFile.Close()
}

func (m *InboundStageManager) spoolQuiescentLocked() bool {
	return len(m.stages) == 0 && m.spoolUsers == 0 && len(m.pendingReleases) == 0 && m.reserved == 0
}

// Limits returns a copy of this manager's configured staging limits.
func (m *InboundStageManager) Limits() InboundStageLimits {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limits
}

// TryAcquireRequestSlot bounds concurrent stage HTTP reads before envelope decompression.
func (m *InboundStageManager) TryAcquireRequestSlot() (func(), bool) {
	if databaseRestoring() {
		return nil, false
	}
	select {
	case m.requestGate <- struct{}{}:
		return func() { <-m.requestGate }, true
	default:
		return nil, false
	}
}

// SetClockForTest overrides the stage manager clock in unit tests.
func (m *InboundStageManager) SetClockForTest(fn func() time.Time) {
	m.mu.Lock()
	if fn == nil {
		m.now = time.Now
	} else {
		m.now = fn
	}
	for _, entry := range m.stages {
		if !entry.admitted && !entry.detached {
			m.scheduleExpiryLocked(entry)
		}
	}
	m.mu.Unlock()
}

// SetLimitsForTest updates limits and request gate capacity in unit tests.
func (m *InboundStageManager) SetLimitsForTest(limits InboundStageLimits) {
	m.mu.Lock()
	m.limits = limits
	m.requestGate = make(chan struct{}, max(1, limits.MaxActiveGlobal))
	m.mu.Unlock()
}

// SpoolDir returns the manager's private spool directory once initialized.
func (m *InboundStageManager) SpoolDir() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spoolDir
}

// ActiveCount reports currently active stages and reserved spool bytes.
func (m *InboundStageManager) ActiveCount() (int, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.stages), m.reserved
}

func (e *inboundStageEntry) targetKey() stageTargetKey {
	if e.op == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE {
		return stageTargetKey{op: e.op, targetID: e.targetID}
	}
	return stageTargetKey{op: e.op, targetTag: e.targetTag}
}

func (e *inboundStageEntry) matchesCaller(caller InboundStageCaller) bool {
	return caller.UserID > 0 &&
		e.caller.UserID == caller.UserID &&
		e.caller.MasterGuid == caller.MasterGuid &&
		subtle.ConstantTimeCompare([]byte(e.caller.CredentialHash), []byte(caller.CredentialHash)) == 1
}

func (e *inboundStageEntry) matchesManifest(req *nodepb.InboundStageBeginRequest, baselineDigest string) bool {
	return e.op == req.Operation &&
		e.targetID == int(req.TargetId) &&
		e.targetTag == req.TargetTag &&
		e.revisionFingerprint == req.RevisionFingerprint &&
		e.totalBytes == req.TotalBytes &&
		e.chunkSize == int(req.ChunkSize) &&
		e.chunkCount == int(req.ChunkCount) &&
		e.payloadSHA256 == req.PayloadSha256 &&
		e.membershipCount == int(req.MembershipCount) &&
		e.baseline.digest == baselineDigest
}

func (m *InboundStageManager) stopTimerLocked(entry *inboundStageEntry) {
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
}

func (m *InboundStageManager) scheduleExpiryLocked(entry *inboundStageEntry) {
	m.stopTimerLocked(entry)
	delay := entry.expiresAt.Sub(m.now())
	if delay < 0 {
		delay = 0
	}
	entry.timerGen++
	gen := entry.timerGen
	handle := entry.handle
	entry.timer = time.AfterFunc(delay, func() { m.expireStage(handle, entry, gen) })
}

func (m *InboundStageManager) expireStage(handle string, entry *inboundStageEntry, gen uint64) {
	var releases []inboundStageRelease
	m.mu.Lock()
	if entry.timerGen == gen {
		entry.timer = nil
	}
	if m.stages[handle] != entry || entry.detached || entry.admitted {
		m.mu.Unlock()
		return
	}
	if m.now().Before(entry.expiresAt) && entry.dbGen == database.ConnectionGeneration() {
		m.mu.Unlock()
		return
	}
	entry.aborted = true
	if !entry.inUse {
		if path, ok := m.detachEntryLocked(entry); ok {
			releases = append(releases, inboundStageRelease{path: path, bytes: entry.totalBytes})
		}
	}
	m.mu.Unlock()
	m.releaseFiles(releases)
}

func (m *InboundStageManager) detachEntryLocked(entry *inboundStageEntry) (string, bool) {
	if entry == nil || entry.detached {
		return "", false
	}
	entry.detached = true
	m.stopTimerLocked(entry)
	if cur, ok := m.stages[entry.handle]; ok && cur == entry {
		delete(m.stages, entry.handle)
	}
	key := entry.targetKey()
	if handle, ok := m.byTarget[key]; ok && handle == entry.handle {
		delete(m.byTarget, key)
	}
	return entry.spoolPath, true
}

func (m *InboundStageManager) drainPendingReleasesLocked() []inboundStageRelease {
	if len(m.pendingReleases) == 0 {
		return nil
	}
	out := make([]inboundStageRelease, 0, len(m.pendingReleases))
	for path, bytes := range m.pendingReleases {
		out = append(out, inboundStageRelease{path: path, bytes: bytes})
	}
	clear(m.pendingReleases)
	return out
}

func (m *InboundStageManager) releaseFiles(releases []inboundStageRelease) {
	for _, rel := range releases {
		if rel.path == "" {
			m.creditReserved(rel.bytes)
			continue
		}
		err := os.Remove(rel.path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			m.creditReserved(rel.bytes)
			continue
		}
		// A failed unlink keeps its spool budget charged and retried on a later sweep.
		m.mu.Lock()
		m.pendingReleases[rel.path] += rel.bytes
		m.mu.Unlock()
	}
	m.mu.Lock()
	shouldClose := m.closePending && m.spoolQuiescentLocked()
	m.mu.Unlock()
	if shouldClose {
		m.releaseSpoolLockIfIdle()
	}
}

func (m *InboundStageManager) creditReserved(bytes int64) {
	if bytes <= 0 {
		return
	}
	m.mu.Lock()
	m.reserved -= bytes
	if m.reserved < 0 {
		m.reserved = 0
	}
	m.mu.Unlock()
}

func (m *InboundStageManager) finishStageUse(entry *inboundStageEntry, forceRelease bool) {
	var releases []inboundStageRelease
	m.mu.Lock()
	entry.inUse = false
	if !entry.detached && m.stages[entry.handle] == entry {
		expired := !m.now().Before(entry.expiresAt) || entry.dbGen != database.ConnectionGeneration()
		if forceRelease || entry.aborted || expired {
			entry.aborted = true
			if path, ok := m.detachEntryLocked(entry); ok {
				releases = append(releases, inboundStageRelease{path: path, bytes: entry.totalBytes})
			}
		}
	}
	m.mu.Unlock()
	m.releaseFiles(releases)
}

func (m *InboundStageManager) sweepLocked(now time.Time, currentDBGen uint64) []inboundStageRelease {
	var releases []inboundStageRelease
	for _, entry := range m.stages {
		if entry.admitted {
			continue
		}
		if !entry.aborted && entry.dbGen == currentDBGen && now.Before(entry.expiresAt) {
			continue
		}
		entry.aborted = true
		if entry.inUse {
			continue
		}
		if path, ok := m.detachEntryLocked(entry); ok {
			releases = append(releases, inboundStageRelease{path: path, bytes: entry.totalBytes})
		}
	}
	for handle, rec := range m.receipts {
		if rec.dbGen != currentDBGen || now.Sub(rec.createdAt) >= m.limits.TTL {
			delete(m.receipts, handle)
			if cur, ok := m.byApplied[rec.lastAppliedTarget]; ok && cur == rec {
				delete(m.byApplied, rec.lastAppliedTarget)
			}
		}
	}
	return append(releases, m.drainPendingReleasesLocked()...)
}

func defaultStageSpoolRoot() string {
	if dbFolder := strings.TrimSpace(config.GetDBFolderPath()); dbFolder != "" {
		return filepath.Join(dbFolder, ".x-ui-inbound-stage")
	}
	return filepath.Join(os.TempDir(), ".x-ui-inbound-stage")
}

// acquireSpoolForBegin pins exclusive ownership of the spool root lock across a Begin call.
func (m *InboundStageManager) acquireSpoolForBegin() (string, uint64, func(), error) {
	m.spoolInitMu.Lock()
	defer m.spoolInitMu.Unlock()

	m.mu.Lock()
	root := m.customSpoolDir
	if root == "" {
		root = defaultStageSpoolRoot()
	}
	if m.spoolLock != nil && m.spoolRoot == root && m.spoolReady {
		m.closePending = false
		m.spoolUsers++
		dir := m.spoolDir
		abortGen := m.abortGen
		m.mu.Unlock()
		return dir, abortGen, m.releaseSpoolUse, nil
	}
	var oldLock *os.File
	if m.spoolLock != nil {
		if !m.spoolQuiescentLocked() {
			m.mu.Unlock()
			return "", 0, nil, ErrInboundStageBusy
		}
		oldLock = m.spoolLock
		m.spoolLock = nil
		m.spoolReady = false
		m.spoolRoot = ""
		if m.customSpoolDir == "" {
			m.spoolDir = ""
		}
	}
	m.mu.Unlock()
	if oldLock != nil {
		_ = unlockStageDir(oldLock)
		_ = oldLock.Close()
	}

	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", 0, nil, err
	}
	_ = os.Chmod(root, 0o700)
	lockPath := filepath.Join(root, inboundStageLockFile)
	lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return "", 0, nil, err
	}
	locked, lockErr := tryStageDirLock(lockFile)
	if lockErr != nil || !locked {
		_ = lockFile.Close()
		if lockErr != nil {
			return "", 0, nil, lockErr
		}
		return "", 0, nil, ErrInboundStageBusy
	}
	if err := sweepOwnedStageSpool(root); err != nil {
		_ = unlockStageDir(lockFile)
		_ = lockFile.Close()
		return "", 0, nil, fmt.Errorf("%w: clean staged spool: %v", ErrInboundStageBusy, err)
	}

	m.mu.Lock()
	m.spoolRoot = root
	m.spoolDir = root
	m.spoolLock = lockFile
	m.spoolReady = true
	m.closePending = false
	m.spoolUsers++
	abortGen := m.abortGen
	m.mu.Unlock()
	return root, abortGen, m.releaseSpoolUse, nil
}

func (m *InboundStageManager) releaseSpoolUse() {
	m.mu.Lock()
	if m.spoolUsers > 0 {
		m.spoolUsers--
	}
	shouldClose := m.closePending && m.spoolQuiescentLocked()
	m.mu.Unlock()
	if shouldClose {
		m.releaseSpoolLockIfIdle()
	}
}

func sweepOwnedStageSpool(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if isOwnedStageSpoolFile(name) {
			if err := os.Remove(filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func isOwnedStageSpoolFile(name string) bool {
	if !strings.HasPrefix(name, "stage-") || !strings.HasSuffix(name, ".bin") {
		return false
	}
	return isStageHandle(strings.TrimSuffix(strings.TrimPrefix(name, "stage-"), ".bin"))
}

func (m *InboundStageManager) tryAcquireHeavyGate() (func(), bool) {
	select {
	case m.commitGate <- struct{}{}:
		return func() { <-m.commitGate }, true
	default:
		return nil, false
	}
}

func (m *InboundStageManager) validateBeginRequest(req *nodepb.InboundStageBeginRequest, limits InboundStageLimits) error {
	if req == nil || req.CodecVersion != wirecodec.StageCodecVersion {
		return ErrInboundStageInvalid
	}
	if len(req.TargetTag) > 256 || len(req.RevisionFingerprint) > 128 || !isLowerHexSHA256(req.PayloadSha256) {
		return ErrInboundStageInvalid
	}
	switch req.Operation {
	case nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD:
		if req.TargetId != 0 || strings.TrimSpace(req.TargetTag) == "" {
			return ErrInboundStageInvalid
		}
	case nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE:
		if req.TargetId <= 0 {
			return ErrInboundStageInvalid
		}
	default:
		return ErrInboundStageInvalid
	}
	if req.TotalBytes <= 0 || req.ChunkSize <= 0 || req.ChunkCount <= 0 || req.MembershipCount < 0 {
		return ErrInboundStageInvalid
	}
	if req.TotalBytes > limits.MaxTotalBytes ||
		int(req.ChunkSize) > limits.MaxChunkBytes ||
		int(req.ChunkCount) > limits.MaxChunks ||
		int(req.MembershipCount) > limits.MaxMemberships {
		return ErrInboundStageTooLarge
	}
	chunkSize := int64(req.ChunkSize)
	chunkCount := int64(req.ChunkCount)
	minBytes := (chunkCount - 1) * chunkSize
	maxBytes := chunkCount * chunkSize
	if req.TotalBytes <= minBytes || req.TotalBytes > maxBytes {
		return ErrInboundStageInvalid
	}
	return nil
}

func (m *InboundStageManager) captureBaseline(ctx context.Context, caller InboundStageCaller, op nodepb.InboundStageOperation, targetID int, targetTag string, dbGen uint64, receiverGuid string) (inboundStageBaseline, error) {
	end, ok := BeginDatabaseWork()
	if !ok {
		return inboundStageBaseline{}, ErrInboundStageBusy
	}
	defer end()

	var baseline inboundStageBaseline
	err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if database.ConnectionGeneration() != dbGen {
			return ErrInboundStageStale
		}
		switch op {
		case nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD:
			var count int64
			if err := tx.Model(&model.Inbound{}).Where("tag = ?", targetTag).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return ErrInboundStageStale
			}
			baseline = inboundStageBaseline{
				exists: false,
				tag:    targetTag,
				digest: stageBaselineDigest("add", m.bootID, dbGen, receiverGuid, caller.UserID, 0, targetTag, "", [32]byte{}),
			}
			return nil
		case nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE:
			var stored model.Inbound
			if err := tx.Select("id", "user_id", "node_id", "tag", "protocol", "snapshot_revision").
				Where("id = ?", targetID).Take(&stored).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrInboundStageStale
				}
				return err
			}
			if stored.NodeID != nil || stored.UserId != caller.UserID {
				return ErrInboundStageStale
			}
			if targetTag != "" && stored.Tag != targetTag {
				return ErrInboundStageStale
			}
			if !wirecodec.IsStagedInboundProtocol(string(stored.Protocol)) {
				return ErrInboundStageInvalid
			}
			if err := inboundmove.CheckInboundFence(ctx, tx, stored.Id); err != nil {
				return ErrInboundStageStale
			}
			stateSum, found, err := inboundPushStateSumStrict(tx, stored.Id)
			if err != nil {
				return err
			}
			if !found {
				return ErrInboundStageStale
			}
			baseline = inboundStageBaseline{
				exists:      true,
				inboundID:   stored.Id,
				tag:         stored.Tag,
				protocol:    stored.Protocol,
				snapshotRev: stored.SnapshotRevision,
				stateSum:    stateSum,
				digest:      stageBaselineDigest("update", m.bootID, dbGen, receiverGuid, caller.UserID, stored.Id, stored.Tag, stored.SnapshotRevision, stateSum),
			}
			return nil
		default:
			return ErrInboundStageInvalid
		}
	})
	if err != nil {
		return inboundStageBaseline{}, err
	}
	return baseline, nil
}

// Begin validates the manifest, captures target baseline, and reserves a bounded spool slot.
func (m *InboundStageManager) Begin(ctx context.Context, caller InboundStageCaller, req *nodepb.InboundStageBeginRequest) (*nodepb.InboundStageBeginResponse, error) {
	if caller.CredentialHash == "" || caller.UserID <= 0 {
		return nil, ErrInboundStageForbidden
	}
	if databaseRestoring() {
		return nil, ErrInboundStageBusy
	}
	limits := m.Limits()
	if err := m.validateBeginRequest(req, limits); err != nil {
		return nil, err
	}
	releaseHeavy, ok := m.tryAcquireHeavyGate()
	if !ok {
		return nil, ErrInboundStageBusy
	}
	defer releaseHeavy()
	dbGen := database.ConnectionGeneration()
	receiverGuid, err := (&SettingService{}).GetPanelGuid()
	if err != nil {
		return nil, err
	}
	baseline, err := m.captureBaseline(ctx, caller, req.Operation, int(req.TargetId), req.TargetTag, dbGen, receiverGuid)
	if err != nil {
		return nil, err
	}
	key := stageTargetKey{op: req.Operation, targetID: int(req.TargetId)}
	if req.Operation == nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD {
		key.targetTag = req.TargetTag
	}
	dir, startAbortGen, releaseSpoolUse, err := m.acquireSpoolForBegin()
	if err != nil {
		return nil, err
	}
	defer releaseSpoolUse()
	if m.beforeBeginReserve != nil {
		m.beforeBeginReserve()
	}
	if databaseRestoring() {
		return nil, ErrInboundStageBusy
	}
	if database.ConnectionGeneration() != dbGen {
		return nil, ErrInboundStageStale
	}

	m.mu.Lock()
	if m.abortGen != startAbortGen {
		m.mu.Unlock()
		return nil, ErrInboundStageBusy
	}
	now := m.now()
	stale := m.sweepLocked(now, dbGen)
	// Fast-confirm a committed revision with a matching proof and current baseline.
	if req.Operation == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE {
		if rec, ok := m.byApplied[key]; ok &&
			rec.dbGen == dbGen &&
			rec.matchesCaller(caller) &&
			rec.payloadSHA256 == req.PayloadSha256 &&
			rec.totalBytes == req.TotalBytes &&
			!rec.outcome.ApplyFailed &&
			rec.outcome.HasCommitProof &&
			rec.outcome.DBGeneration == dbGen &&
			rec.outcome.CommittedState != ([32]byte{}) &&
			rec.outcome.CommittedState == baseline.stateSum &&
			rec.outcome.InboundID == baseline.inboundID &&
			rec.outcome.Tag == baseline.tag {
			m.mu.Unlock()
			m.releaseFiles(stale)
			resolved := verifyStagedOutcomeLive(ctx, rec.outcome)
			if err := m.confirmReplay(ctx, rec, startAbortGen); err != nil {
				return nil, err
			}
			return &nodepb.InboundStageBeginResponse{
				MaxTotalBytes:       limits.MaxTotalBytes,
				MaxChunkBytes:       int32(limits.MaxChunkBytes),
				MaxChunks:           int32(limits.MaxChunks),
				MaxMemberships:      int32(limits.MaxMemberships),
				TtlSeconds:          int64(limits.TTL / time.Second),
				ReceiverIncarnation: stageIncarnation(m.bootID, dbGen),
				BaselineDigest:      baseline.digest,
				AlreadyApplied:      true,
				AppliedInboundId:    int64(resolved.InboundID),
				AppliedTag:          resolved.Tag,
				RuntimeOutcome:      stageRuntimeOutcome(resolved),
			}, nil
		}
	}
	if existingHandle, exists := m.byTarget[key]; exists {
		existing := m.stages[existingHandle]
		if existing != nil && existing.ready && !existing.aborted && !existing.inUse && existing.matchesCaller(caller) && existing.matchesManifest(req, baseline.digest) {
			resp := m.beginResponseLocked(existing)
			m.mu.Unlock()
			m.releaseFiles(stale)
			return resp, nil
		}
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageBusy
	}
	senderActive := 0
	for _, entry := range m.stages {
		if subtle.ConstantTimeCompare([]byte(entry.caller.CredentialHash), []byte(caller.CredentialHash)) == 1 {
			senderActive++
		}
	}
	if senderActive >= limits.MaxActivePerSender ||
		len(m.stages) >= limits.MaxActiveGlobal ||
		m.reserved+req.TotalBytes > limits.MaxSpoolBytes {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageBusy
	}
	handle := randomStageHex(16)
	entry := &inboundStageEntry{
		handle:              handle,
		caller:              caller,
		receiverGuid:        receiverGuid,
		bootID:              m.bootID,
		dbGen:               dbGen,
		op:                  req.Operation,
		targetID:            int(req.TargetId),
		targetTag:           req.TargetTag,
		revisionFingerprint: req.RevisionFingerprint,
		totalBytes:          req.TotalBytes,
		chunkSize:           int(req.ChunkSize),
		chunkCount:          int(req.ChunkCount),
		payloadSHA256:       req.PayloadSha256,
		membershipCount:     int(req.MembershipCount),
		baseline:            baseline,
		chunkHashes:         make([]string, int(req.ChunkCount)),
		expiresAt:           now.Add(limits.TTL),
	}
	m.stages[handle] = entry
	m.byTarget[key] = handle
	m.reserved += entry.totalBytes
	m.mu.Unlock()
	m.releaseFiles(stale)

	spoolPath := filepath.Join(dir, "stage-"+handle+".bin")
	file, err := os.OpenFile(spoolPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		err = file.Close()
	}
	if err != nil {
		m.abandonStagePlaceholder(entry)
		_ = os.Remove(spoolPath)
		return nil, err
	}

	m.mu.Lock()
	if entry.detached || entry.aborted || m.stages[handle] != entry || m.abortGen != startAbortGen {
		m.mu.Unlock()
		_ = os.Remove(spoolPath)
		return nil, ErrInboundStageBusy
	}
	entry.spoolPath = spoolPath
	entry.ready = true
	if entry.dbGen != database.ConnectionGeneration() || databaseRestoring() || !m.now().Before(entry.expiresAt) {
		path, ok := m.detachEntryLocked(entry)
		m.mu.Unlock()
		if ok {
			m.releaseFiles([]inboundStageRelease{{path: path, bytes: entry.totalBytes}})
		} else {
			_ = os.Remove(spoolPath)
		}
		return nil, ErrInboundStageStale
	}
	m.scheduleExpiryLocked(entry)
	resp := m.beginResponseLocked(entry)
	m.mu.Unlock()
	return resp, nil
}

func (m *InboundStageManager) abandonStagePlaceholder(entry *inboundStageEntry) {
	var releases []inboundStageRelease
	m.mu.Lock()
	if m.stages[entry.handle] == entry && !entry.detached {
		if path, ok := m.detachEntryLocked(entry); ok {
			releases = append(releases, inboundStageRelease{path: path, bytes: entry.totalBytes})
		}
	}
	m.mu.Unlock()
	m.releaseFiles(releases)
}

func (m *InboundStageManager) beginResponseLocked(entry *inboundStageEntry) *nodepb.InboundStageBeginResponse {
	return &nodepb.InboundStageBeginResponse{
		Handle:              entry.handle,
		MaxTotalBytes:       m.limits.MaxTotalBytes,
		MaxChunkBytes:       int32(m.limits.MaxChunkBytes),
		MaxChunks:           int32(m.limits.MaxChunks),
		MaxMemberships:      int32(m.limits.MaxMemberships),
		TtlSeconds:          int64(m.limits.TTL / time.Second),
		ReceiverIncarnation: stageIncarnation(entry.bootID, entry.dbGen),
		BaselineDigest:      entry.baseline.digest,
		NextChunkIndex:      int32(entry.nextChunkIndex),
	}
}

// Chunk validates and appends one sequential chunk to the stage's private spool file.
func (m *InboundStageManager) Chunk(_ context.Context, caller InboundStageCaller, req *nodepb.InboundStageChunkRequest) (*nodepb.InboundStageChunkResponse, error) {
	if caller.CredentialHash == "" || caller.UserID <= 0 {
		return nil, ErrInboundStageForbidden
	}
	if databaseRestoring() {
		return nil, ErrInboundStageBusy
	}
	if req == nil || !isStageHandle(req.Handle) || req.Index < 0 || req.Offset < 0 || len(req.Data) == 0 || !isLowerHexSHA256(req.ChunkSha256) {
		return nil, ErrInboundStageIntegrity
	}
	dbGen := database.ConnectionGeneration()

	m.mu.Lock()
	stale := m.sweepLocked(m.now(), dbGen)
	entry, ok := m.stages[req.Handle]
	if !ok {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageStale
	}
	if !entry.matchesCaller(caller) {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageForbidden
	}
	if entry.aborted || entry.admitted || entry.inUse || !m.now().Before(entry.expiresAt) {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageBusy
	}
	entry.inUse = true
	chunkSize := entry.chunkSize
	chunkCount := entry.chunkCount
	totalBytes := entry.totalBytes
	nextIdx := entry.nextChunkIndex
	received := entry.receivedBytes
	spoolPath := entry.spoolPath
	var prevHash string
	if int(req.Index) < nextIdx && int(req.Index) < len(entry.chunkHashes) {
		prevHash = entry.chunkHashes[req.Index]
	}
	m.mu.Unlock()
	m.releaseFiles(stale)

	defer m.finishStageUse(entry, false)

	idx := int(req.Index)
	if idx >= chunkCount {
		return nil, ErrInboundStageIntegrity
	}
	expectedOffset := int64(idx) * int64(chunkSize)
	expectedLen := int64(chunkSize)
	if idx == chunkCount-1 {
		expectedLen = totalBytes - expectedOffset
	}
	if req.Offset != expectedOffset || int64(len(req.Data)) != expectedLen {
		return nil, ErrInboundStageIntegrity
	}
	if subtle.ConstantTimeCompare([]byte(wirecodec.Sha256Hex(req.Data)), []byte(req.ChunkSha256)) != 1 {
		return nil, ErrInboundStageIntegrity
	}
	if idx < nextIdx {
		if subtle.ConstantTimeCompare([]byte(prevHash), []byte(req.ChunkSha256)) == 1 {
			return &nodepb.InboundStageChunkResponse{
				Handle:         req.Handle,
				AcceptedIndex:  req.Index,
				NextChunkIndex: int32(nextIdx),
				ReceivedBytes:  received,
			}, nil
		}
		return nil, ErrInboundStageIntegrity
	}
	if idx != nextIdx {
		return nil, ErrInboundStageIntegrity
	}
	if err := writeStageChunkAt(spoolPath, req.Data, expectedOffset); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if entry.aborted || entry.detached || entry.dbGen != database.ConnectionGeneration() || !m.now().Before(entry.expiresAt) {
		entry.aborted = true
		m.mu.Unlock()
		return nil, ErrInboundStageStale
	}
	entry.chunkHashes[idx] = req.ChunkSha256
	entry.nextChunkIndex = idx + 1
	entry.receivedBytes += int64(len(req.Data))
	resp := &nodepb.InboundStageChunkResponse{
		Handle:         req.Handle,
		AcceptedIndex:  req.Index,
		NextChunkIndex: int32(entry.nextChunkIndex),
		ReceivedBytes:  entry.receivedBytes,
	}
	m.mu.Unlock()
	return resp, nil
}

// Abort cancels an active stage owned by caller before its serialized write admission.
func (m *InboundStageManager) Abort(caller InboundStageCaller, handle string) error {
	if caller.CredentialHash == "" || caller.UserID <= 0 {
		return ErrInboundStageForbidden
	}
	if !isStageHandle(handle) {
		return ErrInboundStageInvalid
	}
	m.mu.Lock()
	stale := m.sweepLocked(m.now(), database.ConnectionGeneration())
	entry, ok := m.stages[handle]
	if !ok {
		if rec, exists := m.receipts[handle]; exists {
			if !rec.matchesCaller(caller) {
				m.mu.Unlock()
				m.releaseFiles(stale)
				return ErrInboundStageForbidden
			}
			m.mu.Unlock()
			m.releaseFiles(stale)
			return ErrInboundStageStale
		}
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil
	}
	if !entry.matchesCaller(caller) {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return ErrInboundStageForbidden
	}
	if entry.admitted {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return ErrInboundStageBusy
	}
	entry.aborted = true
	var releases []inboundStageRelease
	if !entry.inUse {
		m.stopTimerLocked(entry)
		if path, ok := m.detachEntryLocked(entry); ok {
			releases = append(releases, inboundStageRelease{path: path, bytes: entry.totalBytes})
		}
	}
	m.mu.Unlock()
	m.releaseFiles(stale)
	m.releaseFiles(releases)
	return nil
}

// StageApplyFunc validates and applies a decoded staged inbound via existing service paths.
type StageApplyFunc func(ctx context.Context, op nodepb.InboundStageOperation, inbound *model.Inbound, precond func(tx *gorm.DB) error) (applied *model.Inbound, outcome InboundApplyOutcome, err error)

// Commit seals, verifies, decodes, and commits a staged inbound once via applyFn.
func (m *InboundStageManager) Commit(ctx context.Context, caller InboundStageCaller, req *nodepb.InboundStageCommitRequest, applyFn StageApplyFunc) (*nodepb.InboundStageCommitResponse, error) {
	if caller.CredentialHash == "" || caller.UserID <= 0 {
		return nil, ErrInboundStageForbidden
	}
	if databaseRestoring() {
		return nil, ErrInboundStageBusy
	}
	if req == nil || !isStageHandle(req.Handle) || !isLowerHexSHA256(req.PayloadSha256) || req.TotalBytes <= 0 {
		return nil, ErrInboundStageInvalid
	}
	dbGen := database.ConnectionGeneration()

	m.mu.Lock()
	stale := m.sweepLocked(m.now(), dbGen)
	if rec, ok := m.receipts[req.Handle]; ok {
		if !rec.matchesCaller(caller) {
			m.mu.Unlock()
			m.releaseFiles(stale)
			return nil, ErrInboundStageForbidden
		}
		if rec.dbGen != dbGen || rec.payloadSHA256 != req.PayloadSha256 || rec.totalBytes != req.TotalBytes {
			delete(m.receipts, req.Handle)
			if cur, exists := m.byApplied[rec.lastAppliedTarget]; exists && cur == rec {
				delete(m.byApplied, rec.lastAppliedTarget)
			}
			m.mu.Unlock()
			m.releaseFiles(stale)
			return nil, ErrInboundStageStale
		}
		abortGen := m.abortGen
		m.mu.Unlock()
		m.releaseFiles(stale)
		releaseHeavy, ok := m.tryAcquireHeavyGate()
		if !ok {
			return nil, ErrInboundStageBusy
		}
		defer releaseHeavy()
		if !m.verifyReceiptStillCurrent(ctx, rec) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			m.mu.Lock()
			delete(m.receipts, req.Handle)
			if cur, ok := m.byApplied[rec.lastAppliedTarget]; ok && cur == rec {
				delete(m.byApplied, rec.lastAppliedTarget)
			}
			m.mu.Unlock()
			return nil, ErrInboundStageStale
		}
		resolved := verifyStagedOutcomeLive(ctx, rec.outcome)
		if err := m.confirmReplay(ctx, rec, abortGen); err != nil {
			return nil, err
		}
		return &nodepb.InboundStageCommitResponse{
			InboundId:      int64(resolved.InboundID),
			Tag:            resolved.Tag,
			PayloadSha256:  rec.payloadSHA256,
			Committed:      true,
			RuntimeOutcome: stageRuntimeOutcome(resolved),
		}, nil
	}
	entry, ok := m.stages[req.Handle]
	if !ok {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageStale
	}
	if !entry.matchesCaller(caller) {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageForbidden
	}
	if entry.aborted || entry.inUse || entry.admitted || !m.now().Before(entry.expiresAt) {
		stageErr := ErrInboundStageStale
		if entry.admitted || (entry.inUse && !entry.aborted && m.now().Before(entry.expiresAt)) {
			stageErr = ErrInboundStageBusy
		}
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, stageErr
	}
	if subtle.ConstantTimeCompare([]byte(entry.payloadSHA256), []byte(req.PayloadSha256)) != 1 ||
		entry.totalBytes != req.TotalBytes ||
		entry.nextChunkIndex != entry.chunkCount ||
		entry.receivedBytes != entry.totalBytes {
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageIntegrity
	}
	// Serialize large decode and commit globally without blocking other endpoints.
	select {
	case m.commitGate <- struct{}{}:
	default:
		m.mu.Unlock()
		m.releaseFiles(stale)
		return nil, ErrInboundStageBusy
	}
	entry.inUse = true
	limits := m.limits
	m.mu.Unlock()
	m.releaseFiles(stale)

	defer func() { <-m.commitGate }()
	defer m.finishStageUse(entry, true)

	pbReq, err := decodeVerifiedStageSpool(entry.spoolPath, entry.totalBytes, entry.payloadSHA256)
	if err != nil {
		return nil, err
	}

	inbound := &model.Inbound{}
	panelruntime.InboundConfigPushFromProto(pbReq, inbound)
	if !wirecodec.IsStagedInboundProtocol(string(inbound.Protocol)) {
		return nil, ErrInboundStageInvalid
	}
	inbound.UserId = caller.UserID
	inbound.NodeID = nil
	if entry.op == nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE {
		inbound.Id = entry.targetID
	} else {
		inbound.Id = 0
		if inbound.Tag != entry.targetTag {
			return nil, ErrInboundStageIntegrity
		}
	}

	memberships, err := validateStagedVLESSPayloadBounded(inbound, limits)
	if err != nil {
		return nil, err
	}
	if memberships != entry.membershipCount {
		return nil, ErrInboundStageIntegrity
	}

	precond := func(tx *gorm.DB) error {
		if database.ConnectionGeneration() != entry.dbGen {
			return ErrInboundStageStale
		}
		switch entry.op {
		case nodepb.InboundStageOperation_INBOUND_STAGE_OP_ADD:
			if !wirecodec.IsStagedInboundProtocol(string(inbound.Protocol)) {
				return ErrInboundStageInvalid
			}
			var count int64
			if err := tx.Model(&model.Inbound{}).Where("tag = ?", entry.targetTag).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return ErrInboundStageStale
			}
		case nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE:
			var stored model.Inbound
			if err := tx.Model(&model.Inbound{}).Where("id = ?", entry.targetID).Take(&stored).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrInboundStageStale
				}
				return err
			}
			if !wirecodec.IsStagedInboundProtocol(string(stored.Protocol)) ||
				!wirecodec.IsStagedInboundProtocol(string(inbound.Protocol)) {
				return ErrInboundStageInvalid
			}
			if stored.NodeID != nil || stored.UserId != caller.UserID ||
				stored.Tag != entry.baseline.tag ||
				stored.Protocol != entry.baseline.protocol ||
				stored.SnapshotRevision != entry.baseline.snapshotRev {
				return ErrInboundStageStale
			}
			currentSum, found, err := inboundPushStateSumStrict(tx, stored.Id)
			if err != nil {
				return err
			}
			if !found || currentSum != entry.baseline.stateSum {
				return ErrInboundStageStale
			}
		default:
			return ErrInboundStageInvalid
		}
		return m.confirmStageAdmission(entry)
	}

	applied, applyOutcome, err := applyFn(ctx, entry.op, inbound, precond)
	if err != nil {
		return nil, err
	}
	if applied == nil {
		return nil, ErrInboundStageInvalid
	}

	verifyCtx, cancelVerify := context.WithTimeout(context.WithoutCancel(ctx), stagePostCommitVerifyTimeout)
	defer cancelVerify()

	outcome := applyOutcome
	shouldStoreReceipt := !applyOutcome.ApplyFailed && (applyOutcome.RuntimeApplied || applyOutcome.NeedRestart)
	validProof := outcome.HasCommitProof &&
		outcome.DBGeneration == entry.dbGen &&
		outcome.InboundID == applied.Id &&
		outcome.Tag == applied.Tag &&
		outcome.Protocol == applied.Protocol &&
		outcome.CommittedState != ([32]byte{})
	if validProof && !outcome.ApplyFailed {
		current, err := m.inboundApplyProofStillCurrent(verifyCtx, outcome)
		if err != nil || !current {
			validProof = false
		}
	}
	if validProof && !outcome.ApplyFailed {
		outcome = verifyStagedOutcomeLive(verifyCtx, outcome)
		// Re-verify DB digest after live check so superseded SQL never stores a stale receipt.
		current, err := m.inboundApplyProofStillCurrent(verifyCtx, outcome)
		if err != nil || !current {
			validProof = false
		}
	}
	if !validProof {
		outcome.RuntimeApplied = false
		outcome.NeedRestart = true
		outcome.HasXrayFence = false
	} else if shouldStoreReceipt {
		rec := &inboundStageReceipt{
			handle:            entry.handle,
			caller:            caller,
			dbGen:             entry.dbGen,
			payloadSHA256:     entry.payloadSHA256,
			totalBytes:        entry.totalBytes,
			outcome:           applyOutcome,
			createdAt:         m.now(),
			lastAppliedTarget: stageTargetKey{op: nodepb.InboundStageOperation_INBOUND_STAGE_OP_UPDATE, targetID: outcome.InboundID},
		}
		m.storeReceipt(rec)
	}
	return &nodepb.InboundStageCommitResponse{
		InboundId:      int64(applied.Id),
		Tag:            applied.Tag,
		PayloadSha256:  entry.payloadSHA256,
		Committed:      true,
		RuntimeOutcome: stageRuntimeOutcome(outcome),
	}, nil
}

func (m *InboundStageManager) confirmStageAdmission(entry *inboundStageEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry == nil || entry.detached || entry.aborted || entry.admitted ||
		m.stages[entry.handle] != entry || m.byTarget[entry.targetKey()] != entry.handle {
		return ErrInboundStageStale
	}
	if entry.dbGen != database.ConnectionGeneration() || !m.now().Before(entry.expiresAt) {
		entry.aborted = true
		return ErrInboundStageStale
	}
	entry.admitted = true
	m.stopTimerLocked(entry)
	return nil
}

// inboundApplyProofStillCurrent checks supersession only; the receipt keeps the transaction digest.
func (m *InboundStageManager) inboundApplyProofStillCurrent(ctx context.Context, outcome InboundApplyOutcome) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	end, ok := BeginDatabaseWork()
	if !ok {
		return false, nil
	}
	defer end()
	if !outcome.HasCommitProof || database.ConnectionGeneration() != outcome.DBGeneration {
		return false, nil
	}
	sum, found, err := inboundPushStateSumStrict(database.GetDB().WithContext(ctx), outcome.InboundID)
	if err != nil {
		return false, err
	}
	if !found || sum == ([32]byte{}) {
		return false, nil
	}
	return sum == outcome.CommittedState, nil
}

func (m *InboundStageManager) storeReceipt(rec *inboundStageReceipt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.receipts) >= maxInboundStageReceipts {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range m.receipts {
			if oldestKey == "" || v.createdAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.createdAt
			}
		}
		if oldestKey != "" {
			if old := m.receipts[oldestKey]; old != nil {
				if cur, ok := m.byApplied[old.lastAppliedTarget]; ok && cur == old {
					delete(m.byApplied, old.lastAppliedTarget)
				}
			}
			delete(m.receipts, oldestKey)
		}
	}
	m.receipts[rec.handle] = rec
	m.byApplied[rec.lastAppliedTarget] = rec
}

func (m *InboundStageManager) verifyReceiptStillCurrent(ctx context.Context, rec *inboundStageReceipt) bool {
	if rec == nil || !rec.outcome.HasCommitProof || rec.outcome.CommittedState == ([32]byte{}) {
		return false
	}
	current, err := m.inboundApplyProofStillCurrent(ctx, rec.outcome)
	return err == nil && current
}

func (m *InboundStageManager) confirmReplay(ctx context.Context, rec *inboundStageReceipt, abortGen uint64) error {
	current := m.verifyReceiptStillCurrent(ctx, rec)
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !current || rec.dbGen != database.ConnectionGeneration() ||
		abortGen != m.abortGen || m.receipts[rec.handle] != rec {
		return ErrInboundStageStale
	}
	return nil
}

func stageRuntimeOutcome(outcome InboundApplyOutcome) nodepb.InboundStageRuntimeOutcome {
	if outcome.RuntimeApplied && !outcome.ApplyFailed {
		return nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED
	}
	return nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING
}

func (r *inboundStageReceipt) matchesCaller(caller InboundStageCaller) bool {
	return caller.UserID > 0 &&
		r.caller.UserID == caller.UserID &&
		r.caller.MasterGuid == caller.MasterGuid &&
		subtle.ConstantTimeCompare([]byte(r.caller.CredentialHash), []byte(caller.CredentialHash)) == 1
}

func validateStagedVLESSPayloadBounded(inbound *model.Inbound, limits InboundStageLimits) (int, error) {
	maxMeta := limits.MaxMetadataBytes
	if maxMeta <= 0 {
		maxMeta = wirecodec.StageMaxMetadataBytes
	}
	maxTokens := limits.MaxNonRosterTokens
	if maxTokens <= 0 {
		maxTokens = wirecodec.StageMaxNonRosterTokens
	}
	maxClientTokens := limits.MaxClientTokens
	if maxClientTokens <= 0 {
		maxClientTokens = wirecodec.StageMaxClientTokens
	}
	count, err := wirecodec.ValidateStagedVLESSPayload(
		inbound.Settings,
		inbound.StreamSettings,
		inbound.Sniffing,
		limits.MaxMemberships,
		maxMeta,
		maxTokens,
		maxClientTokens,
	)
	if errors.Is(err, wirecodec.ErrStageMembershipLimit) || errors.Is(err, wirecodec.ErrStageMetadataLimit) {
		return 0, ErrInboundStageTooLarge
	}
	if err != nil {
		return 0, ErrInboundStageInvalid
	}
	return count, nil
}

func writeStageChunkAt(path string, data []byte, offset int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, writeErr := f.WriteAt(data, offset)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return closeErr
}

func decodeVerifiedStageSpool(path string, totalBytes int64, wantSHA256 string) (*nodepb.InboundConfigPushRequest, error) {
	raw, err := readVerifiedStageSpool(path, totalBytes, wantSHA256)
	if err != nil {
		return nil, err
	}
	var pbReq nodepb.InboundConfigPushRequest
	if err := (proto.UnmarshalOptions{RecursionLimit: 32}).Unmarshal(raw, &pbReq); err != nil || len(pbReq.ProtoReflect().GetUnknown()) > 0 {
		return nil, ErrInboundStageInvalid
	}
	return &pbReq, nil
}

func readVerifiedStageSpool(path string, totalBytes int64, wantSHA256 string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrInboundStageStale
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, totalBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != totalBytes {
		return nil, ErrInboundStageIntegrity
	}
	if subtle.ConstantTimeCompare([]byte(wirecodec.Sha256Hex(raw)), []byte(wantSHA256)) != 1 {
		return nil, ErrInboundStageIntegrity
	}
	return raw, nil
}

func stageIncarnation(bootID string, dbGen uint64) string {
	return bootID + ":" + strconv.FormatUint(dbGen, 10)
}

func stageBaselineDigest(op, bootID string, dbGen uint64, receiverGuid string, userID, inboundID int, tag, snapshotRev string, stateSum [32]byte) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, v := range []any{"inbound-stage-baseline-v1", op, bootID, dbGen, receiverGuid, userID, inboundID, tag, snapshotRev, hex.EncodeToString(stateSum[:])} {
		_ = enc.Encode(v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func randomStageHex(byteLen int) string {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		var fallback bytes.Buffer
		fallback.WriteString(strconv.FormatInt(time.Now().UnixNano(), 16))
		sum := sha256.Sum256(fallback.Bytes())
		return hex.EncodeToString(sum[:min(byteLen, len(sum))])
	}
	return hex.EncodeToString(buf)
}

func isLowerHexSHA256(s string) bool {
	return isLowerHexLen(s, sha256.Size*2)
}

func isStageHandle(s string) bool {
	return isLowerHexLen(s, 32)
}

func isLowerHexLen(s string, want int) bool {
	if len(s) != want {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
