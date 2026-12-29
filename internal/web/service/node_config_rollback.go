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

// NoteConfigMark records how far the node's config has moved on. When it moved back, the node runs an
// older backup: the panel's config is owed to it again, and until then its state is not read as edits.
func (s *NodeService) NoteConfigMark(ctx context.Context, node *model.Node, mark model.ConfigMark) error {
	if mark.Sequence <= 0 || mark == node.ConfigMark() {
		return nil
	}
	restored := false
	err := runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		var stored model.Node
		found := tx.Select("id", "config_sequence", "config_run").
			Where("id = ? AND COALESCE(guid, '') = ?", node.Id, node.Guid).Limit(1).Find(&stored)
		if found.Error != nil || found.RowsAffected == 0 {
			return found.Error
		}
		seen := stored.ConfigMark()
		restored = mark.WentBackSince(seen)
		if !restored && mark.Run == seen.Run && mark.Sequence <= seen.Sequence {
			return nil
		}
		if err := tx.Model(&stored).UpdateColumns(map[string]any{"config_sequence": mark.Sequence, "config_run": mark.Run}).Error; err != nil || !restored {
			return err
		}
		if err := tx.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE node_id = ? AND (node_delivered_fp <> '' OR origin_node_guid <> '')",
			restoredNodeFingerprint, node.Id).Error; err != nil {
			return err
		}
		for _, named := range []any{&model.NodeInboundLink{}, &model.NodePendingInboundDelete{}} {
			if err := tx.Model(named).Where("node_id = ? AND id_holds = ?", node.Id, true).Update("id_holds", false).Error; err != nil {
				return err
			}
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
