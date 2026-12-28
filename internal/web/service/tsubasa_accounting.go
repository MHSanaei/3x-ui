package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var (
	// ErrTsubasaAccountingStale means the requested process generation,
	// normalized membership, or traffic row is no longer the owned identity.
	ErrTsubasaAccountingStale = errors.New("stale Tsubasa accounting identity")
	// ErrTsubasaCounterRegression means previously committed raw observations
	// cannot be reconciled with this sample. Do not treat it as a restart.
	ErrTsubasaCounterRegression     = errors.New("Tsubasa raw counter regressed")
	ErrTsubasaAccountingInvalid     = errors.New("invalid Tsubasa accounting sample")
	errTsubasaAccountingBindingGone = fmt.Errorf("Tsubasa accounting binding gone or replaced: %w", ErrTsubasaAccountingStale)
)

// TsubasaAccountingBinding describes a normalized membership in the exact
// active roster of an owned core launch. It contains no authentication secret.
type TsubasaAccountingBinding struct {
	ClientID    int
	Incarnation string
	PeerName    string
	Email       string
	TrafficID   int
}

// tsubasaAccountingPeerName mirrors the adapter's stable email-derived peer
// name; registration checks it alongside the actual normalized membership.
func tsubasaAccountingPeerName(email string) string {
	h := sha256.Sum256([]byte(email))
	return "peer_" + hex.EncodeToString(h[:16])
}

func validTsubasaAccountingGeneration(generation string) bool {
	id, err := uuid.Parse(generation)
	return err == nil && id != uuid.Nil && id.String() == generation
}

func tsubasaAccountingWrite(ctx context.Context, background bool, fn func(*gorm.DB) error) error {
	if ctx == nil {
		return ErrTsubasaAccountingInvalid
	}
	return submitTrafficWriteContext(ctx, func() error {
		db := database.GetDB()
		if db == nil {
			return ErrTsubasaAccountingStale
		}
		return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			return fn(tx)
		})
	}, background)
}

func tsubasaAccountingMissing(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrTsubasaAccountingStale
	}
	return err
}

func tsubasaAccountingInbound(tx *gorm.DB, inboundID int) (model.Inbound, error) {
	var ib model.Inbound
	err := tx.Select("id", "protocol", "node_id", "enable", "expiry_time", "up", "down", "snapshot_revision").
		Where("id = ? AND protocol = ? AND node_id IS NULL", inboundID, model.Tsubasa).Take(&ib).Error
	return ib, tsubasaAccountingMissing(err)
}

// Resolve one exact current identity: ClientTraffic is globally email-keyed; client_inbounds is authoritative.
// Pin the row ID, not the legacy client_traffics.inbound_id, to this generation.
func tsubasaAccountingResolveBinding(tx *gorm.DB, inboundID int, binding TsubasaAccountingBinding, expectedTrafficID int) (model.ClientRecord, xray.ClientTraffic, error) {
	var membership model.ClientInbound
	var client model.ClientRecord
	var traffic xray.ClientTraffic
	if err := tx.Select("client_id", "inbound_id", "incarnation").
		Where("client_id = ? AND inbound_id = ?", binding.ClientID, inboundID).Take(&membership).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return client, traffic, errTsubasaAccountingBindingGone
		}
		return client, traffic, err
	}
	if membership.Incarnation == "" {
		return client, traffic, ErrTsubasaAccountingStale
	}
	if membership.Incarnation != binding.Incarnation {
		return client, traffic, errTsubasaAccountingBindingGone
	}
	var memberships int64
	if err := tx.Model(&model.ClientInbound{}).Where("client_id = ?", binding.ClientID).Count(&memberships).Error; err != nil {
		return client, traffic, err
	}
	if memberships != 1 {
		return client, traffic, errTsubasaAccountingBindingGone
	}
	if err := tx.Select("id", "email", "enable", "expiry_time").
		Where("id = ?", binding.ClientID).Take(&client).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return client, traffic, errTsubasaAccountingBindingGone
		}
		return client, traffic, err
	}
	if client.Email != binding.Email || binding.PeerName != tsubasaAccountingPeerName(client.Email) {
		return client, traffic, errTsubasaAccountingBindingGone
	}
	if err := tx.Select("id", "email", "up", "down", "last_online").
		Where("email = ?", client.Email).Take(&traffic).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return client, traffic, errTsubasaAccountingBindingGone
		}
		return client, traffic, err
	}
	if traffic.Id <= 0 {
		return client, traffic, ErrTsubasaAccountingStale
	}
	if expectedTrafficID != 0 && traffic.Id != expectedTrafficID {
		return client, traffic, errTsubasaAccountingBindingGone
	}
	return client, traffic, nil
}

