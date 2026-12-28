package service

import (
	"context"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
)

// restoredNodeFingerprint matches no payload, so every inbound a restored node may have lost is sent again.
const restoredNodeFingerprint = "restored"

// NoteConfigSequence records how far the node's config has moved on. When it moved back, the node runs
// an older backup: the panel's config is owed to it again, and until then its state is not read as edits.
func (s *NodeService) NoteConfigSequence(ctx context.Context, node *model.Node, sequence int64) error {
	if sequence <= 0 || sequence == node.ConfigSequence {
		return nil
	}
	restored := false
	err := runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		store := func(where string) (bool, error) {
			res := tx.Model(&model.Node{}).Where("id = ? AND COALESCE(guid, '') = ?", node.Id, node.Guid).
				Where(where, sequence).UpdateColumn("config_sequence", sequence)
			return res.RowsAffected > 0, res.Error
		}
		if _, err := store("config_sequence < ?"); err != nil {
			return err
		}
		var err error
		if restored, err = store("config_sequence > ?"); err != nil || !restored {
			return err
		}
		if err := tx.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE node_id = ? AND (node_delivered_fp <> '' OR origin_node_guid <> '')",
			restoredNodeFingerprint, node.Id).Error; err != nil {
			return err
		}
		if err := reopenNodeInboundDeletesTx(tx, node.Id); err != nil {
			return err
		}
		if err := database.ReopenRosterRemovalsTx(tx, node.Id); err != nil {
			return err
		}
		return s.MarkNodeDirtyTx(tx, node.Id)
	}, func() {
		if mgr := runtime.GetManager(); restored && mgr != nil {
			mgr.InvalidateNode(node.Id)
		}
	})
	if err == nil && restored {
		logger.Warningf("node %s went back to an older state of its database; sending its configuration again", node.Name)
	}
	return err
}
