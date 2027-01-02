package database

import (
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

// ForgetNodeInboundTx drops what is kept about an inbound's copy on its node, for one that is deleted
// or handed to another node.
func ForgetNodeInboundTx(tx *gorm.DB, inboundID int) error {
	for _, kept := range []any{&model.NodeInboundLink{}, &model.NodePendingInboundReset{}} {
		if err := tx.Where("inbound_id = ?", inboundID).Delete(kept).Error; err != nil {
			return err
		}
	}
	return tx.Where("child_id = ? OR master_id = ?", inboundID, inboundID).Delete(&model.NodeInboundFallbackParent{}).Error
}
