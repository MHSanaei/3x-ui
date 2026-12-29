package model

// NodeInboundLink pairs an inbound of this panel with its copy on the node: a tag or a port can change
// on either side, and only the id the node gave the copy still says which inbound it is.
type NodeInboundLink struct {
	InboundId int `gorm:"primaryKey;autoIncrement:false"`
	NodeId    int `gorm:"not null;index"`
	// RemoteId is 0 while the node has not told it. RemoteTag is what the node itself calls the copy.
	RemoteId  int    `gorm:"not null"`
	RemoteTag string `gorm:"not null;default:''"`
	// IdHolds is that RemoteId names the copy whatever else changed about it: the node tells when its data went
	// back to a backup, which gives ids out again and takes this back.
	IdHolds bool `gorm:"not null;default:false"`
	// Tag is the panel's tag the copy last took. An inbound that has another tag now is still to be renamed there.
	Tag string `gorm:"not null;default:''"`
}

func (NodeInboundLink) TableName() string { return "node_inbound_links" }
