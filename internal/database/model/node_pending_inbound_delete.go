package model

// NodePendingInboundDelete is an inbound this panel deleted and its node may still hold.
type NodePendingInboundDelete struct {
	Id     int64 `gorm:"primaryKey;autoIncrement"`
	NodeId int   `gorm:"not null;uniqueIndex:idx_node_pending_inbound_delete,priority:1"`
	// RemoteId is the node's id of the copy, 0 when the node never told it.
	RemoteId int `gorm:"not null;default:0;uniqueIndex:idx_node_pending_inbound_delete,priority:2"`
	// RemoteTag is what the node itself last called the copy.
	RemoteTag string `gorm:"not null;default:''"`
	// IdHolds is that of the NodeInboundLink the inbound had.
	IdHolds bool `gorm:"not null;default:false"`
	// Tag is empty on the one row that stands for deletions made before they were recorded.
	Tag      string   `gorm:"not null;default:'';uniqueIndex:idx_node_pending_inbound_delete,priority:3"`
	Port     int      `gorm:"not null;default:0"`
	Protocol Protocol `gorm:"not null;default:''"`
	Listen   string   `gorm:"not null;default:''"`
	// Identity tells the copy from an inbound of the node's own: digests of its clients' credentials and config.
	Identity string `gorm:"not null;default:''"`
	// Origin is the panelGuid of the server the inbound ran on, empty when the node never told it.
	Origin string `gorm:"not null;default:''"`
	// SettledAt keeps a finished deletion for a node that goes back to a backup from before it.
	SettledAt int64 `gorm:"not null;default:0"`
}

func (NodePendingInboundDelete) TableName() string { return "node_pending_inbound_deletes" }
