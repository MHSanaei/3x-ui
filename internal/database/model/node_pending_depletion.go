package model

// NodePendingDepletion retains a committed cutoff until the receiver verifies it.
type NodePendingDepletion struct {
	NodeID          int    `gorm:"primaryKey;autoIncrement:false;index:idx_depletion_due,priority:2"`
	Email           string `gorm:"primaryKey"`
	ClientID        int
	ClientCreatedAt int64
	Binding         string
	ReceiverGUID    string
	Generation      string
	LegacyAttemptID string `gorm:"not null;default:''"`
	LastAttemptAt   int64  `gorm:"not null;index:idx_depletion_due,priority:1"`
}
