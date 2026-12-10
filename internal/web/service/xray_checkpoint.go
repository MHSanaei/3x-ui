package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	xrayCheckpointVersion  = 4
	xrayCheckpointName     = "xray-checkpoint.json"
	xrayCheckpointEpochKey = "xrayCheckpointEpoch"
	xrayCheckpointEpochMax = 64
	xrayCheckpointMaxBytes = 16 << 20
)

var (
	errXrayCheckpointCorrupt = errors.New("Xray checkpoint is corrupt")
	errXrayCheckpointForeign = errors.New("Xray checkpoint belongs to another panel or database")
)

type xrayCheckpointFile struct {
	Version      int             `json:"version"`
	PanelGuid    string          `json:"panelGuid"`
	Epoch        uint64          `json:"epoch"`
	Dependencies [32]byte        `json:"dependencies"`
	ConfigHash   [32]byte        `json:"configHash"`
	Config       json.RawMessage `json:"config"`
	SavedAt      time.Time       `json:"savedAt"`

	// Connection generations only identify a pool within this panel process.
	loadedGeneration uint64
}

func xrayCheckpointPath() string {
	return filepath.Join(config.GetBinFolderPath(), xrayCheckpointName)
}

func xrayCheckpointEpochPath() string {
	return filepath.Join(config.GetBinFolderPath(), "xray-checkpoint.epoch")
}

// checkpointEpoch keeps a durable anti-rollback counter outside the database.
// A same-GUID backup restore rolls the database value back while the local file
// keeps the newer value, so the old checkpoint is invalidated.
var checkpointEpochMu sync.Mutex

func (s *XrayService) checkpointEpoch(advance bool) (uint64, error) {
	checkpointEpochMu.Lock()
	defer checkpointEpochMu.Unlock()
	local, err := readCheckpointEpoch()
	if err != nil {
		return 0, err
	}
	databaseEpoch, err := checkpointDatabaseEpoch(database.GetDB())
	if err != nil {
		return 0, err
	}
	if databaseEpoch < local {
		invalidateXrayCheckpoint()
	}
	if !advance && local == databaseEpoch {
		return local, nil
	}
	next := max(local, databaseEpoch)
	if next == ^uint64(0) {
		return 0, errXrayCheckpointCorrupt
	}
	next++
	// Persist the witness first. An interrupted update is indistinguishable
	// from rollback on the next read, and cannot authorize the previous file.
	if err := writeCheckpointEpoch(next); err != nil {
		return 0, err
	}
	if err := s.settingService.saveSetting(xrayCheckpointEpochKey, strconv.FormatUint(next, 10)); err != nil {
		return 0, err
	}
	return next, nil
}

func checkpointDatabaseEpoch(db *gorm.DB) (uint64, error) {
	stored, err := getStringSetting(db, xrayCheckpointEpochKey)
	if err != nil || stored == "" {
		return 0, err
	}
	epoch, err := strconv.ParseUint(strings.TrimSpace(stored), 10, 64)
	if err != nil {
		return 0, errXrayCheckpointCorrupt
	}
	return epoch, nil
}

func readCheckpointEpoch() (uint64, error) {
	file, err := os.Open(xrayCheckpointEpochPath())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, xrayCheckpointEpochMax+1))
	if err != nil {
		return 0, err
	}
	if len(raw) == 0 || len(raw) > xrayCheckpointEpochMax {
		return 0, errXrayCheckpointCorrupt
	}
	epoch, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, errXrayCheckpointCorrupt
	}
	return epoch, nil
}

func writeCheckpointEpoch(epoch uint64) error {
	return writeXrayCheckpoint(xrayCheckpointEpochPath(), []byte(strconv.FormatUint(epoch, 10)+"\n"))
}

