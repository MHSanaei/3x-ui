package service

import (
	"context"
	"errors"
	"math"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Legacy generic reset does not know the independent sidecar's raw cursor.
// Identify this protocol before entering its existing serialized writer.
func isTsubasaResetTarget(id int) (bool, error) {
	err := rejectTsubasaInbound(database.GetDB(), id, errTsubasaTraffic)
	if errors.Is(err, errTsubasaTraffic) {
		return true, nil
	}
	return false, err
}

// verifyTsubasaResetBoundary proves the just-consumed pre-reset sample remains the committed high-water.
// A stale or concurrent direct ledger apply cannot move the reset boundary.
func verifyTsubasaResetBoundary(tx *gorm.DB, inboundID int, sample *tsubasa.UserObservation) error {
	if sample == nil {
		var active int64
		if err := tx.Model(&model.TsubasaCounterGeneration{}).Where("active = ?", true).Count(&active).Error; err != nil {
			return err
		}
		if active != 0 {
			return ErrTsubasaAccountingStale
		}
		return nil
	}
	epoch, err := tsubasaAccountingReadGeneration(tx, inboundID, sample.Generation)
	if err != nil {
		return err
	}
	if !epoch.Active || epoch.StartedAt != sample.StartedAt.UnixMilli() ||
		epoch.LastSampleAt != sample.CapturedAt.UnixMilli() || epoch.BootID != sample.Identity.BootID ||
		epoch.PIDNamespace != sample.Identity.PIDNamespace || epoch.PID != sample.Identity.PID ||
		epoch.StartTicks <= 0 || uint64(epoch.StartTicks) != sample.Identity.StartTicks {
		return ErrTsubasaAccountingStale
	}
	var cursors []model.TsubasaCounterCursor
	if err := tx.Where("generation = ? AND inbound_id = ?", sample.Generation, inboundID).Limit(65).Find(&cursors).Error; err != nil {
		return err
	}
	if len(cursors) != len(sample.Users) {
		return ErrTsubasaAccountingStale
	}
	users := make(map[string]tsubasa.ControlUser, len(sample.Users))
	for _, user := range sample.Users {
		if _, exists := users[user.Name]; exists {
			return ErrTsubasaAccountingStale
		}
		users[user.Name] = user
	}
	for _, cursor := range cursors {
		user, ok := users[cursor.PeerName]
		if !ok || cursor.RawFrom != user.BytesFromClient || cursor.RawTo != user.BytesToClient ||
			cursor.SinceUnix != user.Since.Unix() || cursor.LastSampleAt != sample.CapturedAt.UnixMilli() {
			return ErrTsubasaAccountingStale
		}
	}
	return nil
}

func writeTsubasaUsageReset(ctx context.Context, before TsubasaQuotaProjection, email string, sample *tsubasa.UserObservation) error {
	if before.EffectiveInbound == nil || before.EffectiveInbound.Id <= 0 {
		return ErrTsubasaAccountingStale
	}
	id := before.EffectiveInbound.Id
	return tsubasaAccountingWrite(ctx, false, func(tx *gorm.DB) error {
		if err := verifyTsubasaResetBoundary(tx, id, sample); err != nil {
			return err
		}
		now := time.Now()
		projection, err := ReadTsubasaQuotaProjection(tx, id, now)
		if err != nil {
			return err
		}
		if projection.EffectiveInbound.SnapshotRevision != before.EffectiveInbound.SnapshotRevision {
			return ErrTsubasaAccountingStale
		}
		if email == "" {
			var ib model.Inbound
			if err := tx.Select("id", "up", "down", "counter_epoch").
				Where("id = ? AND protocol = ? AND node_id IS NULL", id, model.Tsubasa).Take(&ib).Error; err != nil {
				return tsubasaAccountingMissing(err)
			}
			if ib.CounterEpoch < 0 || ib.CounterEpoch == math.MaxInt64 {
				return ErrTsubasaAccountingInvalid
			}
			res := tx.Model(&model.Inbound{}).
				Where("id = ? AND protocol = ? AND up = ? AND down = ? AND counter_epoch = ?",
					id, model.Tsubasa, ib.Up, ib.Down, ib.CounterEpoch).
				UpdateColumns(map[string]any{
					"up": 0, "down": 0, "counter_epoch": ib.CounterEpoch + 1,
					"last_traffic_reset_time": now.UnixMilli(),
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrTsubasaAccountingStale
			}
			return nil
		}
		previous, ok := before.Peers[email]
		current, found := projection.Peers[email]
		if !ok || !found || current.Binding != previous.Binding {
			return ErrTsubasaAccountingStale
		}
		var traffic xray.ClientTraffic
		if err := tx.Select("id", "email", "up", "down", "counter_epoch").
			Where("id = ? AND email = ?", current.Binding.TrafficID, email).Take(&traffic).Error; err != nil {
			return tsubasaAccountingMissing(err)
		}
		if traffic.CounterEpoch < 0 || traffic.CounterEpoch == math.MaxInt64 {
			return ErrTsubasaAccountingInvalid
		}
		if err := adjustGroupBaselinesForRemovedTraffic(tx, []string{email}); err != nil {
			return err
		}
		if err := archiveClosedWindowsTx(tx, []string{email}, trafficWindowReset); err != nil {
			return err
		}
		res := tx.Model(&xray.ClientTraffic{}).
			Where("id = ? AND email = ? AND up = ? AND down = ? AND counter_epoch = ?",
				traffic.Id, email, traffic.Up, traffic.Down, traffic.CounterEpoch).
			UpdateColumns(map[string]any{"up": 0, "down": 0, "counter_epoch": traffic.CounterEpoch + 1})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrTsubasaAccountingStale
		}
		// Preserve inbound window, expiry, enable, last-online, sibling usage and raw cursor.
		// Next raw sample is a delta from the committed reset boundary, not zero.
		return nil
	})
}

// resetTsubasaUsage handles targeted local manual reset: poll/commit running generation under operation+inbound locks.
// Inactive targets require proof prior generations stopped; never use generic re-enable or node/Xray path.
func resetTsubasaUsage(id int, email string) error {
	end, admitted := BeginDatabaseWork()
	if !admitted {
		return ErrDatabaseRestoring
	}
	defer end()
	ctx, cancel := databaseWorkContext(30 * time.Second)
	defer cancel()

	tsubasaRuntime.operation.Lock()
	defer tsubasaRuntime.operation.Unlock()
	defer lockInbound(id).Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tsubasaRuntime.Lock()
	tsubasaRuntime.pending = true
	controller := tsubasaRuntime.controller
	tsubasaRuntime.Unlock()
	defer func() {
		tsubasaRuntime.Lock()
		tsubasaRuntime.pending = false
		tsubasaRuntime.Unlock()
	}()

	stop := func(cause error) error { return stopTsubasaOwned(controller, ctx, cause) }
	before, err := TsubasaQuotaProjectionSnapshot(database.GetDB().WithContext(ctx), id, time.Now())
	if err != nil {
		if controller != nil && controller.Running() {
			return stop(err)
		}
		return err
	}
	if email != "" {
		if _, ok := before.Peers[email]; !ok {
			return ErrTsubasaAccountingStale
		}
	}
	var sample *tsubasa.UserObservation
	var wasCurrent bool
	if controller != nil && controller.Running() {
		owned := tsubasaRuntime.owned
		if owned == nil || owned.stopped || owned.inboundID != id ||
			controller.ReadyGeneration() != owned.generation {
			return stop(ErrTsubasaAccountingStale)
		}
		wasCurrent = controller.MatchesConfig(tsubasaDraft(before.EffectiveInbound), time.Now())
		observed, err := controller.ObserveUsers(ctx)
		if err != nil {
			return stop(err)
		}
		if err := owned.apply(ctx, observed); err != nil {
			return stop(err)
		}
		sample = &observed
	} else {
		// Do not trust an absent controller as proof of process death.
		if err := retireStoppedTsubasaAccounting(ctx, tsubasaRuntime.owned, tsubasa.OwnedProcessGone); err != nil {
			return err
		}
		tsubasaRuntime.owned = nil
		clearTsubasaReady()
	}
	if err := writeTsubasaUsageReset(ctx, before, email, sample); err != nil {
		if sample != nil {
			// The committed scrape may itself have depleted an old peer.
			return stop(err)
		}
		return err
	}
	InvalidateSubData()
	if sample == nil {
		return nil
	}
	// Newly eligible peers await reconciliation; preserve healthy generation and raw cursors.
	// If a scrape exhausts a previously active peer or the config is obsolete, revoke the old roster immediately.
	after, err := TsubasaQuotaProjectionSnapshot(database.GetDB().WithContext(ctx), id, time.Now())
	if err != nil || !wasCurrent || !after.InboundState.Eligible() {
		return stop(err)
	}
	active := make(map[TsubasaAccountingBinding]bool, len(after.ActiveBindings))
	for _, binding := range after.ActiveBindings {
		active[binding] = true
	}
	for _, binding := range tsubasaRuntime.owned.bindings {
		if !active[binding] {
			return stop(nil)
		}
	}
	return nil
}
