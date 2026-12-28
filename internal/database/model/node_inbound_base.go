package model

// NodeInboundBase digests what a node was last known to hold of an inbound. Whatever still matches it was not
// changed on this panel since, so another master's version of it on the node is the newer one.
type NodeInboundBase struct {
	InboundId int `gorm:"primaryKey;autoIncrement:false"`
	NodeId    int `gorm:"not null"`
	// Source digests the report the row was made from; empty after a push, until the node reports again.
	Source string `gorm:"not null;default:''"`
	// SavedAt is in milliseconds: a client this panel edited later is its own change even with the old values.
	SavedAt int64             `gorm:"not null;default:0"`
	Fields  map[string]string `gorm:"serializer:json;type:text;not null"`
	Clients map[string]string `gorm:"serializer:json;type:text;not null"`
}

func (NodeInboundBase) TableName() string { return "node_inbound_bases" }
