package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	draft, err := tsubasaQuotaValidationDraft(ib, time.Now())
	if err != nil {
		return err
	}
	_, _, err = tsubasa.ConfigForInbound(draft, time.Now())
	return err
}

var errTsubasaTraffic = errors.New("Tsubasa does not support direct counter edits, scheduled resets or IP tracking")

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

// The dedicated inbound editor owns authentication, address, lifetime and quota.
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
			previous.TotalGB = client.TotalGB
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
	operation       sync.Mutex
	controller      tsubasaRuntimeController
	active          bool
	pending         bool
	readyGeneration string
	// Only the operation owner reads or changes owned.
	owned *tsubasaOwnedAccounting
}

// StartTsubasaRuntime enables the database reconciler. Runtime activation remains
// opt-in through the external executable path and enabled inbound/client flags.
func StartTsubasaRuntime() {
	tsubasaRuntime.operation.Lock()
	defer tsubasaRuntime.operation.Unlock()
	tsubasaRuntime.Lock()
	defer tsubasaRuntime.Unlock()
	tsubasaRuntime.active = true
	tsubasaRuntime.readyGeneration = ""
}

// stopTsubasaOwned requires the operation lock, not the state lock.
// Pause passes no accounting context: the restore gate has already drained DB writes.
func stopTsubasaOwned(controller tsubasaRuntimeController, accountingCtx context.Context, cause error) error {
	clearTsubasaReady()
	owned := tsubasaRuntime.owned
	if controller != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := controller.Stop(stopCtx); err != nil {
			cause = errors.Join(cause, err)
		}
		if controller.Running() {
			return errors.Join(cause, ErrTsubasaAccountingStale)
		}
	}
	if owned != nil {
		owned.stopped = true
		if accountingCtx != nil {
			if err := retireStoppedTsubasaAccounting(accountingCtx, owned, tsubasa.OwnedProcessGone); err != nil {
				return errors.Join(cause, err)
			}
			tsubasaRuntime.owned = nil
		}
	}
	return cause
}

func stopTsubasaWithFinalSample(controller tsubasaRuntimeController, ctx context.Context, owned *tsubasaOwnedAccounting, sample tsubasa.UserObservation) error {
	if owned == nil || controller == nil || !owned.matchesObservation(sample) {
		return stopTsubasaOwned(controller, ctx, ErrTsubasaAccountingStale)
	}
	// Stop the exact owned process before closing its ledger. No new
	// process can launch between the stop and final transaction.
	if err := stopTsubasaOwned(controller, nil, nil); err != nil {
		return err
	}
	if !owned.stopped || controller.Running() {
		return ErrTsubasaAccountingStale
	}
	if err := finalizeTsubasaAccountingSample(ctx, owned.inboundID, sample, time.Now()); err != nil {
		return err
	}
	tsubasaRuntime.owned = nil
	return nil
}

func StopTsubasaRuntime() error {
	tsubasaRuntime.operation.Lock()
	defer tsubasaRuntime.operation.Unlock()
	tsubasaRuntime.Lock()
	tsubasaRuntime.active = false
	tsubasaRuntime.readyGeneration = ""
	controller := tsubasaRuntime.controller
	tsubasaRuntime.Unlock()
	var cause error
	if end, admitted := BeginDatabaseWork(); admitted {
		defer end()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if owned := tsubasaRuntime.owned; owned != nil && controller != nil && controller.Running() {
			defer lockInbound(owned.inboundID).Unlock()
			sample, err := controller.ObserveUsers(ctx)
			if err == nil {
				return stopTsubasaWithFinalSample(controller, ctx, owned, sample)
			}
			cause = err
		}
		return stopTsubasaOwned(controller, ctx, cause)
	}
	return stopTsubasaOwned(controller, nil, nil)
}

// PauseTsubasaRuntime stops serving stale credentials during database maintenance.
func PauseTsubasaRuntime(ctx context.Context) error {
	tsubasaRuntime.operation.Lock()
	defer tsubasaRuntime.operation.Unlock()
	tsubasaRuntime.Lock()
	tsubasaRuntime.readyGeneration = ""
	controller := tsubasaRuntime.controller
	tsubasaRuntime.Unlock()
	if controller == nil {
		return nil
	}
	err := controller.Stop(ctx)
	if controller.Running() {
		return errors.Join(err, ErrTsubasaAccountingStale)
	}
	if owned := tsubasaRuntime.owned; owned != nil {
		owned.stopped = true
	}
	return err
}

func clearTsubasaReady() {
	tsubasaRuntime.Lock()
	tsubasaRuntime.readyGeneration = ""
	tsubasaRuntime.Unlock()
}

