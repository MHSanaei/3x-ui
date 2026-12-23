package service

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var errDeliveredFingerprintStale = errors.New("inbound delivered baseline no longer matches owner or pre-state")

type deliveredFingerprintGuard struct {
	inboundID  int
	nodeID     int
	generation uint64
	nodeGuid   string
}

func loadNodeGuid(nodeID int) string {
	if nodeID <= 0 {
		return ""
	}
	db := database.GetDB()
	if db == nil {
		return ""
	}
	var guid string
	if err := db.Table("nodes").Select("guid").Where("id = ?", nodeID).Scan(&guid).Error; err != nil {
		return ""
	}
	return guid
}

// Explicit scoped SQL is required because model.Inbound.NodeDeliveredFp is GORM read-only.
func setInboundDeliveredFingerprintTx(tx *gorm.DB, inboundID, nodeID int, fp string) error {
	if inboundID <= 0 || nodeID <= 0 {
		return nil
	}
	res := tx.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ? AND node_id = ?", fp, inboundID, nodeID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errDeliveredFingerprintStale
	}
	return nil
}

func clearNodeDeliveredFingerprintsTx(tx *gorm.DB, nodeID int) error {
	if nodeID <= 0 {
		return nil
	}
	return tx.Exec("UPDATE inbounds SET node_delivered_fp = '' WHERE node_id = ? AND node_delivered_fp <> ''", nodeID).Error
}

func checkDeliveredFingerprintOwnerTx(ctx context.Context, tx *gorm.DB, guard deliveredFingerprintGuard) error {
	if guard.generation != 0 && database.ConnectionGeneration() != guard.generation {
		return context.Canceled
	}
	if err := inboundmove.CheckInboundFence(ctx, tx, guard.inboundID); err != nil {
		return err
	}
	var node model.Node
	if err := tx.Select("id", "guid").Where("id = ?", guard.nodeID).Take(&node).Error; err != nil {
		return err
	}
	if guard.nodeGuid != "" && node.Guid != guard.nodeGuid {
		return errDeliveredFingerprintStale
	}
	return nil
}

// persistInboundDeliveredFingerprint records a confirmed full-push wire baseline
// under generation, move-fence, peer-identity, and owner-ID guards.
func persistInboundDeliveredFingerprint(ctx context.Context, guard deliveredFingerprintGuard, fp string) error {
	if guard.inboundID <= 0 || guard.nodeID <= 0 || fp == "" {
		return nil
	}
	if guard.generation != 0 && database.ConnectionGeneration() != guard.generation {
		return context.Canceled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		if err := checkDeliveredFingerprintOwnerTx(ctx, tx, guard); err != nil {
			return err
		}
		return setInboundDeliveredFingerprintTx(tx, guard.inboundID, guard.nodeID, fp)
	}, nil)
}

// advanceInboundDeliveredFingerprint advances a durable baseline only from a proven
// matching pre-state; genuinely unknown (”) upgraded rows stay empty until clean adoption.
func advanceInboundDeliveredFingerprint(ctx context.Context, guard deliveredFingerprintGuard, prevFP, nextFP string) error {
	if guard.inboundID <= 0 || guard.nodeID <= 0 || prevFP == "" || nextFP == "" {
		return nil
	}
	if guard.generation != 0 && database.ConnectionGeneration() != guard.generation {
		return context.Canceled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		if err := checkDeliveredFingerprintOwnerTx(ctx, tx, guard); err != nil {
			return err
		}
		var stored struct {
			NodeID          *int
			NodeDeliveredFp string
		}
		if err := tx.Table("inbounds").Select("node_id, node_delivered_fp").Where("id = ?", guard.inboundID).Take(&stored).Error; err != nil {
			return err
		}
		if stored.NodeID == nil || *stored.NodeID != guard.nodeID {
			return errDeliveredFingerprintStale
		}
		if stored.NodeDeliveredFp == "" || stored.NodeDeliveredFp == nextFP {
			return nil
		}
		if stored.NodeDeliveredFp != prevFP {
			return errDeliveredFingerprintStale
		}
		res := tx.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ? AND node_id = ? AND node_delivered_fp = ?",
			nextFP, guard.inboundID, guard.nodeID, prevFP)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errDeliveredFingerprintStale
		}
		return nil
	}, nil)
}
