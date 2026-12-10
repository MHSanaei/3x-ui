package inboundmove

import (
	"context"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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
		if destination.InboundSyncMode == "selected" && !slices.Contains(destination.InboundTags, inbound.Tag) {
			destination.InboundTags = append(destination.InboundTags, inbound.Tag)
			if err := tx.Model(&destination).Select("InboundTags").Updates(&destination).Error; err != nil {
				return err
			}
		}
	}
	if err := tx.Model(&inbound).Updates(map[string]any{"node_id": nodeID, "origin_node_guid": destination.Guid}).Error; err != nil {
		return err
	}
	return updateMoveReplicaOwnershipTx(tx, job, destination)
}

func updateMoveReplicaOwnershipTx(tx *gorm.DB, job *model.InboundMoveJob, destination model.Node) error {
	if job.SourceNodeID == 0 && job.DestinationNodeID == 0 {
		return nil
	}
	var clientIDs []int
	if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", job.InboundID).Pluck("client_id", &clientIDs).Error; err != nil || len(clientIDs) == 0 {
		return err
	}
	now := time.Now().UnixMilli()
	const chunkSize = 400
	if job.SourceNodeID > 0 {
		alive := make(map[int]struct{})
		for start := 0; start < len(clientIDs); start += chunkSize {
			batch := clientIDs[start:min(start+chunkSize, len(clientIDs))]
			var stillLinked []int
			if err := tx.Table("client_inbounds").
				Distinct("client_inbounds.client_id").
				Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
				Where("client_inbounds.client_id IN ? AND inbounds.node_id = ?", batch, job.SourceNodeID).
				Pluck("client_inbounds.client_id", &stillLinked).Error; err != nil {
				return err
			}
			for _, id := range stillLinked {
				alive[id] = struct{}{}
			}
		}
		var lost []int
		for _, id := range clientIDs {
			if _, ok := alive[id]; !ok {
				lost = append(lost, id)
			}
		}
		for start := 0; start < len(lost); start += chunkSize {
			batch := lost[start:min(start+chunkSize, len(lost))]
			if err := tx.Where("node_id = ? AND client_id IN ? AND dispatched = ? AND confirmed = ?",
				job.SourceNodeID, batch, false, false).
				Delete(&model.NodeClientReplica{}).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.NodeClientReplica{}).
				Where("node_id = ? AND client_id IN ? AND (dispatched = ? OR confirmed = ?)",
					job.SourceNodeID, batch, true, true).
				Updates(map[string]any{"state": model.NodeClientReplicaStateDetached, "updated_at": now}).Error; err != nil {
				return err
			}
		}
	}
	if job.DestinationNodeID > 0 {
		var records []model.ClientRecord
		for start := 0; start < len(clientIDs); start += chunkSize {
			batch := clientIDs[start:min(start+chunkSize, len(clientIDs))]
			var rows []model.ClientRecord
			if err := tx.Select("id", "email", "created_at", "sub_id").Where("id IN ?", batch).Find(&rows).Error; err != nil {
				return err
			}
			records = append(records, rows...)
		}
		var destMeta model.Node
		if err := tx.Select("id", "guid", "created_at").Where("id = ?", job.DestinationNodeID).Take(&destMeta).Error; err != nil {
			return err
		}
		upserts := make([]model.NodeClientReplica, 0, len(records))
		emails := make([]string, 0, len(records))
		for _, rec := range records {
			if rec.Email == "" {
				continue
			}
			emails = append(emails, rec.Email)
			upserts = append(upserts, model.NodeClientReplica{
				NodeId:        job.DestinationNodeID,
				ClientId:      rec.Id,
				Email:         rec.Email,
				Identity:      rec.ClientDeleteIdentity(),
				NodeGuid:      destination.Guid,
				NodeCreatedAt: destMeta.CreatedAt,
				State:         model.NodeClientReplicaStateActive,
				Dispatched:    true,
				Confirmed:     true,
				UpdatedAt:     now,
			})
		}
		for start := 0; start < len(emails); start += chunkSize {
			batch := emails[start:min(start+chunkSize, len(emails))]
			if err := tx.Where("node_id = ? AND email IN ?", job.DestinationNodeID, batch).
				Delete(&model.NodePendingReplicaRetirement{}).Error; err != nil {
				return err
			}
		}
		if len(upserts) > 0 {
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "node_id"}, {Name: "client_id"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"email", "identity", "node_guid", "node_created_at", "state", "dispatched", "confirmed", "updated_at",
				}),
			}).CreateInBatches(upserts, 200).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func inboundNodeID(id *int) int {
	if id == nil {
		return 0
	}
	return *id
}
