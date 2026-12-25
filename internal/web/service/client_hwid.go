package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type HwidRequest struct {
	Hwid        string
	UserAgent   string
	DeviceOS    string
	OsVersion   string
	DeviceModel string
}

type HwidGateResult struct {
	Allowed           bool
	Blocked           bool
	Active            bool
	NotSupported      bool
	MaxDevicesReached bool
	LimitReached      bool
	Limit             int
	Registered        int
}

// HwidSlotStatus is the aggregate device-slot view exposed to subscribers:
// counters only, no hwid value or hash, no email, no device metadata.
type HwidSlotStatus struct {
	Active     bool `json:"active" example:"true"`
	Limit      int  `json:"limit" example:"2"`
	Registered int  `json:"registered" example:"1"`
	Remaining  int  `json:"remaining" example:"1"`
	Full       bool `json:"full" example:"false"`
}

const (
	minHwidLength         = 6
	hwidFingerprintLength = 12
)

var errClientHwidWriteNotSerialized = errors.New("client HWID write requires the serialized transaction")

var errHwidUnblockNoFreeSlot = errors.New("device limit reached: remove a device or raise the limit before unblocking this one")

type ClientHwidInfo struct {
	Id          int    `json:"id"`
	Blocked     bool   `json:"blocked"`
	FirstSeen   int64  `json:"firstSeen"`
	LastSeen    int64  `json:"lastSeen"`
	UserAgent   string `json:"userAgent"`
	DeviceOS    string `json:"deviceOs"`
	OsVersion   string `json:"osVersion"`
	DeviceModel string `json:"deviceModel"`
	Fingerprint string `json:"fingerprint"`
}