// saveXrayCheckpoint records only a verified effective runtime. A failed write
// costs recovery evidence; it never changes serving state.
func (s *XrayService) saveXrayCheckpoint(cfg *xray.Config) bool {
	if cfg == nil || len(cfg.InboundConfigs) == 0 {
		invalidateXrayCheckpoint()
		return false
	}
	guid, err := getStringSetting(database.GetDB(), "panelGuid")
	if err != nil || guid == "" {
		invalidateXrayCheckpoint()
		guid, err = s.settingService.GetPanelGuid()
		if err != nil {
			logger.Warning("xray checkpoint: panel identity unavailable:", err)
			return false
		}
	}
	encoded, err := json.Marshal(cfg)
	if err != nil || len(encoded) > xrayCheckpointMaxBytes {
		invalidateXrayCheckpoint()
		logger.Warningf("xray checkpoint: recovery unavailable; configuration could not be encoded within %d bytes", xrayCheckpointMaxBytes)
		return false
	}
	file := xrayCheckpointFile{
		Version: xrayCheckpointVersion, PanelGuid: guid,
		Epoch:        ^uint64(0),
		Dependencies: xrayCandidateDependencies(cfg), ConfigHash: sha256.Sum256(encoded),
		Config: encoded, SavedAt: time.Now().UTC(),
	}
	epoch, err := s.checkpointEpoch(true)
	if err != nil {
		invalidateXrayCheckpoint()
		logger.Warning("xray checkpoint: epoch unavailable:", err)
		return false
	}
	file.Epoch = epoch
	raw, err := json.Marshal(&file)
	if err != nil || len(raw) > xrayCheckpointMaxBytes {
		invalidateXrayCheckpoint()
		logger.Warningf("xray checkpoint: recovery unavailable; envelope could not be encoded within %d bytes", xrayCheckpointMaxBytes)
		return false
	}
	if err := writeXrayCheckpoint(xrayCheckpointPath(), raw); err != nil {
		invalidateXrayCheckpoint()
		logger.Warning("xray checkpoint: write failed:", err)
		return false
	}
	return true
}

func invalidateXrayCheckpoint() {
	if err := os.Remove(xrayCheckpointPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Warning("xray checkpoint: invalidation failed:", err)
	}
}

func writeXrayCheckpoint(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".xray-checkpoint-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer func() { _ = os.Remove(temp) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return syncCheckpointDirectory(dir)
}

func syncCheckpointDirectory(dir string) error {
	// Windows does not expose directory fsync through os.File.Sync.
	if runtime.GOOS == "windows" {
		return nil
	}
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func discardCheckpointBeforeRestore() error {
	path := xrayCheckpointPath()
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncCheckpointDirectory(filepath.Dir(path))
}

// readXrayCheckpoint verifies integrity, panel identity and the database
// incarnation before any stored configuration is considered for a launch.
func (s *XrayService) readXrayCheckpoint() (*xray.Config, *xrayCheckpointFile, error) {
	generation := database.ConnectionGeneration()
	epoch, err := s.checkpointEpoch(false)
	if err != nil {
		return nil, nil, err
	}
	path := xrayCheckpointPath()
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > xrayCheckpointMaxBytes {
		return nil, nil, errXrayCheckpointCorrupt
	}
	raw, err := io.ReadAll(io.LimitReader(file, xrayCheckpointMaxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > xrayCheckpointMaxBytes {
		return nil, nil, errXrayCheckpointCorrupt
	}
	var stored xrayCheckpointFile
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errXrayCheckpointCorrupt, err)
	}
	configBytes := stored.Config
	if stored.Version != xrayCheckpointVersion || len(configBytes) == 0 {
		return nil, nil, errXrayCheckpointCorrupt
	}
	if sha256.Sum256(configBytes) != stored.ConfigHash {
		return nil, nil, errXrayCheckpointCorrupt
	}
	guid, err := s.settingService.GetPanelGuid()
	if err != nil {
		return nil, nil, err
	}
	if stored.PanelGuid == "" || stored.PanelGuid != guid {
		return nil, nil, errXrayCheckpointForeign
	}
	if generation != database.ConnectionGeneration() {
		return nil, nil, errXrayCheckpointForeign
	}
	if stored.Epoch == 0 || stored.Epoch != epoch {
		return nil, nil, errXrayCheckpointForeign
	}
	var cfg xray.Config
	if err := json.Unmarshal(configBytes, &cfg); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errXrayCheckpointCorrupt, err)
	}
	normalizeCheckpointConfig(&cfg)
	if stored.Dependencies != xrayCandidateDependencies(&cfg) {
		return nil, nil, fmt.Errorf("%w: dependencies changed", errXrayCheckpointForeign)
	}
	stored.loadedGeneration = generation
	return &cfg, &stored, nil
}

func (s *XrayService) loadXrayCheckpoint() (*xray.Config, error) {
	cfg, _, err := s.readXrayCheckpoint()
	return cfg, err
}

