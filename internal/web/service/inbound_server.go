package service

import (
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

// inboundsOnServer tells which rows share the ports of the server an inbound runs on. A new one, without
// an id yet, runs on this panel or on the node it is made for.
func inboundsOnServer(db *gorm.DB, nodeID *int, inboundID int) (func(*model.Inbound) bool, error) {
	if nodeID == nil {
		return func(row *model.Inbound) bool { return row.NodeID == nil }, nil
	}
	node := model.Node{Id: *nodeID}
	if err := db.Model(&model.Node{}).Select("guid").Where("id = ?", *nodeID).Limit(1).Scan(&node.Guid).Error; err != nil {
		return nil, err
	}
	var origin string
	if inboundID > 0 {
		if err := db.Model(&model.Inbound{}).Select("origin_node_guid").Where("id = ?", inboundID).Limit(1).Scan(&origin).Error; err != nil {
			return nil, err
		}
	}
	server := node.ServerBelow(origin)
	return func(row *model.Inbound) bool {
		return row.NodeID != nil && *row.NodeID == *nodeID && node.ServerBelow(row.OriginNodeGuid) == server
	}, nil
}
