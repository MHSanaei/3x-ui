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
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	xrayCheckpointVersion  = 2
	xrayCheckpointName     = "xray-checkpoint.json"
	xrayCheckpointMaxBytes = 16 << 20
)

var (
	errXrayCheckpointCorrupt = errors.New("Xray checkpoint is corrupt")
	errXrayCheckpointForeign = errors.New("Xray checkpoint belongs to another panel or database")
)

type xrayCheckpointFile struct {
	Version            int       `json:"version"`
	PanelGuid          string    `json:"panelGuid"`
	DatabaseGeneration uint64    `json:"databaseGeneration"`
	Dependencies       [32]byte  `json:"dependencies"`
	ConfigHash         [32]byte  `json:"configHash"`
	Config             string    `json:"config"`
	SavedAt            time.Time `json:"savedAt"`
}

func xrayCheckpointPath() string {
	return filepath.Join(config.GetBinFolderPath(), xrayCheckpointName)
}

// saveXrayCheckpoint records only a verified effective runtime. A failed write
// costs recovery evidence; it never changes serving state.
func (s *XrayService) saveXrayCheckpoint(cfg *xray.Config) {
	if cfg == nil || len(cfg.InboundConfigs) == 0 {
		invalidateXrayCheckpoint()
		return
	}
	guid, err := getStringSetting(database.GetDB(), "panelGuid")
	if err != nil || guid == "" {
		invalidateXrayCheckpoint()
		guid, err = s.settingService.GetPanelGuid()
		if err != nil {
			logger.Warning("xray checkpoint: panel identity unavailable:", err)
			return
		}
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		invalidateXrayCheckpoint()
		logger.Warning("xray checkpoint: configuration is not persistable")
		return
	}
	file := xrayCheckpointFile{
		Version: xrayCheckpointVersion, PanelGuid: guid,
		DatabaseGeneration: database.ConnectionGeneration(),
		Dependencies:       xrayCandidateDependencies(cfg), ConfigHash: sha256.Sum256(encoded),
		Config: string(encoded), SavedAt: time.Now().UTC(),
	}
	raw, err := json.Marshal(&file)
	if err != nil || len(raw) > xrayCheckpointMaxBytes {
		invalidateXrayCheckpoint()
		logger.Warning("xray checkpoint: configuration is not persistable")
		return
	}
	if err := writeXrayCheckpoint(xrayCheckpointPath(), raw); err != nil {
		invalidateXrayCheckpoint()
		logger.Warning("xray checkpoint: write failed:", err)
	}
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
	if dirHandle, err := os.Open(dir); err == nil {
		// A directory sync failure only weakens durability across power loss.
		_ = dirHandle.Sync()
		_ = dirHandle.Close()
	}
	return nil
}