// restoreXrayCheckpoint relaunches a verified checkpoint only after strict
// per-handler authorization, cutoff and generation checks under the launch fence.
func (s *XrayService) restoreXrayCheckpoint(event *xray.LifecycleEvent) (*xray.Process, error) {
	cfg, file, err := s.readXrayCheckpoint()
	if err != nil {
		return nil, err
	}
	if err := xray.PreflightConfig(cfg); err != nil {
		invalidateXrayCheckpoint()
		return nil, fmt.Errorf("%w: core refused the checkpoint", errXrayCheckpointForeign)
	}
	restored, err := s.restoreCheckpointConfig(cfg, file, event)
	if restored != nil {
		event.Event, event.Reason = "restored", "checkpoint"
		event.NewPID, _ = restored.LifecycleState()
		xrayState.holdBack("candidate failed and the last confirmed configuration was restored")
		s.SetToNeedReconcile()
	}
	return restored, err
}

func (s *XrayService) restoreCheckpointConfig(cfg *xray.Config, file *xrayCheckpointFile, event *xray.LifecycleEvent) (*xray.Process, error) {
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return nil, ErrDatabaseRestoring
	}
	defer end()
	db := database.GetDB()
	var recovery, launching *xray.Process
	defer func() {
		if launching != nil && (recovery == nil || !launching.IsRunning()) {
			xrayState.clearLaunching(launching)
		}
	}()
	err := withXrayRecoveryConnection(db, func(conn *gorm.DB) error {
		restored := xray.NewProcess(cfg)
		if err := restored.StartFenced(func(launch func() error) error {
			tx := conn.Begin()
			if tx.Error != nil {
				return tx.Error
			}
			defer tx.Rollback()
			if tx.Name() == database.DialectPostgres {
				lockCtx, cancelLock := context.WithTimeout(context.Background(), xrayRecoveryLockWait)
				err := tx.WithContext(lockCtx).Exec(xrayRecoveryLockInputs).Error
				timedOut := errors.Is(lockCtx.Err(), context.DeadlineExceeded)
				cancelLock()
				if err != nil {
					if timedOut && !errors.Is(err, context.DeadlineExceeded) {
						err = errors.Join(context.DeadlineExceeded, err)
					}
					return fmt.Errorf("lock Xray config inputs for checkpoint: %w", err)
				}
			}
			if database.ConnectionGeneration() != file.loadedGeneration {
				return fmt.Errorf("%w: database incarnation changed", errXrayRecoveryStale)
			}
			epoch, err := checkpointDatabaseEpoch(tx)
			if err != nil {
				return err
			}
			local, err := readCheckpointEpoch()
			if err != nil {
				return err
			}
			if epoch != file.Epoch || local != file.Epoch {
				return fmt.Errorf("%w: checkpoint epoch changed before launch", errXrayRecoveryStale)
			}
			if xrayCandidateDependencies(cfg) != file.Dependencies {
				return fmt.Errorf("%w: dependencies changed before launch", errXrayRecoveryStale)
			}
			if err := s.checkpointAuthorized(tx, cfg); err != nil {
				return fmt.Errorf("authorize checkpoint: %w", err)
			}
			dropGen := sessionDropRequestedGen.Load()
			if pendingXraySessionDrop.Load() || (dropGen != 0 && sessionDropStillUncovered(dropGen)) {
				return fmt.Errorf("%w: session cutoff is pending", errXrayRecoveryStale)
			}
			if err := checkXrayRecoveryCutoffs(tx); err != nil {
				return err
			}
			if s.beforeRecoveryCommit != nil {
				s.beforeRecoveryCommit()
			}
			launching = restored
			xrayState.setLaunching(launching)
			return launch()
		}); err != nil {
			return err
		}
		recovery = restored
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("restore Xray checkpoint: %w", err)
	}
	if recovery == nil {
		return nil, nil
	}
	sample := sampleCheckpointStamp(recovery)
	if err := s.verifyStartedXray(recovery); err != nil {
		return nil, fmt.Errorf("restore Xray checkpoint: %w", err)
	}
	xrayState.replace(recovery)
	if err := publishTuicRelayReadiness(cfg); err != nil {
		return recovery, err
	}
	checkpointReadyCore.Store(recovery)
	if sample.stillCurrent() {
		savedCheckpoint.Store(&sample)
	}
	return recovery, nil
}

