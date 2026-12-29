package model

// NodeClientSwitch is what this panel knows of the last time the admin of a node switched a client on or off there.
// Both times are the node's stamps, never compared with a clock here.
type NodeClientSwitch struct {
	NodeId int    `gorm:"primaryKey;autoIncrement:false"`
	Email  string `gorm:"primaryKey"`
	// ToldAt is the switch the node last reported, KnownAt the last one taken over or overruled here. While they
	// differ the client stays off there, as the node takes no push that does not know of its switch.
	ToldAt  int64 `gorm:"not null;default:0"`
	KnownAt int64 `gorm:"not null;default:0"`
	// OffHere is a client that is off on this panel only because it was switched off there.
	OffHere bool `gorm:"not null;default:false"`
}

func (NodeClientSwitch) TableName() string { return "node_client_switches" }