func hashHwid(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func shortHwidFingerprint(hash string) string {
	if len(hash) <= hwidFingerprintLength {
		return hash
	}
	return hash[:hwidFingerprintLength]
}

func trimHwidMeta(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 512 {
		return string(r[:512])
	}
	return s
}

func normalizeHwidRequest(req HwidRequest) HwidRequest {
	return HwidRequest{
		Hwid:        strings.TrimSpace(req.Hwid),
		UserAgent:   trimHwidMeta(req.UserAgent),
		DeviceOS:    trimHwidMeta(req.DeviceOS),
		OsVersion:   trimHwidMeta(req.OsVersion),
		DeviceModel: trimHwidMeta(req.DeviceModel),
	}
}

// The subscription body is built for disabled clients too, so an expired,
// depleted or suspended client must keep holding the limit of its subId.
func effectiveHwidLimitForSubID(tx *gorm.DB, subID string) (int, error) {
	var limit int
	err := tx.Model(&model.ClientRecord{}).
		Where("sub_id = ?", subID).
		Select("COALESCE(MAX(limit_hwid), 0)").
		Scan(&limit).Error
	return limit, err
}

// subIDHasEnabledClient separates "no device limit" from "no such subscription":
// effectiveHwidLimitForSubID yields 0 for both.
func subIDHasEnabledClient(tx *gorm.DB, subID string) (bool, error) {
	var enabled int64
	err := tx.Model(&model.ClientRecord{}).
		Where("sub_id = ? AND enable = ?", subID, true).
		Count(&enabled).Error
	return enabled > 0, err
}

func (s *ClientService) EnforceHwidForSubID(subID string, req HwidRequest) (HwidGateResult, error) {
	return s.EnforceHwidForSubIDWithContext(context.Background(), subID, req)
}

// EnforceHwidForSubIDWithContext is EnforceHwidForSubID with request-local DB reads.
func (s *ClientService) EnforceHwidForSubIDWithContext(ctx context.Context, subID string, req HwidRequest) (HwidGateResult, error) {
	var res HwidGateResult
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	subID = strings.TrimSpace(subID)
	if subID == "" {
		res.Allowed = true
		return res, nil
	}

	db := database.GetDB().WithContext(ctx)
	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil {
		return res, err
	}
	req = normalizeHwidRequest(req)
	// Bans are independent of the registration limit, including limit == 0.
	if len(req.Hwid) >= minHwidLength {
		var blocked int64
		if err := db.Model(&model.ClientHwid{}).
			Where("sub_id = ? AND hwid_hash = ? AND blocked = ?", subID, hashHwid(req.Hwid), true).
			Count(&blocked).Error; err != nil {
			return res, err
		}
		if blocked > 0 {
			return HwidGateResult{Active: true, Blocked: true, Limit: limit}, nil
		}
	}
	if limit <= 0 {
		if len(req.Hwid) < minHwidLength {
			return HwidGateResult{Allowed: true}, nil
		}
		// The gate runs before the sub lookup; a subId no client owns gets no row.
		known, err := subIDHasEnabledClient(db, subID)
		if err != nil {
			return res, err
		}
		// A limit set since the read above sends the request through the gate below.
		if !known || trackUnlimitedHwid(db, subID, req) {
			return HwidGateResult{Allowed: true}, nil
		}
	}

	res.Active = true
	res.Limit = limit
	if len(req.Hwid) < minHwidLength {
		res.NotSupported = true
		return res, nil
	}
	hwidHash := hashHwid(req.Hwid)

	err = db.Transaction(func(tx *gorm.DB) error {
		limit, err := effectiveHwidLimitForSubID(tx, subID)
		if err != nil {
			return err
		}
		if limit <= 0 {
			res = HwidGateResult{Allowed: true}
			return nil
		}
		res.Active = true
		res.Limit = limit
		now := time.Now().UnixMilli()
		var existing model.ClientHwid
		err = tx.Where("sub_id = ? AND hwid_hash = ?", subID, hwidHash).First(&existing).Error
		if err == nil {
			if existing.Blocked {
				res.Blocked = true
				return nil
			}
			if err := tx.Model(&model.ClientHwid{}).Where("id = ?", existing.Id).Updates(map[string]any{
				"last_seen": now, "user_agent": req.UserAgent, "device_os": req.DeviceOS, "os_version": req.OsVersion, "device_model": req.DeviceModel,
			}).Error; err != nil {
				return err
			}
			var count int64
			if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&count).Error; err != nil {
				return err
			}
			res.Allowed = true
			res.Registered = int(count)
			res.LimitReached = count >= int64(limit)
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var count int64
		if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&count).Error; err != nil {
			return err
		}
		res.Registered = int(count)
		if count >= int64(limit) {
			res.MaxDevicesReached = true
			res.LimitReached = true
			return nil
		}
		if err := tx.Create(&model.ClientHwid{SubID: subID, HwidHash: hwidHash, FirstSeen: now, LastSeen: now, UserAgent: req.UserAgent, DeviceOS: req.DeviceOS, OsVersion: req.OsVersion, DeviceModel: req.DeviceModel}).Error; err != nil {
			return err
		}
		res.Allowed = true
		res.Registered = int(count) + 1
		res.LimitReached = res.Registered >= limit
		return nil
	})
	return res, err
}

// trackUnlimitedHwid lists devices of a sub with no HWID limit in the panel. It is
// best-effort: a failed write must not deny a subscription nothing restricts.
// False means the sub has a limit by now and no row was written.
func trackUnlimitedHwid(db *gorm.DB, subID string, req HwidRequest) bool {
	limited := false
	now := time.Now().UnixMilli()
	err := db.Transaction(func(tx *gorm.DB) error {
		// A row landing behind setClientLimitHwidByEmailTx's trim would stay registered
		// above the limit, so the caller's read does not count here.
		limit, err := effectiveHwidLimitForSubID(tx, subID)
		if err != nil {
			return err
		}
		if limited = limit > 0; limited {
			return nil
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "sub_id"}, {Name: "hwid_hash"}},
			DoUpdates: clause.AssignmentColumns([]string{"last_seen", "user_agent", "device_os", "os_version", "device_model"}),
		}).Create(&model.ClientHwid{SubID: subID, HwidHash: hashHwid(req.Hwid), FirstSeen: now, LastSeen: now, UserAgent: req.UserAgent, DeviceOS: req.DeviceOS, OsVersion: req.OsVersion, DeviceModel: req.DeviceModel}).Error
	})
	if err != nil {
		logger.Warning("track HWID for unlimited subscription failed:", err)
	}
	return !limited
}

