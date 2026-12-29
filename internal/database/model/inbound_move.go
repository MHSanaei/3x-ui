package model

// InboundMoveJob records a master-panel intent. Epoch is a DB-assigned ownership generation.
// The nullable unique slot keeps the inbound reserved until a verified release.
type InboundMoveJob struct {
	Epoch                  int64                  `gorm:"column:id;primaryKey;autoIncrement"`
	OperationID            string                 `gorm:"size:36;not null;uniqueIndex"`
	InboundID              int                    `gorm:"not null"`
	ActiveInboundID        *int                   `gorm:"uniqueIndex"`
	SourceNodeID           int                    `gorm:"not null"`
	DestinationNodeID      int                    `gorm:"not null"`
	SourceNodeGUID         string                 `gorm:"size:64;not null;default:''"`
	DestinationNodeGUID    string                 `gorm:"size:64;not null;default:''"`
	InboundTag             string                 `gorm:"not null;default:''"`
	SnapshotDigest         string                 `gorm:"size:64;not null"`
	KeepDisabled           bool                   `gorm:"not null;default:false"`
	Phase                  string                 `gorm:"size:24;not null"`
	CoordinatorIncarnation string                 `gorm:"size:64;not null;default:''"`
	PendingStep            string                 `gorm:"size:32;not null;default:''"`
	StepDispatchUntil      int64                  `gorm:"not null;default:0"`
	PostRestartState       string                 `gorm:"size:24;not null;default:''"`
	SourceBinding          InboundMoveHostBinding `gorm:"embedded;embeddedPrefix:source_binding_"`
	DestinationBinding     InboundMoveHostBinding `gorm:"embedded;embeddedPrefix:destination_binding_"`
	// Set when the move was given up while the node could still hold its reservation.
	SourceReleaseOwed      bool  `gorm:"not null;default:false"`
	DestinationReleaseOwed bool  `gorm:"not null;default:false"`
	CreatedAt              int64 `gorm:"autoCreateTime:milli"`
	UpdatedAt              int64 `gorm:"autoUpdateTime:milli"`
}

type InboundMoveHostBinding struct {
	Incarnation  string `gorm:"size:64;not null;default:''"`
	Resource     string `gorm:"size:255;not null;default:''"`
	InboundID    int    `gorm:"not null;default:0"`
	ConfigDigest string `gorm:"size:64;not null;default:''"`
}

// InboundMoveCheckpoint records an acknowledged stage without storing its sensitive payload.
type InboundMoveCheckpoint struct {
	OperationID    string `gorm:"size:36;primaryKey"`
	Step           string `gorm:"size:32;primaryKey"`
	Epoch          int64  `gorm:"not null"`
	EvidenceDigest string `gorm:"size:64;not null"`
	CreatedAt      int64  `gorm:"autoCreateTime:milli"`
}

// InboundMoveParticipant is an immutable operation binding with a durable reservation.
// Clearing ActiveResource frees the slot while retaining the receipt and epoch history.
type InboundMoveParticipant struct {
	OperationID     string               `gorm:"size:36;primaryKey"`
	Role            string               `gorm:"size:16;primaryKey"`
	CoordinatorGUID string               `gorm:"size:128;not null;index:idx_move_participant_epoch,priority:1"`
	InboundID       int                  `gorm:"not null;index:idx_move_participant_epoch,priority:2"`
	LocalInboundID  int                  `gorm:"not null;default:0;index"`
	Epoch           int64                `gorm:"not null;index:idx_move_participant_epoch,priority:3"`
	Resource        string               `gorm:"size:255;not null"`
	ActiveResource  *string              `gorm:"size:255;uniqueIndex"`
	SnapshotDigest  string               `gorm:"size:64;not null"`
	KeepDisabled    bool                 `gorm:"not null;default:false"`
	SourceBatchID   string               `gorm:"size:36;not null;default:''"`
	Authority       InboundMoveAuthority `gorm:"embedded"`
	CreatedAt       int64                `gorm:"autoCreateTime:milli"`
	UpdatedAt       int64                `gorm:"autoUpdateTime:milli"`
}

type InboundMoveAuthority struct {
	CoordinatorIncarnation string `gorm:"size:64;not null;default:''"`
	ParticipantIncarnation string `gorm:"size:64;not null;default:''"`
	CredentialDigest       string `gorm:"size:64;not null;default:''"`
}

// InboundMovePeer binds authentication and runtime generations independently of individual moves.
type InboundMovePeer struct {
	CoordinatorGUID        string `gorm:"size:128;primaryKey"`
	CoordinatorIncarnation string `gorm:"size:64;not null"`
	ParticipantIncarnation string `gorm:"size:64;not null"`
	CredentialDigest       string `gorm:"size:64;not null;uniqueIndex"`
	RecoveryRequired       bool   `gorm:"not null;default:false"`
}

// InboundMoveParticipantAction retains durable intent and the digest of verified completion.
type InboundMoveParticipantAction struct {
	OperationID   string `gorm:"size:36;primaryKey"`
	Role          string `gorm:"size:16;primaryKey"`
	Step          string `gorm:"size:32;primaryKey"`
	Epoch         int64  `gorm:"not null"`
	RequestDigest string `gorm:"size:64;not null"`
	ResultDigest  string `gorm:"size:64;not null;default:''"`
	CreatedAt     int64  `gorm:"autoCreateTime:milli"`
	UpdatedAt     int64  `gorm:"autoUpdateTime:milli"`
}
