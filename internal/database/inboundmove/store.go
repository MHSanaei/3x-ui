// Package inboundmove persists inbound-move coordination and participant reservations.
package inboundmove

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	Reserved         = "reserved"
	Executing        = "executing"
	RecoveryRequired = "recovery_required"
	Cancelled        = "cancelled"

	Source      = "source"
	Destination = "destination"
)

var (
	ErrInvalidPlan        = errors.New("invalid inbound move plan")
	ErrIdentityMismatch   = errors.New("inbound move identity changed")
	ErrReserved           = errors.New("inbound move resource is reserved")
	ErrInvalidPhase       = errors.New("inbound move phase does not allow this transition")
	ErrStaleEpoch         = errors.New("stale inbound move epoch")
	ErrEpochSequence      = errors.New("invalid PostgreSQL inbound move epoch sequence")
	ErrSourceStateChanged = errors.New("inbound move source no longer matches the coordinator preview")
	ErrHostBoundSetting   = errors.New("the inbound uses something of the server it runs on")
)

// Plan binds an idempotency key to a logical inbound and a preview digest. Node ID zero denotes the master.
type Plan struct {
	OperationID            string
	InboundID              int
	SourceNodeID           int
	DestinationNodeID      int
	SnapshotDigest         string
	KeepDisabled           bool
	CoordinatorIncarnation string
	SourceBinding          model.InboundMoveHostBinding
	DestinationBinding     model.InboundMoveHostBinding
}

// Reserve claims the current inbound for one move. A replay returns the original job, even after cancellation.
func Reserve(ctx context.Context, db *gorm.DB, p Plan) (job model.InboundMoveJob, err error) {
	if !validBinding(p.OperationID, p.SnapshotDigest) || p.InboundID <= 0 || p.SourceNodeID < 0 ||
		p.DestinationNodeID < 0 || p.SourceNodeID == p.DestinationNodeID {
		return job, ErrInvalidPlan
	}
	if p.CoordinatorIncarnation != "" && !validDigest(p.CoordinatorIncarnation) {
		return job, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := checkCoordinatorIncarnation(p.CoordinatorIncarnation); err != nil {
			return err
		}
		if p.SourceNodeID == 0 || p.DestinationNodeID == 0 {
			if err := lockLocalRestartAdmission(tx); err != nil {
				return err
			}
		}
		if found, err := findJob(tx, p, &job); found || err != nil {
			return err
		}
		if p.SourceNodeID == 0 || p.DestinationNodeID == 0 {
			if err := checkLocalRestartIdle(tx); err != nil {
				return err
			}
		}
		for _, id := range []int{min(p.SourceNodeID, p.DestinationNodeID), max(p.SourceNodeID, p.DestinationNodeID)} {
			if err := lockNodeMoveAdmission(tx, id); err != nil {
				return err
			}
		}
		var epoch int64
		if tx.Name() == database.DialectPostgres {
			// Serialize new epochs in this schema so the committed high-water
			// mark cannot advance between the check and the insert.
			if err := tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(current_schema()))", 0x584d4550).Error; err != nil {
				return err
			}
			if found, err := findJob(tx, p, &job); found || err != nil {
				return err
			}
			var err error
			epoch, err = nextPostgresEpoch(tx)
			if err != nil {
				return err
			}
		}
		job = model.InboundMoveJob{
			Epoch:       epoch,
			OperationID: p.OperationID, InboundID: p.InboundID, ActiveInboundID: &p.InboundID,
			SourceNodeID: p.SourceNodeID, DestinationNodeID: p.DestinationNodeID,
			SnapshotDigest: p.SnapshotDigest, KeepDisabled: p.KeepDisabled, Phase: Reserved, CoordinatorIncarnation: p.CoordinatorIncarnation,
			SourceBinding: p.SourceBinding, DestinationBinding: p.DestinationBinding,
		}
		if err := bindCurrentHosts(tx, &job); err != nil {
			return err
		}
		// bindCurrentHosts locked the inbound, so a reservation of another panel cannot come in after this.
		if err := checkParticipantFence(tx, []int{p.InboundID}); err != nil {
			return err
		}
		result := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "active_inbound_id"}}, DoNothing: true,
		}).Create(&job)
		if result.Error != nil || result.RowsAffected == 1 {
			return result.Error
		}
		if found, err := findJob(tx, p, &job); found || err != nil {
			return err
		}
		return ErrReserved
	})
	if err != nil {
		return model.InboundMoveJob{}, err
	}
	return job, nil
}