// HwidLimitActiveForSubID is SELECT-only and shares the gate's limit query: true
// means EnforceHwidForSubID hands this subscription to registered devices only.
func (s *ClientService) HwidLimitActiveForSubID(subID string) (bool, error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return false, nil
	}
	limit, err := effectiveHwidLimitForSubID(database.GetDB(), subID)
	return limit > 0, err
}

// SubConfigAccess is which of a subscription's configs a reader without a registered
// device, such as the sub page or the Telegram bot, may be given. The zero value gives none.
type SubConfigAccess int

const (
	SubConfigsNone SubConfigAccess = iota
	SubConfigsHandImport
	SubConfigsAll
)

// ConfigAccessWithoutDevice decides that access for the page and the bot alike: a device-limited
// subscription gives none, or with subHwidManualImportOnPage the hand-imported ones; an error gives none.
func (s *ClientService) ConfigAccessWithoutDevice(subID string) (SubConfigAccess, error) {
	limited, err := s.HwidLimitActiveForSubID(subID)
	if err != nil {
		return SubConfigsNone, err
	}
	if !limited {
		return SubConfigsAll, nil
	}
	manualImport, err := (&SettingService{}).GetSubHwidManualImportOnPage()
	if err != nil {
		return SubConfigsNone, err
	}
	if manualImport {
		return SubConfigsHandImport, nil
	}
	return SubConfigsNone, nil
}

// HwidSlotStatusForSubID is SELECT-only: it must never write client_hwids or
// last_seen. It shares the gate's limit query, so limit == limit enforced.
func (s *ClientService) HwidSlotStatusForSubID(subID string) (status HwidSlotStatus, found bool, err error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return status, false, nil
	}

	db := database.GetDB()
	known, err := subIDHasEnabledClient(db, subID)
	if err != nil || !known {
		return status, false, err
	}

	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil {
		return status, false, err
	}
	if limit <= 0 {
		return status, true, nil
	}

	var registered int64
	if err := db.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&registered).Error; err != nil {
		return status, false, err
	}
	status.Active = true
	status.Limit = limit
	status.Registered = int(registered)
	status.Remaining = max(limit-status.Registered, 0)
	status.Full = status.Registered >= limit
	return status, true, nil
}

// SelfServiceHwidDevice is the per-device summary exposed on the subscription
// page when self-service HWID management is enabled (never blocked or raw hash).
type SelfServiceHwidDevice struct {
	Id          int    `json:"id"`
	FirstSeen   int64  `json:"firstSeen"`
	LastSeen    int64  `json:"lastSeen"`
	DeviceOS    string `json:"deviceOS"`
	OsVersion   string `json:"osVersion"`
	DeviceModel string `json:"deviceModel"`
	Fingerprint string `json:"fingerprint"`
}

// ListSelfServiceHwidsForSubID returns slot counters and non-blocked registered
// devices for a subscription with an active HWID limit.
func (s *ClientService) ListSelfServiceHwidsForSubID(subID string) (status HwidSlotStatus, devices []SelfServiceHwidDevice, found bool, err error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return status, nil, false, nil
	}

	db := database.GetDB()
	known, err := subIDHasEnabledClient(db, subID)
	if err != nil || !known {
		return status, nil, false, err
	}

	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil {
		return status, nil, false, err
	}
	if limit <= 0 {
		return status, nil, false, nil
	}

	var rows []model.ClientHwid
	if err := db.Where("sub_id = ? AND blocked = ?", subID, false).
		Order("last_seen DESC").
		Order("id DESC").
		Find(&rows).Error; err != nil {
		return status, nil, false, err
	}

	devices = make([]SelfServiceHwidDevice, 0, len(rows))
	for _, r := range rows {
		devices = append(devices, SelfServiceHwidDevice{
			Id:          r.Id,
			FirstSeen:   r.FirstSeen,
			LastSeen:    r.LastSeen,
			DeviceOS:    r.DeviceOS,
			OsVersion:   r.OsVersion,
			DeviceModel: r.DeviceModel,
			Fingerprint: shortHwidFingerprint(r.HwidHash),
		})
	}
	status.Active = true
	status.Limit = limit
	status.Registered = len(devices)
	status.Remaining = max(limit-status.Registered, 0)
	status.Full = status.Registered >= limit
	return status, devices, true, nil
}

