package database

import (
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const replicaBatchChunk = 400

// CaptureFormerPeerReplicasTx freezes former-peer associations in batches for
// clients that no longer hold any desired inbound link on nodeID.
func CaptureFormerPeerReplicasTx(tx *gorm.DB, nodeID int, clientIDs []int) error {
	if nodeID <= 0 || len(clientIDs) == 0 {
		return nil
	}
	clientIDs = uniqueSortedInts(clientIDs)
	stillLinked := make(map[int]struct{})
	for batch := range slices.Chunk(clientIDs, replicaBatchChunk) {
		var ids []int
		if err := tx.Table("client_inbounds").
			Distinct("client_inbounds.client_id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("client_inbounds.client_id IN ? AND inbounds.node_id = ?", batch, nodeID).
			Pluck("client_inbounds.client_id", &ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			stillLinked[id] = struct{}{}
		}
	}
	detached := make([]int, 0, len(clientIDs))
	for _, cid := range clientIDs {
		if _, alive := stillLinked[cid]; !alive {
			detached = append(detached, cid)
		}
	}
	if len(detached) == 0 {
		return nil
	}

	var node model.Node
	if err := tx.Select("id", "guid", "created_at").Where("id = ?", nodeID).Take(&node).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}

	now := time.Now().UnixMilli()
	rows := make([]model.NodeClientReplica, 0, len(detached))
	for batch := range slices.Chunk(detached, replicaBatchChunk) {
		var recs []model.ClientRecord
		if err := tx.Select("id", "email", "created_at", "sub_id").Where("id IN ?", batch).Find(&recs).Error; err != nil {
			return err
		}
		for _, rec := range recs {
			identity := rec.ClientDeleteIdentity()
			if rec.Email == "" || identity == "" {
				continue
			}
			rows = append(rows, model.NodeClientReplica{
				NodeId:        nodeID,
				ClientId:      rec.Id,
				Email:         rec.Email,
				Identity:      identity,
				NodeGuid:      node.Guid,
				NodeCreatedAt: node.CreatedAt,
				UpdatedAt:     now,
			})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// Preserve frozen evidence on duplicate capture until a new assignment clears it;
	// offline SubID edits before detach freeze current identity and fail closed remotely.
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "node_id"}, {Name: "client_id"}},
		DoNothing: true,
	}).CreateInBatches(rows, 200).Error
}

// ClearFormerPeerReplicasTx cancels detached former-peer tracking and pending
// retirements when clients become actively linked on nodeID again.
func ClearFormerPeerReplicasTx(tx *gorm.DB, nodeID int, clientIDs []int) error {
	if nodeID <= 0 || len(clientIDs) == 0 {
		return nil
	}
	clientIDs = uniqueSortedInts(clientIDs)
	for batch := range slices.Chunk(clientIDs, replicaBatchChunk) {
		if err := tx.Where("node_id = ? AND client_id IN ?", nodeID, batch).
			Delete(&model.NodeClientReplica{}).Error; err != nil {
			return err
		}
		emails := tx.Model(&model.ClientRecord{}).Select("email").Where("id IN ?", batch)
		if err := tx.Where("node_id = ? AND email IN (?)", nodeID, emails).
			Delete(&model.NodePendingReplicaRetirement{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// ClearNodeClientReplicasForFullDeleteTx drops former-peer and retirement rows
// already superseded by a permanent full client delete on nodeID.
func ClearNodeClientReplicasForFullDeleteTx(tx *gorm.DB, nodeID int, emails []string) error {
	if nodeID <= 0 || len(emails) == 0 {
		return nil
	}
	emails = uniqueSortedStrings(emails)
	for batch := range slices.Chunk(emails, replicaBatchChunk) {
		if err := tx.Where("node_id = ? AND email IN ?", nodeID, batch).
			Delete(&model.NodeClientReplica{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ? AND email IN ?", nodeID, batch).
			Delete(&model.NodePendingReplicaRetirement{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// RecordInboundMoveReplicaChangeTx updates former-peer tracking when an inbound
// cutover changes its host between sourceNodeID and destNodeID.
func RecordInboundMoveReplicaChangeTx(tx *gorm.DB, inboundID, sourceNodeID, destNodeID int) error {
	if inboundID <= 0 || (sourceNodeID <= 0 && destNodeID <= 0) {
		return nil
	}
	if err := ClearInboundRosterRemovalsTx(tx, inboundID); err != nil {
		return err
	}
	var clientIDs []int
	if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", inboundID).Pluck("client_id", &clientIDs).Error; err != nil || len(clientIDs) == 0 {
		return err
	}
	if sourceNodeID > 0 {
		if err := CaptureFormerPeerReplicasTx(tx, sourceNodeID, clientIDs); err != nil {
			return err
		}
	}
	if destNodeID > 0 {
		if err := ClearFormerPeerReplicasTx(tx, destNodeID, clientIDs); err != nil {
			return err
		}
	}
	return nil
}

func uniqueSortedInts(items []int) []int {
	if len(items) <= 1 {
		return items
	}
	out := slices.Clone(items)
	slices.Sort(out)
	return slices.Compact(out)
}

func uniqueSortedStrings(items []string) []string {
	if len(items) <= 1 {
		return items
	}
	out := slices.Clone(items)
	slices.Sort(out)
	return slices.Compact(out)
}