func nextPostgresEpoch(tx *gorm.DB) (int64, error) {
	var epoch struct{ Next, HighWater int64 }
	if err := tx.Raw(`
		SELECT COALESCE(nextval(pg_get_serial_sequence('inbound_move_jobs', 'id')), 0) AS next,
		       COALESCE(MAX(id), 0) AS high_water
		FROM inbound_move_jobs`).Scan(&epoch).Error; err != nil {
		return 0, fmt.Errorf("%w: %w", ErrEpochSequence, err)
	}
	if epoch.Next <= epoch.HighWater || epoch.Next <= 0 {
		return 0, fmt.Errorf("%w: allocated %d, high-water mark %d", ErrEpochSequence, epoch.Next, epoch.HighWater)
	}
	return epoch.Next, nil
}

func findJob(tx *gorm.DB, p Plan, job *model.InboundMoveJob) (bool, error) {
	var existing model.InboundMoveJob
	err := tx.Where("operation_id = ?", p.OperationID).Take(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existing.InboundID != p.InboundID || existing.SourceNodeID != p.SourceNodeID ||
		existing.DestinationNodeID != p.DestinationNodeID || existing.SnapshotDigest != p.SnapshotDigest || existing.KeepDisabled != p.KeepDisabled ||
		existing.CoordinatorIncarnation != p.CoordinatorIncarnation || existing.SourceBinding != p.SourceBinding ||
		existing.DestinationBinding != p.DestinationBinding {
		return true, ErrIdentityMismatch
	}
	*job = existing
	return true, nil
}

func bindCurrentHosts(tx *gorm.DB, job *model.InboundMoveJob) error {
	var inbound model.Inbound
	if err := locked(tx).Select("id", "node_id", "tag", "origin_node_guid").Take(&inbound, job.InboundID).Error; err != nil {
		return err
	}
	if inboundNodeID(inbound.NodeID) != job.SourceNodeID {
		return ErrIdentityMismatch
	}
	job.InboundTag = inbound.Tag
	if job.CoordinatorIncarnation != "" && job.InboundTag == "" {
		return ErrInvalidPlan
	}
	for _, id := range []int{job.SourceNodeID, job.DestinationNodeID} {
		if id == 0 {
			continue
		}
		var node model.Node
		if err := tx.Select("id", "guid", "enable").Take(&node, id).Error; err != nil {
			return err
		}
		if !node.Enable || (job.CoordinatorIncarnation != "" && !validLabel(node.Guid, 64)) ||
			(id == job.SourceNodeID && inbound.OriginNodeGuid != "" && inbound.OriginNodeGuid != node.Guid) {
			return ErrInvalidPlan
		}
		if id == job.SourceNodeID {
			job.SourceNodeGUID = node.Guid
		} else {
			job.DestinationNodeGUID = node.Guid
		}
	}
	if job.SourceNodeGUID != "" && job.SourceNodeGUID == job.DestinationNodeGUID {
		return ErrIdentityMismatch
	}
	return nil
}

// CheckInboundFence reads the coordinator reservation and fails closed on a database error.
// Mutation paths must synchronize reservation creation with this check before enabling moves.
func CheckInboundFence(ctx context.Context, db *gorm.DB, inboundID int) error {
	return CheckInboundFences(ctx, db, []int{inboundID})
}

// CheckInboundFences checks one bounded write batch for active move reservations.
func CheckInboundFences(ctx context.Context, db *gorm.DB, inboundIDs []int) error {
	if len(inboundIDs) == 0 {
		return nil
	}
	// A caller's query can have an order and a lock of its own, which must not end up in these.
	db = db.Session(&gorm.Session{NewDB: true, Context: ctx})
	var epoch int64
	result := db.Model(&model.InboundMoveJob{}).
		Select("id").Where("active_inbound_id IN ?", inboundIDs).Limit(1).Scan(&epoch)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 0 {
		return ErrReserved
	}
	return checkParticipantFence(db, inboundIDs)
}

// ReservedSince lists the inbounds of this panel that a move reserved after since, in milliseconds: its own moves
// and those of other panels.
func ReservedSince(db *gorm.DB, since int64) ([]int, error) {
	db = db.Session(&gorm.Session{NewDB: true})
	var ids []int
	err := db.Raw("SELECT active_inbound_id FROM inbound_move_jobs WHERE active_inbound_id IS NOT NULL AND created_at > ? "+
		"UNION SELECT local_inbound_id FROM inbound_move_participants WHERE active_resource IS NOT NULL AND local_inbound_id > 0 AND created_at > ?",
		since, since).Scan(&ids).Error
	return ids, err
}

func checkParticipantFence(db *gorm.DB, inboundIDs []int) error {
	var epoch int64
	result := db.Model(&model.InboundMoveParticipant{}).Select("epoch").
		Where("local_inbound_id IN ? AND active_resource IS NOT NULL", inboundIDs).Limit(1).Scan(&epoch)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 0 {
		return ErrReserved
	}
	return nil
}

// GuardNodeMutation orders a node configuration mutation against reservation creation.
// The caller must use the same write transaction for this check and the mutation.
func GuardNodeMutation(tx *gorm.DB, id int) error {
	if id <= 0 {
		return nil
	}
	if err := lockNodeMoveAdmission(tx, id); err != nil {
		return err
	}
	var epoch int64
	result := tx.Model(&model.InboundMoveJob{}).Select("id").
		Where("active_inbound_id IS NOT NULL AND (source_node_id = ? OR destination_node_id = ?)", id, id).
		Limit(1).Scan(&epoch)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 0 {
		return ErrReserved
	}
	return nil
}

func lockNodeMoveAdmission(tx *gorm.DB, id int) error {
	if id <= 0 || tx.Name() != database.DialectPostgres {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", 0x584d4e44, strconv.Itoa(id)).Error
}

// BeginExecution records intent before a participant call. Replaying it does not authorize replaying an RPC.
func BeginExecution(ctx context.Context, db *gorm.DB, operationID string, epoch int64) error {
	return transition(ctx, db, operationID, epoch, Reserved, Executing)
}

// RequireRecovery keeps the reservation when the current step lacks verified participant evidence.
func RequireRecovery(ctx context.Context, db *gorm.DB, operationID string, epoch int64, step Step) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		var job model.InboundMoveJob
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if step == "" || job.PendingStep != string(step) || job.ActiveInboundID == nil {
			return ErrInvalidPhase
		}
		switch job.Phase {
		case Executing, CleanupPending:
			return tx.Model(&job).Update("phase", RecoveryRequired).Error
		case RecoveryRequired:
			return nil
		default:
			return ErrInvalidPhase
		}
	})
}