// DeleteSelfServiceHwidForSubID removes one non-blocked device belonging to an
// enabled subscription with an active HWID limit. Admin-blocked rows are never touched.
func (s *ClientService) DeleteSelfServiceHwidForSubID(subID string, id int) (found bool, deleted bool, err error) {
	subID = strings.TrimSpace(subID)
	if subID == "" || id <= 0 {
		return false, false, nil
	}
	db := database.GetDB()
	known, err := subIDHasEnabledClient(db, subID)
	if err != nil || !known {
		return false, false, err
	}
	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil || limit <= 0 {
		return false, false, err
	}
	res := db.Where("sub_id = ? AND id = ? AND blocked = ?", subID, id, false).Delete(&model.ClientHwid{})
	if res.Error != nil {
		return true, false, res.Error
	}
	return true, res.RowsAffected > 0, nil
}

// ClearSelfServiceHwidsForSubID removes all non-blocked devices belonging to an
// enabled subscription with an active HWID limit. Admin-blocked rows are never touched.
func (s *ClientService) ClearSelfServiceHwidsForSubID(subID string) (found bool, deleted int64, err error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return false, 0, nil
	}
	db := database.GetDB()
	known, err := subIDHasEnabledClient(db, subID)
	if err != nil || !known {
		return false, 0, err
	}
	limit, err := effectiveHwidLimitForSubID(db, subID)
	if err != nil || limit <= 0 {
		return false, 0, err
	}
	res := db.Where("sub_id = ? AND blocked = ?", subID, false).Delete(&model.ClientHwid{})
	if res.Error != nil {
		return true, 0, res.Error
	}
	return true, res.RowsAffected, nil
}

func (s *ClientService) ListClientHwids(email string) ([]ClientHwidInfo, error) {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return nil, err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return nil, nil
	}
	var rows []model.ClientHwid
	if err := database.GetDB().
		Where("sub_id = ?", subID).
		Order("last_seen DESC").
		Order("id DESC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]ClientHwidInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, ClientHwidInfo{
			Id:          r.Id,
			Blocked:     r.Blocked,
			FirstSeen:   r.FirstSeen,
			LastSeen:    r.LastSeen,
			UserAgent:   r.UserAgent,
			DeviceOS:    r.DeviceOS,
			OsVersion:   r.OsVersion,
			DeviceModel: r.DeviceModel,
			Fingerprint: shortHwidFingerprint(r.HwidHash),
		})
	}
	return out, nil
}

func (s *ClientService) ClearClientHwids(email string) error {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return nil
	}
	// Clearing the registration log must not silently revoke device bans.
	return database.GetDB().Where("sub_id = ? AND blocked = ?", subID, false).Delete(&model.ClientHwid{}).Error
}

// DeleteClientHwid removes one device, scoped to the client's sub_id: ids
// are a global auto-increment, so an id outside this subscription won't match.
func (s *ClientService) DeleteClientHwid(email string, id int) error {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return errors.New("client has no subscription id")
	}
	res := database.GetDB().Where("sub_id = ? AND id = ? AND blocked = ?", subID, id, false).Delete(&model.ClientHwid{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("device not found or blocked; unblock it before removing")
	}
	return nil
}

