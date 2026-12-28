package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
)

// Administrative opt-in only. Never derive the executable from inbound JSON.
func TsubasaAvailable() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	_, err := tsubasa.ResolveTrustedBinary(os.Getenv("XUI_TSUBASA_BINARY"))
	return err == nil
}

func tsubasaDraft(ib *model.Inbound) tsubasa.InboundDraft {
	return tsubasa.InboundDraft{
		ID: ib.Id, NodeID: ib.NodeID, Enable: ib.Enable, ExpiryTime: ib.ExpiryTime,
		Total: ib.Total, Binary: os.Getenv("XUI_TSUBASA_BINARY"), ListenIP: ib.Listen,
		Port: ib.Port, Settings: ib.Settings,
	}
}

func validateTsubasaInbound(ib, old *model.Inbound) error {
	if old != nil && old.Protocol != ib.Protocol &&
		(old.Protocol == model.Tsubasa || ib.Protocol == model.Tsubasa) {
		return errors.New("Tsubasa protocol conversion is not supported")
	}
	if ib.Protocol != model.Tsubasa {
		return nil
	}
	if !TsubasaAvailable() {
		return errors.New("Tsubasa requires Linux and an administrator configured XUI_TSUBASA_BINARY executable")
	}
	if (ib.TrafficReset != "" && ib.TrafficReset != "never") || ib.PreservesClientTraffic() {
		return errors.New("Tsubasa does not support scheduled traffic reset")
	}
	_, _, err := tsubasa.ConfigForInbound(tsubasaDraft(ib), time.Now())
	return err
}

var errTsubasaTraffic = errors.New("Tsubasa does not support traffic accounting, resets or IP tracking")

func tsubasaClientEmails(db *gorm.DB) *gorm.DB {
	return db.Table("clients c").Select("c.email").
		Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
		Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").
		Where("ib.protocol = ?", model.Tsubasa)
}

// Check the current links, not the potentially stale client_traffics.inbound_id.
func rejectTsubasaClients(db *gorm.DB, emails []string, reason error) error {
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var found int
		if err := tsubasaClientEmails(db).Select("1").Where("c.email IN ?", batch).Limit(1).Scan(&found).Error; err != nil {
			return err
		}
		if found != 0 {
			return reason
		}
	}
	return nil
}

// CheckClientTrafficSupport refuses unsupported manual operations before writing usage.
func CheckClientTrafficSupport(email string) error {
	return rejectTsubasaClients(database.GetDB(), []string{email}, errTsubasaTraffic)
}

func rejectTsubasaInbound(db *gorm.DB, id int, reason error) error {
	var found int
	if err := db.Model(&model.Inbound{}).Select("1").Where("id = ? AND protocol = ?", id, model.Tsubasa).Limit(1).Scan(&found).Error; err != nil {
		return err
	}
	if found != 0 {
		return reason
	}
	return nil
}

func checkTsubasaStats(ib *model.Inbound) error {
	if ib.Up != 0 || ib.Down != 0 || ib.LastTrafficResetTime != 0 {
		return errTsubasaTraffic
	}
	for _, c := range ib.ClientStats {
		if c.Up != 0 || c.Down != 0 || c.Total != 0 || c.Reset != 0 || c.ResetDay != 0 ||
			c.ResetWeekday != 0 || c.ResetMax != 0 || c.ResetCount != 0 || c.ExpiryTime < 0 {
			return errTsubasaTraffic
		}
	}
	return nil
}

// The dedicated inbound editor owns only authentication, address and lifetime.
// Retain subscription identities and unrelated metadata across a full roster save.
func prepareTsubasaClients(clients, stored []model.Client) error {
	if err := validateClientsNames(clients); err != nil {
		return err
	}
	byEmail := make(map[string]model.Client, len(stored))
	for _, previous := range stored {
		byEmail[previous.Email] = previous
	}
	now := time.Now().UnixMilli()
	for i := range clients {
		client := &clients[i]
		if client.ResetMax != 0 {
			return errTsubasaTraffic
		}
		if previous, found := byEmail[client.Email]; found {
			previous.Password, previous.AllowedIPs = client.Password, client.AllowedIPs
			previous.Enable, previous.ExpiryTime = client.Enable, client.ExpiryTime
			*client = previous
		}
		if client.SubID == "" {
			client.SubID = uuid.NewString()
		}
		if client.CreatedAt == 0 {
			client.CreatedAt = now
		}
		client.UpdatedAt = now
	}
	return nil
}

