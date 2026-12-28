package model

// NodeRosterRemoval is a client this panel removed from a node inbound and has not seen the node drop.
// An empty Email marks an inbound with unrecorded older removals: it is pushed unscoped once.
type NodeRosterRemoval struct {
	Id        int64  `gorm:"primaryKey;autoIncrement"`
	InboundId int    `gorm:"not null;uniqueIndex:idx_node_roster_removal,priority:1"`
	Email     string `gorm:"not null;default:'';uniqueIndex:idx_node_roster_removal,priority:2"`
	// SettledAt keeps a finished removal for a node that goes back to a backup from before it.
	SettledAt int64 `gorm:"not null;default:0"`
}

func (NodeRosterRemoval) TableName() string { return "node_roster_removals" }
