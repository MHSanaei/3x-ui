package model

// NodePendingReset is a client traffic reset a hosting node has not confirmed;
// until it lands the node still counts pre-reset usage, so every sync replays it.
type NodePendingReset struct {
	Id     int    `json:"id" gorm:"primaryKey;autoIncrement"`
	NodeId int    `json:"nodeId" gorm:"uniqueIndex:idx_node_pending_reset,priority:1;not null"`
	Email  string `json:"email" gorm:"uniqueIndex:idx_node_pending_reset,priority:2;not null"`
	// QueuedAt (ns) tells a delivery apart from a reset re-queued while it ran.
	QueuedAt int64 `json:"queuedAt"`
	// AfterRenewal marks a reset owed only if the node did not renew the client by itself: the merge
	// settles that on the node's next snapshot, and nothing is sent before.
	AfterRenewal bool `json:"afterRenewal" gorm:"not null;default:false"`
	// OnSchedule marks a reset the node makes by itself too: once its first moments are over, the merge
	// settles that as well, or a late delivery would wipe what was used since.
	OnSchedule bool `json:"onSchedule" gorm:"not null;default:false"`
	// Missed marks one on schedule that is made up for: the node had its turn already, so its first moments
	// are over from the start.
	Missed bool `json:"missed" gorm:"not null;default:false"`
	// What the node had counted when the reset was queued, as the reset drops the baseline that held it.
	NodeSeen       bool  `json:"nodeSeen" gorm:"not null;default:false"`
	NodeUp         int64 `json:"nodeUp" gorm:"not null;default:0"`
	NodeDown       int64 `json:"nodeDown" gorm:"not null;default:0"`
	NodeResetCount int   `json:"nodeResetCount" gorm:"not null;default:0"`
	// NodeCounterEpoch is what NodeClientTraffic.CounterEpoch held.
	NodeCounterEpoch int64 `json:"nodeCounterEpoch" gorm:"not null;default:0"`
}