// checkpointAuthorized rebuilds exactly the stored handlers from current
// authority, so a changed template, routing, outbound or node target cannot be
// rolled back by a checkpoint.
func (s *XrayService) checkpointAuthorized(tx *gorm.DB, cfg *xray.Config) error {
	stored := make(map[string]*xray.InboundConfig, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		if inbound.Tag == "" {
			return errXrayRecoveryStale
		}
		if _, duplicate := stored[inbound.Tag]; duplicate {
			return errXrayRecoveryStale
		}
		stored[inbound.Tag] = inbound
	}
	authority, err := s.buildXrayConfigFrom(tx, true, func(inbound *model.Inbound) bool {
		_, needed := stored[inbound.Tag]
		return needed
	})
	if err != nil {
		return fmt.Errorf("%w: current authority cannot be rebuilt: %w", errXrayRecoveryStale, err)
	}
	if !checkpointSameGlobals(cfg, authority) {
		return fmt.Errorf("%w: global authority changed", errXrayRecoveryStale)
	}
	current := make(map[string]*xray.InboundConfig, len(authority.InboundConfigs))
	for i := range authority.InboundConfigs {
		current[authority.InboundConfigs[i].Tag] = &authority.InboundConfigs[i]
	}
	inbounds, err := s.inboundService.getAllInbounds(tx, false)
	if err != nil {
		return err
	}
	rows := make(map[string]*model.Inbound, len(inbounds))
	for _, row := range inbounds {
		if row.Tag != "" {
			rows[row.Tag] = row
		}
	}
	for i := range cfg.InboundConfigs {
		storedInbound := &cfg.InboundConfigs[i]
		expected := current[storedInbound.Tag]
		if expected == nil {
			return fmt.Errorf("%w: handler %q cannot be rebuilt from current authority", errXrayRecoveryStale, storedInbound.Tag)
		}
		if row := rows[storedInbound.Tag]; row != nil && (row.Protocol == model.TUIC || row.Protocol == model.AmneziaWG) {
			if err := mergeCheckpointSidecarHandler(storedInbound, expected); err != nil {
				return err
			}
			if err := s.checkpointSidecarCanonical(tx, row, storedInbound); err != nil {
				return err
			}
			continue
		}
		if !checkpointSameHandler(expected, storedInbound) {
			return fmt.Errorf("%w: handler %q changed", errXrayRecoveryStale, storedInbound.Tag)
		}
	}
	return nil
}

// checkpointSameGlobals compares every non-inbound section, including the
// current routing and outbound authority a restore must not roll back.
func checkpointSameGlobals(stored, current *xray.Config) bool {
	if stored == nil || current == nil {
		return false
	}
	sections := [][2]json_util.RawMessage{
		{stored.LogConfig, current.LogConfig},
		{stored.RouterConfig, current.RouterConfig},
		{stored.DNSConfig, current.DNSConfig},
		{stored.OutboundConfigs, current.OutboundConfigs},
		{stored.Transport, current.Transport},
		{stored.Policy, current.Policy},
		{stored.API, current.API},
		{stored.Stats, current.Stats},
		{stored.Reverse, current.Reverse},
		{stored.FakeDNS, current.FakeDNS},
		{stored.Observatory, current.Observatory},
		{stored.BurstObservatory, current.BurstObservatory},
		{stored.Metrics, current.Metrics},
		{stored.Geodata, current.Geodata},
		{stored.Env, current.Env},
	}
	for _, section := range sections {
		if normalizedJSON(section[0]) != normalizedJSON(section[1]) {
			return false
		}
	}
	return true
}

// mergeCheckpointSidecarHandler keeps the stored bridge identity but replaces
// its process-scoped credentials with the current ones after roster equality.
func mergeCheckpointSidecarHandler(stored, expected *xray.InboundConfig) error {
	if stored.Protocol != expected.Protocol || stored.Port != expected.Port ||
		normalizedJSON(stored.Listen) != normalizedJSON(expected.Listen) || stored.Tag != expected.Tag ||
		normalizedJSON(stored.StreamSettings) != normalizedJSON(expected.StreamSettings) ||
		normalizedJSON(stored.Sniffing) != normalizedJSON(expected.Sniffing) {
		return errXrayRecoveryStale
	}
	storedUsers, err := socksAccountUsers(stored.Settings)
	if err != nil {
		return errXrayRecoveryStale
	}
	expectedUsers, err := socksAccountUsers(expected.Settings)
	if err != nil {
		return err
	}
	if !mapsEqual(storedUsers, expectedUsers) {
		return errXrayRecoveryStale
	}
	stored.Settings = expected.Settings
	stored.TuicRelay = expected.TuicRelay
	stored.TuicInboundID = expected.TuicInboundID
	return nil
}