// Called only under the short state lock. The controller's readiness
// generation is nonblocking and changes across actual process replacement.
func tsubasaReadyLocked() bool {
	return tsubasaRuntime.active && tsubasaRuntime.readyGeneration != "" &&
		tsubasaRuntime.controller != nil &&
		tsubasaRuntime.controller.ReadyGeneration() == tsubasaRuntime.readyGeneration
}

func TsubasaRunning() bool {
	// The inbound list must not block on core startup or database reconciliation.
	if !tsubasaRuntime.TryLock() {
		return false
	}
	defer tsubasaRuntime.Unlock()
	return tsubasaReadyLocked()
}

// TsubasaLinkProfileReady publishes advanced links only after exact normalized roster/config and accounting match.
// Do not wait on reconciliation: the subscriber may hold a database read transaction.
func TsubasaLinkProfileReady(ib *model.Inbound) bool {
	if ib == nil || ib.Protocol != model.Tsubasa || ib.Id <= 0 || !tsubasaRuntime.TryLock() {
		return false
	}
	defer tsubasaRuntime.Unlock()
	return !tsubasaRuntime.pending && tsubasaReadyLocked() &&
		tsubasaRuntime.controller.MatchesConfig(tsubasaDraft(ib), time.Now())
}

// ReconcileTsubasa serializes lifecycle operations without holding the state lock across DB work.
// The cron admission gate cancels/drains this operation before restore pauses runtime.
func ReconcileTsubasa() error {
	if !tsubasaRuntime.operation.TryLock() {
		return nil
	}
	defer tsubasaRuntime.operation.Unlock()
	tsubasaRuntime.Lock()
	if !tsubasaRuntime.active {
		tsubasaRuntime.Unlock()
		return nil
	}
	tsubasaRuntime.pending = true
	controller := tsubasaRuntime.controller
	tsubasaRuntime.Unlock()
	readyGeneration := ""
	defer func() {
		tsubasaRuntime.Lock()
		tsubasaRuntime.pending = false
		tsubasaRuntime.readyGeneration = readyGeneration
		tsubasaRuntime.Unlock()
	}()

	ctx, cancel := databaseWorkContext(30 * time.Second)
	defer cancel()
	stop := func(cause error) error { return stopTsubasaOwned(controller, ctx, cause) }
	if !TsubasaAvailable() {
		return stop(nil)
	}
	// Acquire inbound locks outside the runtime state lock and database
	// writer. Recheck the exact singleton after acquisition.
	var ids []int
	if err := database.GetDB().WithContext(ctx).Model(&model.Inbound{}).
		Where("protocol = ?", model.Tsubasa).Limit(2).Pluck("id", &ids).Error; err != nil {
		return stop(err)
	}
	if len(ids) > 1 {
		return stop(errors.New("multiple Tsubasa inbounds"))
	}
	lockIDs := append([]int(nil), ids...)
	if prior := tsubasaRuntime.owned; prior != nil {
		lockIDs = append(lockIDs, prior.inboundID)
	}
	unlock := lockInboundsSorted(lockIDs)
	defer unlock()

	desired, err := desiredTsubasaRuntime(ctx, time.Now())
	if err != nil {
		return stop(err)
	}
	if (len(ids) == 0 && desired.id() != 0) ||
		(len(ids) == 1 && desired.id() != ids[0]) {
		return stop(ErrTsubasaAccountingStale)
	}

	// Sample the predecessor once before a planned restart; healthy unchanged checks poll/write once after.
	// Abrupt/unhealthy replacement can lose the unobserved final tail.
	wantRunning := desired.id() != 0 && len(desired.bindings) != 0
	prior := tsubasaRuntime.owned
	if prior != nil {
		// With a reused email even equal protocol config cannot prove a
		// continued identity. Force a zero-start process for new membership.
		plannedStop := !wantRunning || prior.stopped || controller == nil || !controller.Running() ||
			prior.inboundID != desired.id() || !slices.Equal(prior.bindings, desired.bindings) ||
			!controller.MatchesConfig(tsubasaDraft(desired.inbound), desired.now)
		if plannedStop {
			clearTsubasaReady()
			// Only credential/address changes within the exact same accounting
			// memberships may reload in place. Membership changes still restart.
			if wantRunning && !prior.stopped && controller != nil && controller.Running() &&
				prior.inboundID == desired.id() && slices.Equal(prior.bindings, desired.bindings) {
				if reloader, ok := controller.(tsubasaRosterReloader); ok {
					before, sample, attempted, err := reloader.ReloadRoster(ctx, tsubasaDraft(desired.inbound), desired.now)
					if err != nil {
						return stop(err)
					}
					if attempted {
						if !prior.matchesObservation(before) || !prior.matchesObservation(sample) ||
							sample.CapturedAt.Before(before.CapturedAt) {
							return stop(ErrTsubasaAccountingStale)
						}
						fresh, err := desiredTsubasaRuntime(ctx, time.Now())
						if err != nil || !desired.sameSnapshot(fresh) ||
							!controller.MatchesConfig(tsubasaDraft(fresh.inbound), fresh.now) {
							return stop(errors.Join(ErrTsubasaAccountingStale, err))
						}
						// One durable monotonic observation includes traffic before
						// and during reload; do not account both snapshots.
						if err := prior.apply(ctx, sample); err != nil {
							return stop(err)
						}
						after, err := desiredTsubasaRuntime(ctx, time.Now())
						if err != nil {
							return stop(err)
						}
						if !fresh.sameSnapshot(after) || !controller.MatchesConfig(tsubasaDraft(after.inbound), after.now) {
							return stop(nil)
						}
						readyGeneration = sample.Generation
						return nil
					}
				}
			}
			if !prior.stopped && controller != nil && controller.Running() {
				sample, err := controller.ObserveUsers(ctx)
				if err != nil {
					return stop(err)
				}
				if err := stopTsubasaWithFinalSample(controller, ctx, prior, sample); err != nil {
					return err
				}
			} else if err := stop(nil); err != nil {
				return err
			}
			if !wantRunning {
				return nil
			}
			// The final scrape can exhaust another peer or the inbound.
			// Never launch a previously captured pre-scrape roster.
			next, err := desiredTsubasaRuntime(ctx, time.Now())
			if err != nil || next.id() != desired.id() {
				return errors.Join(ErrTsubasaAccountingStale, err)
			}
			desired = next
			wantRunning = len(desired.bindings) != 0
			if !wantRunning {
				return nil
			}
		}
	}
	if !wantRunning {
		return stop(nil)
	}
	if controller == nil {
		controller = tsubasa.NewController(filepath.Join(config.GetDBFolderPath(), "tsubasa-runtime"))
		tsubasaRuntime.Lock()
		tsubasaRuntime.controller = controller
		tsubasaRuntime.Unlock()
	}
	if tsubasaRuntime.owned == nil {
		clearTsubasaReady()
		if controller.Running() {
			return stop(ErrTsubasaAccountingStale)
		}
		if err := retireStoppedTsubasaAccounting(ctx, nil, tsubasa.OwnedProcessGone); err != nil {
			return err
		}
	}
	// Freeze one time for constructing the launch configuration. On return
	// check the active expiry/filter again using a fresh time and DB snapshot.
	if err := controller.Reconcile(ctx, tsubasaDraft(desired.inbound), desired.now); err != nil {
		return stop(err)
	}
	sample, err := controller.ObserveUsers(ctx)
	if err != nil {
		return stop(err)
	}
	fresh, err := desiredTsubasaRuntime(ctx, time.Now())
	if err != nil || !desired.sameSnapshot(fresh) ||
		!controller.MatchesConfig(tsubasaDraft(fresh.inbound), fresh.now) {
		return stop(errors.Join(ErrTsubasaAccountingStale, err))
	}
	if prior := tsubasaRuntime.owned; prior != nil && !prior.matchesObservation(sample) {
		// Reconcile may replace an unhealthy process even when desired
		// config is unchanged. Its replacement must have a new generation.
		if sample.Generation == prior.generation {
			return stop(ErrTsubasaAccountingStale)
		}
		gone, err := tsubasa.OwnedProcessGone(prior.identity)
		if err != nil || !gone {
			return stop(errors.Join(ErrTsubasaAccountingStale, err))
		}
		prior.stopped = true
		if err := retireStoppedTsubasaAccounting(ctx, prior, tsubasa.OwnedProcessGone); err != nil {
			return stop(err)
		}
		tsubasaRuntime.owned = nil
	}
	if tsubasaRuntime.owned == nil {
		owned, err := newOwnedTsubasaAccounting(ctx, desired, sample)
		if err != nil {
			return stop(err)
		}
		tsubasaRuntime.owned = owned
	}
	if err := tsubasaRuntime.owned.apply(ctx, sample); err != nil {
		return stop(err)
	}
	// Quotas are sampled, not hard limits: stop the old roster when accepted deltas change eligibility.
	// Next tick may start the remaining eligible peers; do not advertise stale readiness.
	after, err := desiredTsubasaRuntime(ctx, time.Now())
	if err != nil {
		return stop(err)
	}
	if !fresh.sameSnapshot(after) || !controller.MatchesConfig(tsubasaDraft(after.inbound), after.now) {
		return stop(nil)
	}
	readyGeneration = sample.Generation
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
