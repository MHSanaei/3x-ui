package model

const (
	ClientReplicaProvenanceUnknown      = ""
	ClientReplicaProvenanceMaster       = "master_replica"
	ClientReplicaProvenanceLocal        = "local"
	ClientReplicaProvenanceImport       = "import"
	ClientReplicaProvenanceLocalClaimed = "local_claimed"
	ClientReplicaProvenanceShared       = "shared"
)

const (
	NodeClientReplicaStateActive   = "active"
	NodeClientReplicaStateDetached = "detached"
)

// NodeClientReplica tracks a master-managed client replica assigned to a peer node
// so detaching the last desired link preserves the former-peer association and
// original portable identity until explicit master deletion.
type NodeClientReplica struct {
	NodeId        int    `gorm:"primaryKey;autoIncrement:false;index:idx_node_client_replica_node_state,priority:1;index:idx_node_client_replica_node_email,priority:1"`
	ClientId      int    `gorm:"primaryKey;autoIncrement:false;index:idx_node_client_replica_client"`
	Email         string `gorm:"not null;default:'';index:idx_node_client_replica_node_email,priority:2"`
	Identity      string `gorm:"not null;default:''"`
	NodeGuid      string `gorm:"not null;default:''"`
	NodeCreatedAt int64  `gorm:"not null;default:0"`
	State         string `gorm:"not null;default:'active';index:idx_node_client_replica_node_state,priority:2"`
	Dispatched    bool   `gorm:"not null;default:false"`
	Confirmed     bool   `gorm:"not null;default:false"`
	UpdatedAt     int64  `gorm:"not null;default:0"`
}

func (NodeClientReplica) TableName() string { return "node_client_replicas" }

// NodePendingReplicaRetirement tracks a scoped conditional replica retirement queued
// on explicit final master deletion for a former peer. Unlike NodePendingClientDelete,
// it runs after detach/reconcile convergence and never blocks config reconciliation.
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
