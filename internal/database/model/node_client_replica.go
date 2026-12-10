package model

const (
	ClientReplicaProvenanceUnknown      = ""
	ClientReplicaProvenanceMaster       = "master_replica"
	ClientReplicaProvenanceLocal        = "local"
	ClientReplicaProvenanceImport       = "import"
	ClientReplicaProvenanceLocalClaimed = "local_claimed"
	ClientReplicaProvenanceShared       = "shared"
)

// NodeClientReplica stores a frozen former-peer association after a client loses
// its last desired link on a peer; active memberships derive from client_inbounds.
type NodeClientReplica struct {
	NodeId        int    `gorm:"primaryKey;autoIncrement:false;index:idx_node_client_replica_node_email,priority:1"`
	ClientId      int    `gorm:"primaryKey;autoIncrement:false;index:idx_node_client_replica_client"`
	Email         string `gorm:"not null;default:'';index:idx_node_client_replica_node_email,priority:2"`
	Identity      string `gorm:"not null;default:''"`
	NodeGuid      string `gorm:"not null;default:''"`
	NodeCreatedAt int64  `gorm:"not null;default:0"`
	UpdatedAt     int64  `gorm:"not null;default:0"`
}

func (NodeClientReplica) TableName() string { return "node_client_replicas" }

// NodePendingReplicaRetirement tracks scoped conditional replica cleanup queued
// on final master delete; it runs after convergence without blocking config sync.
type NodePendingReplicaRetirement struct {
	NodeId        int    `gorm:"primaryKey;autoIncrement:false;index:idx_node_replica_retire_due,priority:1;index:idx_node_replica_retire_state_node,priority:2"`
	Email         string `gorm:"primaryKey;index:idx_node_replica_retire_due,priority:4;index:idx_node_replica_retire_email"`
	ClientId      int    `gorm:"not null;default:0"`
	Generation    string `gorm:"not null"`
	Identity      string `gorm:"not null;default:''"`
	MasterGuid    string `gorm:"not null;default:''"`
	NodeGuid      string `gorm:"not null;default:''"`
	NodeCreatedAt int64  `gorm:"not null;default:0"`
	LastAttemptAt int64  `gorm:"not null;default:0;index:idx_node_replica_retire_due,priority:3"`
	QueuedAt      int64  `gorm:"not null;default:0"`
	RecoveryState string `gorm:"not null;default:'';index:idx_node_replica_retire_due,priority:2;index:idx_node_replica_retire_state_node,priority:1"`
}

func (NodePendingReplicaRetirement) TableName() string { return "node_pending_replica_retirements" }