// CancelBeforeExecution frees a reservation only before any participant call could have started.
func CancelBeforeExecution(ctx context.Context, db *gorm.DB, operationID string, epoch int64) error {
	return transition(ctx, db, operationID, epoch, Reserved, Cancelled)
}

func transition(ctx context.Context, db *gorm.DB, operationID string, epoch int64, from, to string) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		var job model.InboundMoveJob
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if job.Phase == to {
			return nil
		}
		if job.Phase != from {
			return ErrInvalidPhase
		}
		updates := map[string]any{"phase": to}
		if from == Reserved && to == Executing {
			updates["pending_step"] = string(ReserveSource)
		}
		if to == Cancelled {
			updates["active_inbound_id"] = nil
		}
		return tx.Model(&job).Updates(updates).Error
	})
}

// ParticipantRequest binds a canonical panel-local resource to one authenticated coordinator, role and epoch.
type ParticipantRequest struct {
	OperationID     string
	CoordinatorGUID string
	Epoch           int64
	InboundID       int
	Role            string
	Resource        string
	SnapshotDigest  string
	KeepDisabled    bool
	ExpectedLocalID int
	Authority       model.InboundMoveAuthority
}

// ReserveParticipant durably reserves the resource before staging or quiescing an inbound.
// A replay of a released receipt never creates a new reservation.
func ReserveParticipant(ctx context.Context, db *gorm.DB, p ParticipantRequest) (receipt model.InboundMoveParticipant, err error) {
	return ReserveBoundParticipant(ctx, db, p, nil)
}

// ReserveBoundParticipant binds the local row in the same transaction as the reservation.
func ReserveBoundParticipant(ctx context.Context, db *gorm.DB, p ParticipantRequest, bind func(*gorm.DB) (int, error)) (receipt model.InboundMoveParticipant, err error) {
	if !validBinding(p.OperationID, p.SnapshotDigest) || !validLabel(p.CoordinatorGUID, 128) ||
		!validLabel(p.Resource, 255) || p.Epoch <= 0 || p.InboundID <= 0 || (p.Role != Source && p.Role != Destination) {
		return receipt, ErrInvalidPlan
	}
	err = write(ctx, db, func(tx *gorm.DB) error {
		if err := authorizePeerAction(tx, p); err != nil {
			return err
		}
		if err := lockParticipantEpoch(tx, p); err != nil {
			return err
		}
		if found, err := findParticipant(tx, p, &receipt); found || err != nil {
			return err
		}
		var latest model.InboundMoveParticipant
		err := tx.Select("epoch", "active_resource").
			Where("coordinator_guid = ? AND inbound_id = ?", p.CoordinatorGUID, p.InboundID).
			Order("epoch DESC").Take(&latest).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if latest.Epoch >= p.Epoch {
			return ErrStaleEpoch
		}
		if latest.ActiveResource != nil {
			return ErrReserved
		}
		receipt = model.InboundMoveParticipant{
			OperationID: p.OperationID, Role: p.Role, CoordinatorGUID: p.CoordinatorGUID,
			InboundID: p.InboundID, Epoch: p.Epoch, Resource: p.Resource,
			ActiveResource: &p.Resource, SnapshotDigest: p.SnapshotDigest, KeepDisabled: p.KeepDisabled, Authority: p.Authority,
		}
		if bind != nil {
			id, err := bind(tx)
			if err != nil {
				return err
			}
			if p.ExpectedLocalID != id {
				return ErrIdentityMismatch
			}
			receipt.LocalInboundID = id
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt)
		if result.Error != nil || result.RowsAffected == 1 {
			return result.Error
		}
		if found, err := findParticipant(tx, p, &receipt); found || err != nil {
			return err
		}
		return ErrReserved
	})
	if err != nil {
		return model.InboundMoveParticipant{}, err
	}
	return receipt, nil
}

