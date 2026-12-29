package model

// NodeInboundBase digests what a node was last known to hold of an inbound. Whatever still matches it was not
// changed on this panel since, so another master's version of it on the node is the newer one.
type NodeInboundBase struct {
	InboundId int `gorm:"primaryKey;autoIncrement:false"`
	NodeId    int `gorm:"not null"`
	// Source digests the report the row was made from; empty after a push, until the node reports again.
	Source  string            `gorm:"not null;default:''"`
	Fields  map[string]string `gorm:"serializer:json;type:text;not null"`
	Clients map[string]string `gorm:"serializer:json;type:text;not null"`
	// OwnParts digests what this panel itself had then, without what it changes on its own: "" is the inbound, the
	// rest its clients. Fields and Clients are what the node has, which may differ from it for good.
	OwnParts map[string]string `gorm:"serializer:json;type:text"`
}

func (NodeInboundBase) TableName() string { return "node_inbound_bases" }
