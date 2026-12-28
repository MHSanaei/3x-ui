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

// nodeServerKeys gives the key each node's inbounds are attributed under, by node id.
func nodeServerKeys(db *gorm.DB, panelGuid string) (map[int]string, error) {
	var nodes []*model.Node
	if err := db.Model(&model.Node{}).Select("id", "guid").Find(&nodes).Error; err != nil {
		return nil, err
	}
	ambiguous := ambiguousNodeGuids(nodes, panelGuid)
	keys := make(map[int]string, len(nodes))
	for _, n := range nodes {
		keys[n.Id] = effectiveNodeGuid(n, ambiguous)
	}
	return keys, nil
}

// nameInboundServers fills in the server of the inbounds stored without one: this panel's own, and those
// their node has not taken yet, which a panel above would hold for this panel's own.
func nameInboundServers(db *gorm.DB, panelGuid string, inbounds ...*model.Inbound) error {
	var nodeKeys map[int]string
	for _, ib := range inbounds {
		switch {
		case ib.OriginNodeGuid != "":
		case ib.NodeID == nil:
			ib.OriginNodeGuid = panelGuid
		default:
			if nodeKeys == nil {
				keys, err := nodeServerKeys(db, panelGuid)
				if err != nil {
					return err
				}
				nodeKeys = keys
			}
			ib.OriginNodeGuid = nodeKeys[*ib.NodeID]
		}
	}
	return nil
}