// ReleaseParticipant releases the exact receipt. The caller must have proved that its reservation is safe to release.
func ReleaseParticipant(ctx context.Context, db *gorm.DB, p ParticipantRequest) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		if err := authorizePeerAction(tx, p); err != nil {
			return err
		}
		var receipt model.InboundMoveParticipant
		found, err := findParticipant(locked(tx), p, &receipt)
		if err != nil {
			return err
		}
		if !found {
			return gorm.ErrRecordNotFound
		}
		if receipt.ActiveResource == nil {
			return nil
		}
		if p.Authority != (model.InboundMoveAuthority{}) {
			return ErrInvalidPhase
		}
		return tx.Model(&receipt).Update("active_resource", nil).Error
	})
}

// ReadParticipant returns only the receipt for the exact operation binding.
func ReadParticipant(ctx context.Context, db *gorm.DB, p ParticipantRequest) (model.InboundMoveParticipant, error) {
	var receipt model.InboundMoveParticipant
	found, err := findParticipant(db.WithContext(ctx), p, &receipt)
	if err == nil && !found {
		err = gorm.ErrRecordNotFound
	}
	return receipt, err
}

// RecordSourceBatch records the final source sample in the transaction that accounts its bytes.
// A replay of the same receipt returns false even after later ordinary samples have committed.
func RecordSourceBatch(tx *gorm.DB, p ParticipantRequest, batchID string) (bool, error) {
	if p.Role != Source || p.KeepDisabled || !validBinding(batchID, p.SnapshotDigest) {
		return false, ErrInvalidPlan
	}
	if err := authorizePeerAction(tx, p); err != nil {
		return false, err
	}
	var receipt model.InboundMoveParticipant
	found, err := findParticipant(locked(tx), p, &receipt)
	if err != nil {
		return false, err
	}
	if !found {
		return false, gorm.ErrRecordNotFound
	}
	if receipt.SourceBatchID == batchID {
		return false, nil
	}
	if receipt.ActiveResource == nil || receipt.SourceBatchID != "" {
		return false, ErrInvalidPhase
	}
	if p.Authority != (model.InboundMoveAuthority{}) {
		action, err := readParticipantAction(tx, p, AccountSource)
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && action.ResultDigest != "") {
			return false, ErrInvalidPhase
		}
		if err != nil {
			return false, err
		}
	}
	if err := tx.Model(&receipt).Update("source_batch_id", batchID).Error; err != nil {
		return false, err
	}
	return true, nil
}

func findParticipant(tx *gorm.DB, p ParticipantRequest, receipt *model.InboundMoveParticipant) (bool, error) {
	var existing model.InboundMoveParticipant
	err := tx.Where("operation_id = ? AND role = ?", p.OperationID, p.Role).Take(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existing.CoordinatorGUID != p.CoordinatorGUID || existing.InboundID != p.InboundID || existing.Epoch != p.Epoch ||
		existing.Resource != p.Resource || existing.SnapshotDigest != p.SnapshotDigest || existing.KeepDisabled != p.KeepDisabled ||
		existing.Authority != p.Authority || (p.KeepDisabled && p.Role == Source && existing.LocalInboundID != p.ExpectedLocalID) {
		return true, ErrIdentityMismatch
	}
	*receipt = existing
	return true, nil
}

func lockParticipantEpoch(tx *gorm.DB, p ParticipantRequest) error {
	if tx.Name() != database.DialectPostgres {
		return nil
	}
	// Serialize only the epoch for this logical participant, not node traffic or other moves.
	return tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", 0x584d4f56,
		fmt.Sprintf("%s/%d", p.CoordinatorGUID, p.InboundID)).Error
}

func write(ctx context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := database.LockPostgresWriter(tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

func locked(tx *gorm.DB) *gorm.DB {
	return tx.Clauses(clause.Locking{Strength: "UPDATE"})
}

func validBinding(operationID, digest string) bool {
	id, err := uuid.Parse(operationID)
	return err == nil && id != uuid.Nil && id.String() == operationID && validDigest(digest)
}

func validDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil && strings.ToLower(digest) == digest
}

func validLabel(value string, max int) bool {
	return value != "" && len(value) <= max && strings.TrimSpace(value) == value && !strings.ContainsRune(value, 0)
}