func checkTsubasaSingleton(tx *gorm.DB, ib *model.Inbound) error {
	if ib.Protocol != model.Tsubasa {
		return nil
	}
	var count int64
	if err := tx.Model(&model.Inbound{}).Where("protocol = ? AND id != ?", model.Tsubasa, ib.Id).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return errors.New("Only one Tsubasa inbound is supported")
	}
	return nil
}

// TsubasaNormalizedInbound restores the roster from the authoritative normalized tables.
// Unlike the generic Xray builder, never drop credential or lifecycle fields.
func TsubasaNormalizedInbound(tx *gorm.DB, ib *model.Inbound) (*model.Inbound, error) {
	// A restored database might have bypassed our mutation checks.
	var shared int64
	own := tx.Model(&model.ClientInbound{}).Select("client_id").Where("inbound_id = ?", ib.Id)
	if err := tx.Model(&model.ClientInbound{}).Where("inbound_id != ? AND client_id IN (?)", ib.Id, own).Count(&shared).Error; err != nil {
		return nil, err
	}
	if shared != 0 {
		return nil, errors.New("Tsubasa clients cannot be attached to another inbound")
	}
	clients, err := (&ClientService{}).ListForInbound(tx, ib.Id)
	if err != nil {
		return nil, err
	}
	return tsubasaInboundWithClients(ib, clients)
}

func tsubasaInboundWithClients(ib *model.Inbound, clients []model.Client) (*model.Inbound, error) {
	copy := *ib
	var settings tsubasa.InboundSettings
	if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil {
		return nil, errors.New("Invalid Tsubasa settings")
	}
	settings.Clients = make([]tsubasa.RosterClient, 0, len(clients))
	for _, c := range clients {
		if c.ResetMax != 0 {
			return nil, errors.New("Tsubasa does not support renewal limits")
		}
		settings.Clients = append(settings.Clients, tsubasa.RosterClient{
			Email: strings.TrimSpace(c.Email), Password: c.Password, AllowedIPs: c.AllowedIPs,
			Enable: c.Enable, ExpiryTime: c.ExpiryTime, TotalGB: c.TotalGB,
			LimitIP: c.LimitIP, Reset: c.Reset, ResetDay: c.ResetDay,
			ResetWeekday: c.ResetWeekday, TrafficReset: c.TrafficReset,
		})
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	copy.Settings = string(raw)
	return &copy, nil
}

var tsubasaRuntime struct {
	sync.Mutex
	controller *tsubasa.Controller
	active     bool
}

// StartTsubasaRuntime enables the database reconciler. Runtime activation remains
// opt-in through the external executable path and enabled inbound/client flags.
func StartTsubasaRuntime() {
	tsubasaRuntime.Lock()
	defer tsubasaRuntime.Unlock()
	tsubasaRuntime.active = true
}

func StopTsubasaRuntime() error {
	tsubasaRuntime.Lock()
	defer tsubasaRuntime.Unlock()
	tsubasaRuntime.active = false
	if tsubasaRuntime.controller == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return tsubasaRuntime.controller.Stop(ctx)
}

// PauseTsubasaRuntime stops serving stale credentials during database maintenance.
func PauseTsubasaRuntime(ctx context.Context) error {
	tsubasaRuntime.Lock()
	defer tsubasaRuntime.Unlock()
	if tsubasaRuntime.controller == nil {
		return nil
	}
	return tsubasaRuntime.controller.Stop(ctx)
}

func TsubasaRunning() bool {
	// The inbound list must not block on core startup or database reconciliation.
	if !tsubasaRuntime.TryLock() {
		return false
	}
	defer tsubasaRuntime.Unlock()
	return tsubasaRuntime.active && tsubasaRuntime.controller != nil && tsubasaRuntime.controller.Running()
}

// TsubasaLinkProfileReady only allows publication of advanced subscription
// links once the requested normalized roster and runtime configuration match.
// A subscriber must not be handed a new camouflage/transport profile while
// the process still runs the prior profile. Do not wait on reconciliation:
// the subscriber may hold a database read transaction.
func TsubasaLinkProfileReady(ib *model.Inbound) bool {
	if ib == nil || ib.Protocol != model.Tsubasa || ib.Id <= 0 || !tsubasaRuntime.TryLock() {
		return false
	}
	defer tsubasaRuntime.Unlock()
	return tsubasaRuntime.active && tsubasaRuntime.controller != nil &&
		tsubasaRuntime.controller.MatchesConfig(tsubasaDraft(ib), time.Now())
}

// ReconcileTsubasa is deliberately a full snapshot with one controller rather
// than per-client Xray RPCs. An unreadable or invalid desired roster fails closed.
func ReconcileTsubasa() error {
	tsubasaRuntime.Lock()
	defer tsubasaRuntime.Unlock()
	if !tsubasaRuntime.active {
		return nil
	}
	ctx, cancel := databaseWorkContext(30 * time.Second)
	defer cancel()
	stop := func(cause error) error {
		if tsubasaRuntime.controller != nil {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer stopCancel()
			return errors.Join(cause, tsubasaRuntime.controller.Stop(stopCtx))
		}
		return cause
	}
	if !TsubasaAvailable() {
		return stop(nil)
	}
	var desired []*model.Inbound
	err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(tx *gorm.DB) error {
		if err := tx.Where("protocol = ?", model.Tsubasa).Limit(2).Find(&desired).Error; err != nil {
			return err
		}
		if len(desired) > 1 {
			return errors.New("Multiple Tsubasa inbounds are unsupported")
		}
		if len(desired) == 0 || !desired[0].Enable {
			return nil
		}
		ib, err := TsubasaNormalizedInbound(tx, desired[0])
		if err != nil {
			return err
		}
		if err := validateTsubasaInbound(ib, nil); err != nil {
			return err
		}
		conflict, err := checkPortConflictTx(tx, ib, ib.Id)
		if err != nil {
			return err
		}
		if conflict != nil {
			return errors.New("Tsubasa inbound port is already assigned")
		}
		desired[0] = ib
		return nil
	})
	if err != nil {
		return stop(err)
	}
	if len(desired) == 0 || !desired[0].Enable {
		return stop(nil)
	}
	if tsubasaRuntime.controller == nil {
		tsubasaRuntime.controller = tsubasa.NewController(filepath.Join(config.GetDBFolderPath(), "tsubasa-runtime"))
	}
	if err := tsubasaRuntime.controller.Reconcile(ctx, tsubasaDraft(desired[0]), time.Now()); err != nil {
		return stop(err)
	}
	return nil
}

