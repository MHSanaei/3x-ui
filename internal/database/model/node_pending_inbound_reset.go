package model

// NodePendingInboundReset is an inbound traffic reset the hosting node has not confirmed; until it
// lands the node still counts the old usage, so the merge leaves the panel's counters alone.
type NodePendingInboundReset struct {
	InboundId int `gorm:"primaryKey;autoIncrement:false"`
	NodeId    int `gorm:"not null;index"`
	// QueuedAt (ns) tells a delivery apart from a reset re-queued while it ran.
	QueuedAt int64 `gorm:"not null"`
	// OnSchedule, Missed and the node's counters at that time mean what they do on NodePendingReset.
	OnSchedule bool  `gorm:"not null;default:false"`
	Missed     bool  `gorm:"not null;default:false"`
	NodeUp     int64 `gorm:"not null;default:0"`
	NodeDown   int64 `gorm:"not null;default:0"`
}

func (NodePendingInboundReset) TableName() string { return "node_pending_inbound_resets" }