func validTsubasaAccountingIdentityBase(identity tsubasa.ProcessIdentity) bool {
	return validTsubasaAccountingGeneration(identity.BootID) && identity.PID > 0 &&
		identity.StartTicks > 0 && identity.StartTicks <= math.MaxInt64
}

func validTsubasaAccountingIdentity(identity tsubasa.ProcessIdentity) bool {
	if !validTsubasaAccountingIdentityBase(identity) ||
		!strings.HasPrefix(identity.PIDNamespace, "pid:[") ||
		!strings.HasSuffix(identity.PIDNamespace, "]") {
		return false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(identity.PIDNamespace, "pid:["), "]")
	inode, err := strconv.ParseUint(raw, 10, 64)
	return err == nil && inode > 0 && strconv.FormatUint(inode, 10) == raw
}

// BeginTsubasaAccountingGeneration registers the exact active roster before a positively owned zero-start process's first sample.
// Caller must stop and close the predecessor and owns process lifecycle.
func BeginTsubasaAccountingGeneration(ctx context.Context, inboundID int, generation string, startedAt time.Time, identity tsubasa.ProcessIdentity, expectedRevision string, bindings []TsubasaAccountingBinding) error {
	started := startedAt.UnixMilli()
	if inboundID <= 0 || !validTsubasaAccountingGeneration(generation) || !validTsubasaAccountingIdentity(identity) || expectedRevision == "" || started <= 0 || len(bindings) == 0 || len(bindings) > 64 {
		return ErrTsubasaAccountingInvalid
	}
	bindings = append([]TsubasaAccountingBinding(nil), bindings...)
	ids := make(map[int]bool, len(bindings))
	names := make(map[string]bool, len(bindings))
	for _, binding := range bindings {
		if binding.ClientID <= 0 || binding.TrafficID <= 0 || binding.Incarnation == "" || binding.Email == "" ||
			strings.TrimSpace(binding.Email) != binding.Email ||
			binding.PeerName != tsubasaAccountingPeerName(binding.Email) ||
			ids[binding.ClientID] || names[binding.PeerName] {
			return ErrTsubasaAccountingInvalid
		}
		ids[binding.ClientID], names[binding.PeerName] = true, true
	}
	return tsubasaAccountingWrite(ctx, false, func(tx *gorm.DB) error {
		ib, err := tsubasaAccountingInbound(tx, inboundID)
		if err != nil {
			return err
		}
		if !ib.Enable || ib.SnapshotRevision != expectedRevision || ib.ExpiryTime < 0 || (ib.ExpiryTime > 0 && ib.ExpiryTime <= started) {
			return ErrTsubasaAccountingStale
		}
		projection, err := ReadTsubasaQuotaProjection(tx, inboundID, startedAt)
		if err != nil {
			return err
		}
		slices.SortFunc(bindings, func(a, b TsubasaAccountingBinding) int {
			return strings.Compare(a.PeerName, b.PeerName)
		})
		if !slices.Equal(projection.ActiveBindings, bindings) {
			return ErrTsubasaAccountingStale
		}
		var existing int64
		if err := tx.Model(&model.TsubasaCounterGeneration{}).
			Where("generation = ? OR active = ?", generation, true).
			Count(&existing).Error; err != nil {
			return err
		}
		if existing != 0 {
			return ErrTsubasaAccountingStale
		}
		cursors := make([]model.TsubasaCounterCursor, 0, len(bindings))
		for _, binding := range bindings {
			client, traffic, err := tsubasaAccountingResolveBinding(tx, inboundID, binding, binding.TrafficID)
			if err != nil {
				return err
			}
			if !client.Enable || client.ExpiryTime < 0 || (client.ExpiryTime > 0 && client.ExpiryTime <= started) {
				return ErrTsubasaAccountingStale
			}
			cursors = append(cursors, model.TsubasaCounterCursor{
				Generation: generation, InboundID: inboundID, ClientID: binding.ClientID,
				Incarnation: binding.Incarnation, PeerName: binding.PeerName, Email: binding.Email,
				TrafficID: traffic.Id,
			})
		}
		if err := tx.Create(&model.TsubasaCounterGeneration{
			Generation: generation, InboundID: inboundID, Active: true, StartedAt: started,
			BootID: identity.BootID, PIDNamespace: identity.PIDNamespace, PID: identity.PID, StartTicks: int64(identity.StartTicks),
		}).Error; err != nil {
			return err
		}
		return tx.Create(&cursors).Error
	})
}

