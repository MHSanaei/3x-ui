package model

// NodeInboundFallbackParent records a fallback parent reported by a node so the
// master can project client links without treating the rule as master-owned (#7952).
type NodeInboundFallbackParent struct {
	ChildId  int    `gorm:"primaryKey;autoIncrement:false;column:child_id"`
	NodeId   int    `gorm:"not null;index;column:node_id"`
	MasterId int    `gorm:"not null;index;column:master_id"`
	Path     string `gorm:"not null;default:'';column:path"`
}

func (NodeInboundFallbackParent) TableName() string { return "node_inbound_fallback_parents" }