// Tsubasa uses the normalized client's shared password and address. A client
// may not share either with a different inbound; guard both attachment directions,
// including a bulk operation that introduces both links in a single transaction.
func validateTsubasaClientLinks(tx *gorm.DB, deltas []inboundClientDelta, metas map[int]inboundClientMeta) error {
	var count int64
	if err := tx.Model(&model.Inbound{}).Where("protocol = ?", model.Tsubasa).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	type target struct {
		id       int
		protocol model.Protocol
	}
	targets := map[string][]target{}
	for _, d := range deltas {
		for _, c := range d.changed {
			email := strings.TrimSpace(c.Email)
			if email != "" {
				targets[email] = append(targets[email], target{d.inboundId, metas[d.inboundId].protocol})
			}
		}
	}
	emails := make([]string, 0, len(targets))
	for email, tt := range targets {
		emails = append(emails, email)
		for _, a := range tt {
			for _, b := range tt {
				if a.id != b.id && (a.protocol == model.Tsubasa || b.protocol == model.Tsubasa) {
					return errors.New("Tsubasa clients cannot be attached to another inbound")
				}
			}
		}
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []struct {
			Email     string
			InboundID int
			Protocol  model.Protocol
		}
		if err := tx.Table("clients").Select("clients.email, inbounds.id AS inbound_id, inbounds.protocol").
			Joins("JOIN client_inbounds ON clients.id = client_inbounds.client_id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("clients.email IN ?", batch).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			for _, a := range targets[row.Email] {
				if a.id != row.InboundID && (a.protocol == model.Tsubasa || row.Protocol == model.Tsubasa) {
					return errors.New("Tsubasa clients cannot be attached to another inbound")
				}
			}
		}
	}
	return nil
}

func (s *ClientService) validateTsubasaClients(tx *gorm.DB, inboundID int, changed []model.Client, detached []string, prune bool) error {
	if s.FromNodeSync {
		return errors.New("Tsubasa clients are local only")
	}
	var ib model.Inbound
	if err := tx.First(&ib, inboundID).Error; err != nil {
		return err
	}
	candidates := append([]model.Client(nil), changed...)
	if !prune {
		current, err := s.ListForInbound(tx, inboundID)
		if err != nil {
			return err
		}
		excluded := make(map[string]bool)
		for _, c := range changed {
			excluded[strings.TrimSpace(c.Email)] = true
		}
		for _, email := range detached {
			excluded[strings.TrimSpace(email)] = true
		}
		for _, c := range current {
			if !excluded[strings.TrimSpace(c.Email)] {
				candidates = append(candidates, c)
			}
		}
	}
	projected, err := tsubasaInboundWithClients(&ib, candidates)
	if err != nil {
		return err
	}
	return validateTsubasaInbound(projected, nil)
}