// SetClientHwidBlocked keeps the registration as a persistent ban scoped to
// this subscription. Banned devices do not consume registration slots.
func (s *ClientService) SetClientHwidBlocked(email string, id int, blocked bool) error {
	return runSerializedTx(func(tx *gorm.DB) error {
		var rec model.ClientRecord
		if err := tx.Where("email = ?", email).First(&rec).Error; err != nil {
			return err
		}
		subID := strings.TrimSpace(rec.SubID)
		if subID == "" {
			return errors.New("client has no subscription id")
		}
		if !blocked {
			if err := requireFreeHwidSlotToUnblock(tx, subID, id); err != nil {
				return err
			}
		}
		res := tx.Model(&model.ClientHwid{}).
			Where("sub_id = ? AND id = ?", subID, id).
			Update("blocked", blocked)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errors.New("device not found")
		}
		return nil
	})
}

// A banned device holds no slot, so lifting its ban needs one: registered devices
// must never exceed the limit, and nothing trims after an unblock.
func requireFreeHwidSlotToUnblock(tx *gorm.DB, subID string, id int) error {
	limit, err := effectiveHwidLimitForSubID(tx, subID)
	if err != nil || limit <= 0 {
		return err
	}
	var banned int64
	if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND id = ? AND blocked = ?", subID, id, true).Count(&banned).Error; err != nil {
		return err
	}
	if banned == 0 {
		return nil
	}
	var registered int64
	if err := tx.Model(&model.ClientHwid{}).Where("sub_id = ? AND blocked = ?", subID, false).Count(&registered).Error; err != nil {
		return err
	}
	if registered >= int64(limit) {
		return errHwidUnblockNoFreeSlot
	}
	return nil
}

// Serialize the limit write and trim with SyncInbound and client deletion.
func (s *ClientService) setClientLimitHwidByEmail(email string, limit int) error {
	return runSerializedTx(func(tx *gorm.DB) error {
		return s.setClientLimitHwidByEmailTx(tx, email, limit)
	})
}

func (s *ClientService) setClientLimitHwidByEmailTx(tx *gorm.DB, email string, limit int) error {
	if !isSerializedTx(tx) {
		return errClientHwidWriteNotSerialized
	}
	if limit < 0 {
		limit = 0
	}
	var rec model.ClientRecord
	if err := tx.Where("email = ?", email).First(&rec).Error; err != nil {
		return err
	}
	if err := tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("limit_hwid", limit).Error; err != nil {
		return err
	}
	subID := strings.TrimSpace(rec.SubID)
	if subID == "" {
		return nil
	}
	effective, err := effectiveHwidLimitForSubID(tx, subID)
	if err != nil {
		return err
	}
	return trimClientHwidsForSubID(tx, subID, effective)
}

func trimClientHwidsForSubID(tx *gorm.DB, subID string, limit int) error {
	subID = strings.TrimSpace(subID)
	if subID == "" || limit <= 0 {
		return nil
	}
	var keep []int
	if err := tx.Model(&model.ClientHwid{}).
		Where("sub_id = ? AND blocked = ?", subID, false).
		Order("last_seen DESC").
		Order("id DESC").
		Limit(limit).
		Pluck("id", &keep).Error; err != nil {
		return err
	}
	if len(keep) == 0 {
		return tx.Where("sub_id = ? AND blocked = ?", subID, false).Delete(&model.ClientHwid{}).Error
	}
	return tx.Where("sub_id = ? AND blocked = ? AND id NOT IN ?", subID, false, keep).Delete(&model.ClientHwid{}).Error
}

func clearClientHwidsBySubIDTx(tx *gorm.DB, subIDs ...string) error {
	if !isSerializedTx(tx) {
		return errClientHwidWriteNotSerialized
	}
	clean := make([]string, 0, len(subIDs))
	seen := map[string]struct{}{}
	for _, subID := range subIDs {
		subID = strings.TrimSpace(subID)
		if subID == "" {
			continue
		}
		if _, ok := seen[subID]; ok {
			continue
		}
		seen[subID] = struct{}{}
		clean = append(clean, subID)
	}
	for _, batch := range chunkStrings(clean, sqlInChunk) {
		if err := tx.Where("sub_id IN ?", batch).Delete(&model.ClientHwid{}).Error; err != nil {
			return err
		}
	}
	return nil
}