// readXrayCheckpoint verifies integrity, panel identity and the database
// incarnation before any stored configuration is considered for a launch.
func (s *XrayService) readXrayCheckpoint() (*xray.Config, *xrayCheckpointFile, error) {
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
	configBytes := []byte(stored.Config)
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
	if stored.DatabaseGeneration != database.ConnectionGeneration() {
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
	var recovery *xray.Process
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
			if database.ConnectionGeneration() != file.DatabaseGeneration {
				return fmt.Errorf("%w: database incarnation changed", errXrayRecoveryStale)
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
	if err := s.verifyStartedXray(recovery); err != nil {
		return nil, fmt.Errorf("restore Xray checkpoint: %w", err)
	}
	xrayState.replace(recovery)
	if err := publishTuicRelayReadiness(cfg); err != nil {
		return recovery, err
	}
	return recovery, nil
}

// checkpointAuthorized rebuilds every handler from current authority, independent
// of the possibly unbuildable template, and rejects anything it cannot recreate.
func (s *XrayService) checkpointAuthorized(tx *gorm.DB, cfg *xray.Config) error {
	inbounds, err := s.inboundService.getAllInbounds(tx, false)
	if err != nil {
		return err
	}
	rows := make(map[string]*model.Inbound, len(inbounds))
	for _, row := range inbounds {
		if row.Tag == "" {
			continue
		}
		if _, duplicate := rows[row.Tag]; duplicate {
			return errXrayRecoveryStale
		}
		rows[row.Tag] = row
	}
	storedByTag := make(map[string]*xray.InboundConfig, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		stored := &cfg.InboundConfigs[i]
		if _, duplicate := storedByTag[stored.Tag]; duplicate {
			return errXrayRecoveryStale
		}
		storedByTag[stored.Tag] = stored
	}
	current := make(map[string]*xray.InboundConfig, len(inbounds))
	for _, row := range inbounds {
		if !row.Enable || row.NodeID != nil || servedOutsideXray(row.Protocol) {
			continue
		}
		handler, _, err := s.buildXrayInbound(tx, row)
		if err != nil {
			return err
		}
		if validateXDriveInbound(handler.Protocol, string(handler.Settings), string(handler.StreamSettings)) != nil {
			continue
		}
		current[handler.Tag] = handler
	}
	if err := s.addCheckpointSidecarHandlers(tx, cfg, inbounds, storedByTag, current); err != nil {
		return err
	}

	for i := range cfg.InboundConfigs {
		stored := &cfg.InboundConfigs[i]
		if stored.Tag == PanelEgressInboundTag {
			ok, err := checkpointPanelEgressAuthorized(tx, cfg, stored)
			if err != nil {
				return err
			}
			if !ok {
				return errXrayRecoveryStale
			}
			continue
		}
		row := rows[stored.Tag]
		if row == nil {
			if err := checkpointTemplateHandlerAuthorized(tx, stored); err != nil {
				return err
			}
			continue
		}
		if !row.Enable || row.NodeID != nil {
			return fmt.Errorf("%w: handler %q is no longer local and enabled", errXrayRecoveryStale, stored.Tag)
		}
		expected := current[stored.Tag]
		if expected == nil {
			return fmt.Errorf("%w: handler %q cannot be rebuilt", errXrayRecoveryStale, stored.Tag)
		}
		if row.Protocol == model.TUIC || row.Protocol == model.AmneziaWG {
			if err := mergeCheckpointSidecarHandler(stored, expected); err != nil {
				return err
			}
			continue
		}
		if !checkpointSameHandler(expected, stored) {
			return fmt.Errorf("%w: handler %q changed", errXrayRecoveryStale, stored.Tag)
		}
	}
	return nil
}

// addCheckpointSidecarHandlers rebuilds TUIC/AWG/MTProto bridges from the stored
// account set, which must still be a subset of current authority.
func (s *XrayService) addCheckpointSidecarHandlers(tx *gorm.DB, cfg *xray.Config, inbounds []*model.Inbound, stored map[string]*xray.InboundConfig, current map[string]*xray.InboundConfig) error {
	for _, row := range inbounds {
		if !row.Enable || row.NodeID != nil {
			continue
		}
		switch row.Protocol {
		case model.TUIC:
			handler, err := s.checkpointTuicHandler(tx, cfg, row, stored[row.Tag])
			if err != nil {
				return err
			}
			if handler != nil {
				current[row.Tag] = handler
			}
		case model.AmneziaWG:
			handler, err := checkpointAmneziawgHandler(tx, row, stored[row.Tag])
			if err != nil {
				return err
			}
			if handler != nil {
				current[row.Tag] = handler
			}
		case model.MTProto:
			if handler := checkpointMtprotoHandler(row); handler != nil {
				current[row.Tag] = handler
			}
		}
	}
	return nil
}

func checkpointMtprotoHandler(row *model.Inbound) *xray.InboundConfig {
	var parsed struct {
		RouteThroughXray bool `json:"routeThroughXray"`
		RouteXrayPort    int  `json:"routeXrayPort"`
	}
	if json.Unmarshal([]byte(row.Settings), &parsed) != nil || !parsed.RouteThroughXray || parsed.RouteXrayPort <= 0 || row.Tag == "" {
		return nil
	}
	return &xray.InboundConfig{
		Listen: json_util.RawMessage(`"127.0.0.1"`), Port: parsed.RouteXrayPort,
		Protocol: "socks", Settings: json_util.RawMessage(mtprotoEgressSocksSettings), Tag: row.Tag,
	}
}

func checkpointRelayIdentity(stored *xray.InboundConfig, tag string, port int, sniffing string) bool {
	return stored.Protocol == "socks" && stored.Tag == tag && stored.Port == port &&
		normalizedJSON(stored.Listen) == "\"127.0.0.1\"" &&
		normalizedJSON(stored.Sniffing) == normalizedJSON(json_util.RawMessage(sniffing)) &&
		len(nonNull(stored.StreamSettings)) == 0
}

func (s *XrayService) checkpointTuicHandler(tx *gorm.DB, cfg *xray.Config, row *model.Inbound, stored *xray.InboundConfig) (*xray.InboundConfig, error) {
	if stored == nil || !checkpointRelayIdentity(stored, row.Tag, tuic.SOCKSPortForInbound(row.Id), tuicEgressSniffingSettings) {
		return nil, nil
	}
	users, err := socksAccountUsers(stored.Settings)
	if err != nil {
		return nil, errXrayRecoveryStale
	}
	if len(users) == 0 {
		return nil, nil
	}
	clients, err := s.inboundService.clientService.ListForInbound(tx, row.Id)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(clients))
	for _, client := range clients {
		if client.Enable && tuic.ValidateRelayEmail(client.Email) == nil {
			allowed[client.Email] = struct{}{}
		}
	}
	declared := make([]string, 0, len(users))
	for email := range users {
		declared = append(declared, email)
	}
	disabled, err := trafficDisabledEmails(tx, declared)
	if err != nil {
		return nil, err
	}
	emails := make([]string, 0, len(users))
	for email := range users {
		if _, off := disabled[email]; off {
			return nil, errXrayRecoveryStale
		}
		if _, ok := allowed[email]; !ok {
			return nil, errXrayRecoveryStale
		}
		emails = append(emails, email)
	}
	slices.Sort(emails)
	level, err := tuicRelayPolicyLevel(&xray.Config{Policy: cfg.Policy})
	if err != nil {
		return nil, err
	}
	settings, err := tuic.SocksInboundSettings(emails, tuic.SocksPassword(), level)
	if err != nil {
		return nil, err
	}
	return &xray.InboundConfig{
		Listen: json_util.RawMessage("\"127.0.0.1\""), Port: tuic.SOCKSPortForInbound(row.Id),
		Protocol: "socks", Settings: settings, Sniffing: json_util.RawMessage(tuicEgressSniffingSettings),
		Tag: row.Tag, TuicRelay: true, TuicInboundID: row.Id,
	}, nil
}

func checkpointAmneziawgHandler(tx *gorm.DB, row *model.Inbound, stored *xray.InboundConfig) (*xray.InboundConfig, error) {
	if stored == nil || !checkpointRelayIdentity(stored, row.Tag, amneziawgnet.SOCKSPortForInbound(row.Id), amneziawgEgressSniffingSettings) {
		return nil, nil
	}
	instance, ok := amneziawg.InstanceFromInbound(row)
	if !ok || instance.KernelMode {
		return nil, nil
	}
	users, err := socksAccountUsers(stored.Settings)
	if err != nil {
		return nil, errXrayRecoveryStale
	}
	if len(users) == 0 {
		return nil, nil
	}
	allowed := make(map[string]struct{}, len(instance.Peers))
	for _, peer := range instance.Peers {
		if peer.Email != "" {
			allowed[peer.Email] = struct{}{}
		}
	}
	declared := make([]string, 0, len(users))
	for email := range users {
		declared = append(declared, email)
	}
	disabled, err := trafficDisabledEmails(tx, declared)
	if err != nil {
		return nil, err
	}
	emails := make([]string, 0, len(users))
	for email := range users {
		if _, off := disabled[email]; off {
			return nil, errXrayRecoveryStale
		}
		if _, ok := allowed[email]; !ok {
			return nil, errXrayRecoveryStale
		}
		emails = append(emails, email)
	}
	slices.Sort(emails)
	settings, err := amneziawgnet.SocksInboundSettings(emails, amneziawgnet.SocksPassword())
	if err != nil {
		return nil, err
	}
	return &xray.InboundConfig{
		Listen: json_util.RawMessage("\"127.0.0.1\""), Port: amneziawgnet.SOCKSPortForInbound(row.Id),
		Protocol: "socks", Settings: settings, Sniffing: json_util.RawMessage(amneziawgEgressSniffingSettings), Tag: row.Tag,
	}, nil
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

func checkpointPanelEgressAuthorized(tx *gorm.DB, cfg *xray.Config, inbound *xray.InboundConfig) (bool, error) {
	egress, err := getStringSetting(tx, "panelOutbound")
	if err != nil {
		return false, err
	}
	if egress == "" {
		return false, nil
	}
	// Rebuild the bridge from the stored outbound/routing authority. A changed
	// panel target or a removed routing rule must reject the old bridge.
	current := *cfg
	current.InboundConfigs = make([]xray.InboundConfig, 0, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Tag != PanelEgressInboundTag {
			current.InboundConfigs = append(current.InboundConfigs, cfg.InboundConfigs[i])
		}
	}
	injectPanelEgress(&current, egress)
	for i := range current.InboundConfigs {
		if current.InboundConfigs[i].Tag == PanelEgressInboundTag {
			return checkpointSameHandler(&current.InboundConfigs[i], inbound), nil
		}
	}
	return false, nil
}

// checkpointTemplateHandlerAuthorized trusts the current template when it parses.
// A fixed-shape API inbound remains recoverable while the template is broken.
func checkpointTemplateHandlerAuthorized(tx *gorm.DB, stored *xray.InboundConfig) error {
	raw, err := getStringSetting(tx, "xrayTemplateConfig")
	if err != nil {
		return err
	}
	var template xray.Config
	if json.Unmarshal([]byte(raw), &template) == nil {
		for i := range template.InboundConfigs {
			if template.InboundConfigs[i].Tag == stored.Tag {
				if !checkpointSameHandler(&template.InboundConfigs[i], stored) {
					return errXrayRecoveryStale
				}
				return nil
			}
		}
		return errXrayRecoveryStale
	}
	if stored.Tag != "api" || stored.Protocol != "tunnel" || stored.Port <= 0 ||
		normalizedJSON(stored.Listen) != `"127.0.0.1"` {
		return errXrayRecoveryStale
	}
	return nil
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

func nonNull(raw json_util.RawMessage) []byte {
	if bytes.Equal(raw, []byte("null")) {
		return nil
	}
	return raw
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