func tsubasaAccountingReadGeneration(tx *gorm.DB, inboundID int, generation string) (model.TsubasaCounterGeneration, error) {
	var row model.TsubasaCounterGeneration
	err := tx.Where("generation = ? AND inbound_id = ?", generation, inboundID).Take(&row).Error
	return row, tsubasaAccountingMissing(err)
}

// CloseTsubasaAccountingGeneration retires an exact generation after its owned process stops.
// Idempotent already-closed calls; future samples are always rejected.
func CloseTsubasaAccountingGeneration(ctx context.Context, inboundID int, generation string, stoppedAt time.Time) error {
	stopped := stoppedAt.UnixMilli()
	if inboundID <= 0 || !validTsubasaAccountingGeneration(generation) || stopped <= 0 {
		return ErrTsubasaAccountingInvalid
	}
	return tsubasaAccountingWrite(ctx, false, func(tx *gorm.DB) error {
		row, err := tsubasaAccountingReadGeneration(tx, inboundID, generation)
		if err != nil {
			return err
		}
		if !row.Active {
			return nil
		}
		if stopped < row.StartedAt || stopped < row.LastSampleAt {
			return ErrTsubasaAccountingInvalid
		}
		res := tx.Model(&model.TsubasaCounterGeneration{}).
			Where("generation = ? AND inbound_id = ? AND active = ?", generation, inboundID, true).
			UpdateColumns(map[string]any{"active": false, "closed_at": stopped})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrTsubasaAccountingStale
		}
		return nil
	})
}

// Raw cursors can reach MaxInt64; panel usage saturates at TrafficMax.
// Check before addition: even SQL LEAST(base+delta, limit) may overflow PostgreSQL.
func tsubasaAccountingSaturatedAdd(base, delta int64) (int64, error) {
	if base < 0 || base > database.TrafficMax || delta < 0 {
		return 0, ErrTsubasaAccountingInvalid
	}
	if delta >= database.TrafficMax-base {
		return database.TrafficMax, nil
	}
	return base + delta, nil
}

// ApplyTsubasaAccountingSample atomically consumes a complete cumulative snapshot for a registered zero-start generation.
// Only accounts counters; never launches, enables, enforces quota, resets usage or invokes Xray lifecycle.
func ApplyTsubasaAccountingSample(ctx context.Context, inboundID int, generation string, capturedAt time.Time, users []tsubasa.ControlUser) error {
	return applyTsubasaAccountingSample(ctx, inboundID, generation, capturedAt, users, nil)
}

type tsubasaFinalSample struct {
	startedAt time.Time
	identity  tsubasa.ProcessIdentity
	stoppedAt time.Time
}

