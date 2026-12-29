package inboundmove

import (
	"context"
	"slices"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// DisableSourceForMove commits the disabled desired state before the runtime
// detaches the source listener. A failed or interrupted detach leaves it disabled.
func DisableSourceForMove(ctx context.Context, db *gorm.DB, operationID string, epoch int64) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		var job model.InboundMoveJob
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if !job.KeepDisabled || job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID ||
			job.PendingStep != string(QuiesceSource) || job.Phase != Executing || job.StepDispatchUntil == 0 {
			return ErrInvalidPhase
		}
		return setMoveSourceDisabled(tx, &job)
	})
}

// RecoverLocalSourceForMove authorizes only the missing local disable effect of
// the same fenced operation. Destination validation must already be durable.
func RecoverLocalSourceForMove(ctx context.Context, db *gorm.DB, operationID string, epoch int64, verify func(*gorm.DB, *model.InboundMoveJob) error) error {
	return write(ctx, db, func(tx *gorm.DB) error {
		var job model.InboundMoveJob
		if err := lockMoveJob(tx, operationID, epoch, &job); err != nil {
			return err
		}
		if !job.KeepDisabled || job.SourceNodeID != 0 || job.ActiveInboundID == nil || *job.ActiveInboundID != job.InboundID ||
			job.PendingStep != string(QuiesceSource) || job.Phase != RecoveryRequired || job.StepDispatchUntil == 0 || verify == nil {
			return ErrInvalidPhase
		}
		var validated model.InboundMoveCheckpoint
		if err := tx.Where("operation_id = ? AND step = ? AND epoch = ?", operationID, ValidateDestination, epoch).Take(&validated).Error; err != nil {
			return err
		}
		if validated.EvidenceDigest != job.SnapshotDigest {
			return ErrIdentityMismatch
		}
		if err := verify(tx, &job); err != nil {
			return err
		}
		return setMoveSourceDisabled(tx, &job)
	})
}

func setMoveSourceDisabled(tx *gorm.DB, job *model.InboundMoveJob) error {
	var inbound model.Inbound
	if err := locked(tx).Select("id", "node_id", "tag", "enable").Take(&inbound, job.InboundID).Error; err != nil {
		return err
	}
	if inbound.Tag != job.InboundTag || inboundNodeID(inbound.NodeID) != job.SourceNodeID {
		return ErrIdentityMismatch
	}
	if !inbound.Enable {
		return nil
	}
	return tx.Model(&inbound).Update("enable", false).Error
}

// finalizeOwnership keeps the central inbound and its references in place. The
// hosting change, selected-sync membership and checkpoint share one transaction.
func finalizeOwnership(tx *gorm.DB, job *model.InboundMoveJob, digest string) error {
	var verified model.InboundMoveCheckpoint
	if err := tx.Where("operation_id = ? AND step = ?", job.OperationID, VerifyDestination).Take(&verified).Error; err != nil {
		return err
	}
	if verified.Epoch != job.Epoch || verified.EvidenceDigest != digest {
		return ErrIdentityMismatch
	}
	var inbound model.Inbound
	if err := locked(tx).Select("id", "node_id", "tag", "origin_node_guid", "enable").Take(&inbound, job.InboundID).Error; err != nil {
		return err
	}
	if job.InboundTag == "" || inbound.Tag != job.InboundTag || inboundNodeID(inbound.NodeID) != job.SourceNodeID ||
		(job.SourceNodeID != 0 && inbound.OriginNodeGuid != "" && inbound.OriginNodeGuid != job.SourceNodeGUID) {
		return ErrIdentityMismatch
	}
	if job.KeepDisabled && inbound.Enable {
		return ErrInvalidPhase
	}
	var destination model.Node
	// Use the same row-lock order regardless of the direction of the move.
	for _, id := range []int{min(job.SourceNodeID, job.DestinationNodeID), max(job.SourceNodeID, job.DestinationNodeID)} {
		if id == 0 {
			continue
		}
		var node model.Node
		if err := locked(tx).Select("id", "guid", "enable", "inbound_sync_mode", "inbound_tags").Take(&node, id).Error; err != nil {
			return err
		}
		expected := job.SourceNodeGUID
		if id == job.DestinationNodeID {
			expected = job.DestinationNodeGUID
			destination = node
		}
		if expected == "" || node.Guid != expected || !node.Enable {
			return ErrIdentityMismatch
		}
	}
	var nodeID *int
	if destination.Id != 0 {
		nodeID = &destination.Id
		tag := destination.TagThere(inbound.Tag)
		if destination.InboundSyncMode == "selected" && !slices.Contains(destination.InboundTags, tag) {
			destination.InboundTags = append(destination.InboundTags, tag)
			if err := tx.Model(&destination).Select("InboundTags").Updates(&destination).Error; err != nil {
				return err
			}
		}
	}
	owner := map[string]any{
		"node_id": nodeID, "origin_node_guid": destination.Guid,
		"node_counter_up": 0, "node_counter_down": 0, "node_counter_epoch": 1,
	}
	if nodeID == nil {
		owner["traffic_reset_zone"] = ""
	}
	if err := tx.Model(&inbound).Updates(owner).Error; err != nil {
		return err
	}
	// Ownership changed; drop old-node delivery evidence via explicit SQL (field is read-only).
	if err := tx.Exec("UPDATE inbounds SET node_delivered_fp = '' WHERE id = ?", inbound.Id).Error; err != nil {
		return err
	}
	if err := database.ForgetNodeInboundTx(tx, inbound.Id); err != nil {
		return err
	}
	return database.RecordInboundMoveReplicaChangeTx(tx, job.InboundID, job.SourceNodeID, job.DestinationNodeID)
}

func inboundNodeID(id *int) int {
	if id == nil {
		return 0
	}
	return *id
}
