package service

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

var errDeliveredFingerprintStale = errors.New("inbound delivered baseline no longer matches owner or pre-state")

type deliveredFingerprintGuard struct {
	inboundID  int
	nodeID     int
	generation uint64

	remote *runtime.Remote
	// rosterMark is the highest removal row the delivered push carried.
	rosterMark int64
	// link is the node's copy to record with the baseline, when it differs from the one in links.
	links nodeInboundLinks
	link  *model.NodeInboundLink
}

func (g deliveredFingerprintGuard) saveLinkTx(tx *gorm.DB) error {
	if g.link == nil {
		return nil
	}
	return saveNodeInboundLinks(tx, g.nodeID, g.links, []model.NodeInboundLink{*g.link})
}

// checkNodeDeliveryPeer verifies the selected Remote without replacing it.
func checkNodeDeliveryPeer(ctx context.Context, db *gorm.DB, rt runtime.Runtime, nodeID int, generation uint64) error {
	if database.ConnectionGeneration() != generation {
		return context.Canceled
	}
	remote, ok := rt.(*runtime.Remote)
	if !ok {
		return nil
	}
	var node model.Node
	if err := db.WithContext(ctx).Select("id", "created_at", "enable", "guid", "scheme", "address", "port",
		"base_path", "api_token", "allow_private_address", "tls_verify_mode", "pinned_cert_sha256", "outbound_tag").
		Take(&node, nodeID).Error; err != nil {
		return err
	}
	decryptToken(&node)
	if !remote.MatchesDeliveryEnrollment(&node) || database.ConnectionGeneration() != generation {
		return errDeliveredFingerprintStale
	}
	return nil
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
	if database.ConnectionGeneration() != guard.generation {
		return context.Canceled
	}
	if err := inboundmove.CheckInboundFence(ctx, tx, guard.inboundID); err != nil {
		return err
	}
	if guard.remote == nil {
		return errDeliveredFingerprintStale
	}
	if tx.Name() == database.DialectPostgres {
		tx = tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"})
	}
	return checkNodeDeliveryPeer(ctx, tx, guard.remote, guard.nodeID, guard.generation)
}

// persistInboundDeliveredFingerprint records a confirmed full-push wire baseline
// under generation, move-fence, peer-identity, and owner-ID guards.
func persistInboundDeliveredFingerprint(ctx context.Context, guard deliveredFingerprintGuard, sent *model.Inbound) error {
	if guard.inboundID <= 0 || guard.nodeID <= 0 {
		return nil
	}
	fp, base := runtime.InboundWireFingerprint(sent, guard.nodeID), deliveredInboundBase(sent, guard.nodeID)
	if database.ConnectionGeneration() != guard.generation {
		return context.Canceled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		if err := checkDeliveredFingerprintOwnerTx(ctx, tx, guard); err != nil {
			return err
		}
		if err := database.AckRosterRemovalsTx(tx, guard.inboundID, guard.rosterMark); err != nil {
			return err
		}
		if err := setInboundDeliveredFingerprintTx(tx, guard.inboundID, guard.nodeID, fp); err != nil {
			return err
		}
		if err := saveInboundBaseTx(tx, base); err != nil {
			return err
		}
		return guard.saveLinkTx(tx)
	}, nil)
}

// persistInboundLink records where the node keeps an inbound that needed no push.
func persistInboundLink(ctx context.Context, guard deliveredFingerprintGuard) error {
	if guard.link == nil {
		return nil
	}
	return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		if err := checkDeliveredFingerprintOwnerTx(ctx, tx, guard); err != nil {
			return err
		}
		var present int64
		if err := tx.Model(&model.Inbound{}).Where("id = ? AND node_id = ?", guard.inboundID, guard.nodeID).Count(&present).Error; err != nil {
			return err
		}
		if present == 0 {
			return errDeliveredFingerprintStale
		}
		return guard.saveLinkTx(tx)
	}, nil)
}

// advanceInboundDeliveredFingerprint advances a durable baseline only from a proven
// matching pre-state; genuinely unknown upgraded rows stay empty until clean adoption.
func advanceInboundDeliveredFingerprint(ctx context.Context, guard deliveredFingerprintGuard, prevFP, nextFP string) error {
	if guard.inboundID <= 0 || guard.nodeID <= 0 || prevFP == "" || nextFP == "" {
		return nil
	}
	if database.ConnectionGeneration() != guard.generation {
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