// finalizeTsubasaAccountingSample requires the operation owner to prove the exact sampled process stopped.
// Atomically validate, charge retained bindings (never replaced/deleted peers) and close; live apply stays strict.
func finalizeTsubasaAccountingSample(ctx context.Context, inboundID int, sample tsubasa.UserObservation, stoppedAt time.Time) error {
	if !validTsubasaAccountingIdentity(sample.Identity) || sample.StartedAt.UnixMilli() <= 0 ||
		sample.CapturedAt.Before(sample.StartedAt) || stoppedAt.Before(sample.CapturedAt) {
		return ErrTsubasaAccountingInvalid
	}
	final := &tsubasaFinalSample{startedAt: sample.StartedAt, identity: sample.Identity, stoppedAt: stoppedAt}
	return applyTsubasaAccountingSample(ctx, inboundID, sample.Generation, sample.CapturedAt, sample.Users, final)
}

func applyTsubasaAccountingSample(ctx context.Context, inboundID int, generation string, capturedAt time.Time, users []tsubasa.ControlUser, final *tsubasaFinalSample) error {
	captured := capturedAt.UnixMilli()
	if inboundID <= 0 || !validTsubasaAccountingGeneration(generation) || captured <= 0 || len(users) == 0 || len(users) > 64 {
		return ErrTsubasaAccountingInvalid
	}
	byName := make(map[string]tsubasa.ControlUser, len(users))
	for _, user := range users {
		if user.Name == "" || len(user.Name) > 64 || user.BytesFromClient < 0 || user.BytesToClient < 0 ||
			user.Sessions < 0 || user.Sessions > math.MaxInt32 || user.Flows < 0 || user.Flows > math.MaxInt32 ||
			user.Since.Unix() <= 0 {
			return ErrTsubasaAccountingInvalid
		}
		if _, exists := byName[user.Name]; exists {
			return ErrTsubasaAccountingInvalid
		}
		byName[user.Name] = user
	}
	return tsubasaAccountingWrite(ctx, final == nil, func(tx *gorm.DB) error {
		epoch, err := tsubasaAccountingReadGeneration(tx, inboundID, generation)
		if err != nil {
			return err
		}
		if !epoch.Active {
			return ErrTsubasaAccountingStale
		}
		if captured < epoch.StartedAt || captured < epoch.LastSampleAt {
			return ErrTsubasaCounterRegression
		}
		if final != nil && (epoch.StartedAt != final.startedAt.UnixMilli() ||
			epoch.BootID != final.identity.BootID || epoch.PIDNamespace != final.identity.PIDNamespace ||
			epoch.PID != final.identity.PID || epoch.StartTicks <= 0 ||
			uint64(epoch.StartTicks) != final.identity.StartTicks) {
			return ErrTsubasaAccountingStale
		}
		ib, err := tsubasaAccountingInbound(tx, inboundID)
		if err != nil && (final == nil || !errors.Is(err, ErrTsubasaAccountingStale)) {
			return err
		}
		inboundGone := err != nil
		var cursors []model.TsubasaCounterCursor
		if err := tx.Where("generation = ? AND inbound_id = ?", generation, inboundID).
			Order("client_id ASC").Limit(65).Find(&cursors).Error; err != nil {
			return err
		}
		if len(cursors) != len(byName) {
			return ErrTsubasaAccountingStale
		}
		var inboundDeltaUp, inboundDeltaDown int64
		for _, cursor := range cursors {
			user, ok := byName[cursor.PeerName]
			if !ok {
				return ErrTsubasaAccountingStale
			}
			if cursor.RawFrom < 0 || cursor.RawTo < 0 ||
				user.BytesFromClient < cursor.RawFrom || user.BytesToClient < cursor.RawTo ||
				(cursor.SinceUnix != 0 && cursor.SinceUnix != user.Since.Unix()) {
				return ErrTsubasaCounterRegression
			}
			if cursor.ClientID <= 0 || cursor.TrafficID <= 0 || cursor.Incarnation == "" ||
				cursor.Email == "" || strings.TrimSpace(cursor.Email) != cursor.Email ||
				cursor.PeerName != tsubasaAccountingPeerName(cursor.Email) {
				return ErrTsubasaAccountingInvalid
			}
			// Validate every old cursor's raw observation, even those that
			// cannot safely receive the old generation's final bytes.
			if inboundGone {
				continue
			}
			binding := TsubasaAccountingBinding{
				ClientID: cursor.ClientID, Incarnation: cursor.Incarnation,
				Email: cursor.Email, PeerName: cursor.PeerName,
			}
			_, traffic, err := tsubasaAccountingResolveBinding(tx, inboundID, binding, cursor.TrafficID)
			if err != nil {
				if final != nil && errors.Is(err, errTsubasaAccountingBindingGone) {
					// The old membership/traffic identity no longer
					// exists or differs. Never charge the replacement.
					continue
				}
				return err
			}
			deltaUp := user.BytesFromClient - cursor.RawFrom
			deltaDown := user.BytesToClient - cursor.RawTo
			up, err := tsubasaAccountingSaturatedAdd(traffic.Up, deltaUp)
			if err != nil {
				return err
			}
			down, err := tsubasaAccountingSaturatedAdd(traffic.Down, deltaDown)
			if err != nil {
				return err
			}
			if deltaUp != 0 || deltaDown != 0 {
				res := tx.Model(&xray.ClientTraffic{}).
					Where("id = ? AND email = ? AND up = ? AND down = ?", traffic.Id, traffic.Email, traffic.Up, traffic.Down).
					UpdateColumns(map[string]any{
						"up": up, "down": down,
						"last_online": gorm.Expr(database.GreatestExpr("last_online", "?"), captured),
					})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected != 1 {
					return ErrTsubasaAccountingStale
				}
			}
			inboundDeltaUp, err = tsubasaAccountingSaturatedAdd(inboundDeltaUp, deltaUp)
			if err != nil {
				return err
			}
			inboundDeltaDown, err = tsubasaAccountingSaturatedAdd(inboundDeltaDown, deltaDown)
			if err != nil {
				return err
			}
			res := tx.Model(&model.TsubasaCounterCursor{}).
				Where("generation = ? AND client_id = ? AND incarnation = ? AND raw_from = ? AND raw_to = ?",
					generation, cursor.ClientID, cursor.Incarnation, cursor.RawFrom, cursor.RawTo).
				UpdateColumns(map[string]any{
					"raw_from": user.BytesFromClient, "raw_to": user.BytesToClient,
					"since_unix": user.Since.Unix(), "sessions": user.Sessions,
					"flows": user.Flows, "last_sample_at": captured,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrTsubasaAccountingStale
			}
		}
		up, err := tsubasaAccountingSaturatedAdd(ib.Up, inboundDeltaUp)
		if err != nil {
			return err
		}
		down, err := tsubasaAccountingSaturatedAdd(ib.Down, inboundDeltaDown)
		if err != nil {
			return err
		}
		if inboundDeltaUp != 0 || inboundDeltaDown != 0 {
			res := tx.Model(&model.Inbound{}).
				Where("id = ? AND protocol = ? AND node_id IS NULL AND up = ? AND down = ?",
					inboundID, model.Tsubasa, ib.Up, ib.Down).
				UpdateColumns(map[string]any{"up": up, "down": down})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrTsubasaAccountingStale
			}
		}
		updates := map[string]any{"last_sample_at": captured}
		if final != nil {
			updates["active"] = false
			updates["closed_at"] = final.stoppedAt.UnixMilli()
		}
		res := tx.Model(&model.TsubasaCounterGeneration{}).
			Where("generation = ? AND inbound_id = ? AND active = ? AND last_sample_at = ?",
				generation, inboundID, true, epoch.LastSampleAt).
			UpdateColumns(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrTsubasaAccountingStale
		}
		return nil
	})
}
