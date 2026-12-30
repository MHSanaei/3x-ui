package model

// NodePendingClientDelete tracks a permanent delete that the node has not confirmed.
type NodePendingClientDelete struct {
	NodeId        int    `gorm:"primaryKey;autoIncrement:false;index:idx_node_delete_order,priority:1"`
	Email         string `gorm:"primaryKey;index:idx_node_delete_order,priority:3"`
	ClientId      int    `gorm:"not null"`
	Generation    string `gorm:"not null"`
	LastAttemptAt int64  `gorm:"not null;index:idx_node_delete_order,priority:2"`
	QueuedAt      int64  `gorm:"not null;default:0"`
	Identity      string `gorm:"not null;default:''"`
	// Space-separated identities the client carried in the rows of this node's inbounds,
	// tried after Identity: the record keeps the earliest stamp of every node.
	NodeIdentities string `gorm:"not null;default:''"`
	RemoteRecord   *int   `gorm:"default:null"`
	RemoteVersion  string `gorm:"not null;default:''"`
	RecoveryState  string `gorm:"not null;default:''"`
}