// checkpointSidecarCanonical keeps relay accounts inside the canonical enabled
// roster; the inbound settings blob can outlive a disabled client.
func (s *XrayService) checkpointSidecarCanonical(tx *gorm.DB, row *model.Inbound, handler *xray.InboundConfig) error {
	users, err := socksAccountUsers(handler.Settings)
	if err != nil {
		return errXrayRecoveryStale
	}
	allowed := make(map[string]struct{})
	switch row.Protocol {
	case model.TUIC:
		clients, err := s.inboundService.clientService.ListForInbound(tx, row.Id)
		if err != nil {
			return err
		}
		for _, client := range clients {
			if client.Enable && tuic.ValidateRelayEmail(client.Email) == nil {
				allowed[client.Email] = struct{}{}
			}
		}
	case model.AmneziaWG:
		instance, ok := amneziawg.InstanceFromInbound(row)
		if !ok {
			return errXrayRecoveryStale
		}
		for _, peer := range instance.Peers {
			if peer.Email != "" {
				allowed[peer.Email] = struct{}{}
			}
		}
	}
	declared := make([]string, 0, len(users))
	for email := range users {
		declared = append(declared, email)
	}
	disabled, err := trafficDisabledEmails(tx, declared)
	if err != nil {
		return err
	}
	for email := range users {
		if _, off := disabled[email]; off {
			return errXrayRecoveryStale
		}
		if _, ok := allowed[email]; !ok {
			return errXrayRecoveryStale
		}
	}
	return nil
}

func socksAccountUsers(settings []byte) (map[string]struct{}, error) {
	var parsed struct {
		Accounts []struct {
			User string `json:"user"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(settings, &parsed); err != nil {
		return nil, err
	}
	users := make(map[string]struct{}, len(parsed.Accounts))
	for _, account := range parsed.Accounts {
		users[account.User] = struct{}{}
	}
	return users, nil
}

func mapsEqual(left, right map[string]struct{}) bool {
	if len(left) != len(right) {
		return false
	}
	for key := range left {
		if _, ok := right[key]; !ok {
			return false
		}
	}
	return true
}

// checkpointSameHandler compares effective handlers semantically: checkpoint
// serialization compacts raw JSON, so byte equality would reject every restore.
func checkpointSameHandler(left, right *xray.InboundConfig) bool {
	return left.Port == right.Port && left.Protocol == right.Protocol && left.Tag == right.Tag &&
		normalizedJSON(left.Listen) == normalizedJSON(right.Listen) &&
		normalizedJSON(left.Settings) == normalizedJSON(right.Settings) &&
		normalizedJSON(left.StreamSettings) == normalizedJSON(right.StreamSettings) &&
		normalizedJSON(left.Sniffing) == normalizedJSON(right.Sniffing)
}

func normalizedJSON(raw json_util.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	return string(encoded)
}

// normalizeCheckpointConfig maps JSON null back to an absent section, so a
// loaded checkpoint compares equal to the config that was saved.
func normalizeCheckpointConfig(cfg *xray.Config) {
	sections := []*json_util.RawMessage{
		&cfg.LogConfig, &cfg.RouterConfig, &cfg.DNSConfig, &cfg.OutboundConfigs, &cfg.Transport,
		&cfg.Policy, &cfg.API, &cfg.Stats, &cfg.Reverse, &cfg.FakeDNS, &cfg.Observatory,
		&cfg.BurstObservatory, &cfg.Metrics, &cfg.Geodata, &cfg.Env,
	}
	for _, section := range sections {
		if len(*section) == 0 || bytes.Equal(*section, []byte("null")) {
			*section = nil
		}
	}
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		for _, section := range []*json_util.RawMessage{&inbound.Listen, &inbound.Settings, &inbound.StreamSettings, &inbound.Sniffing} {
			if len(*section) == 0 || bytes.Equal(*section, []byte("null")) {
				*section = nil
			}
		}
	}
}
