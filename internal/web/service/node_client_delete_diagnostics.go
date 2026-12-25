package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	nodePendingDeleteDefaultLimit = 50
	nodePendingDeleteMaxLimit     = 100
)

const (
	NodePendingDeleteReasonOrdinary                    = "ordinary"
	NodePendingDeleteReasonOriginalIdentityUnavailable = "original_identity_unavailable"
	NodePendingDeleteReasonReceiverIdentityMismatch    = "receiver_identity_mismatch"
	NodePendingDeleteReasonBoundPeerRequired           = "bound_peer_required"
	NodePendingDeleteReasonOther                       = "other"
)

const (
	NodePendingDeleteStageUnbound          = "unbound"
	NodePendingDeleteStageVerificationOnly = "verification_only"
	NodePendingDeleteStageBound            = "bound"
)

var (
	ErrInvalidNodeID              = errors.New("invalid node ID")
	ErrNodeNotFound               = errors.New("node not found")
	ErrInvalidPendingDeletesQuery = errors.New("invalid pagination parameters")
)

type NodePendingDeletesRequest struct {
	AfterEmail     string `json:"afterEmail,omitempty" example:"alice@example.test"`
	Limit          *int   `json:"limit,omitempty" example:"50"`
	IncludeSummary *bool  `json:"includeSummary,omitempty" example:"true"`
}

type NodePendingDeletesParams struct {
	AfterEmail     string
	Limit          int
	IncludeSummary bool
}

type NodePendingDeleteReasonCounts struct {
	Ordinary                    int64 `json:"ordinary" example:"0"`
	OriginalIdentityUnavailable int64 `json:"originalIdentityUnavailable" example:"1"`
	ReceiverIdentityMismatch    int64 `json:"receiverIdentityMismatch" example:"2"`
	BoundPeerRequired           int64 `json:"boundPeerRequired" example:"0"`
	Other                       int64 `json:"other" example:"0"`
}

type NodePendingDeletesSummary struct {
	TotalPending     int64                         `json:"totalPending" example:"3"`
	Quarantined      int64                         `json:"quarantined" example:"3"`
	CountsByReason   NodePendingDeleteReasonCounts `json:"countsByReason"`
	OldestQueuedAt   *int64                        `json:"oldestQueuedAt" example:"1700000000000"`
	NextRetryAfterAt *int64                        `json:"nextRetryAfterAt" example:"1700000300000"`
}

type NodePendingDeleteItem struct {
	Email            string `json:"email" example:"alice@example.test"`
	Reason           string `json:"reason" example:"receiver_identity_mismatch"`
	BindingStage     string `json:"bindingStage" example:"unbound"`
	QueuedAt         *int64 `json:"queuedAt" example:"1700000000000"`
	LastAttemptAt    *int64 `json:"lastAttemptAt" example:"1700000060000"`
	NextRetryAfterAt *int64 `json:"nextRetryAfterAt" example:"1700000360000"`
}

type NodePendingDeletesPage struct {
	NodeId     int                        `json:"nodeId" example:"2"`
	Items      []NodePendingDeleteItem    `json:"items"`
	NextCursor string                     `json:"nextCursor" example:"alice@example.test"`
	HasMore    bool                       `json:"hasMore" example:"false"`
	Summary    *NodePendingDeletesSummary `json:"summary,omitempty"`
}

type nodePendingDeleteRow struct {
	Email         string
	RecoveryState string
	QueuedAt      int64
	LastAttemptAt int64
	RemoteRecord  *int
}

func classifyNodePendingDeleteReason(recoveryState string) string {
	switch recoveryState {
	case "":
		return NodePendingDeleteReasonOrdinary
	case NodePendingDeleteReasonOriginalIdentityUnavailable,
		NodePendingDeleteReasonReceiverIdentityMismatch,
		NodePendingDeleteReasonBoundPeerRequired:
		return recoveryState
	default:
		return NodePendingDeleteReasonOther
	}
}

func deriveNodePendingDeleteStage(remoteRecord *int) string {
	if remoteRecord == nil {
		return NodePendingDeleteStageUnbound
	}
	if *remoteRecord == 0 {
		return NodePendingDeleteStageVerificationOnly
	}
	return NodePendingDeleteStageBound
}

func nanosToMillisPtr(ns int64) *int64 {
	if ns <= 0 {
		return nil
	}
	ms := ns / int64(time.Millisecond)
	return &ms
}

func itemNextRetryAfterAt(lastAttemptNs int64, recoveryState string) *int64 {
	if lastAttemptNs <= 0 {
		return nil
	}
	delay := nodeClientDeleteRetryDelay
	if recoveryState != "" {
		delay = nodeClientDeleteProbeDelay
	}
	return nanosToMillisPtr(lastAttemptNs + delay.Nanoseconds())
}

// GetNodePendingDeletes returns a read-only, keyset-paginated diagnostic view
// of pending client deletions for one directly enrolled node.
func (s *NodeService) GetNodePendingDeletes(ctx context.Context, nodeID int, p NodePendingDeletesParams) (*NodePendingDeletesPage, error) {
	if nodeID <= 0 {
		return nil, ErrInvalidNodeID
	}
	if p.Limit < 0 || p.Limit > nodePendingDeleteMaxLimit {
		return nil, ErrInvalidPendingDeletesQuery
	}
	if strings.ContainsRune(p.AfterEmail, 0) {
		return nil, ErrInvalidPendingDeletesQuery
	}
	limit := p.Limit
	if limit == 0 {
		limit = nodePendingDeleteDefaultLimit
	}

	page := &NodePendingDeletesPage{
		NodeId: nodeID,
		Items:  make([]NodePendingDeleteItem, 0),
	}

	db := database.GetDB().WithContext(ctx)
	err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		var exists []int
		if err := tx.Model(&model.Node{}).Select("1").Where("id = ?", nodeID).Limit(1).Find(&exists).Error; err != nil {
			return err
		}
		if len(exists) == 0 {
			return ErrNodeNotFound
		}

		// Use projected Model + Find so GORM executes the Query callback path and honors
		// ParameterizedQueries instead of Scan's Recorder SQL variable expansion.
		var rows []nodePendingDeleteRow
		q := tx.Model(&model.NodePendingClientDelete{}).
			Select("email, recovery_state, queued_at, last_attempt_at, remote_record").
			Where("node_id = ?", nodeID)
		if p.AfterEmail != "" {
			q = q.Where("email > ?", p.AfterEmail)
		}
		if err := q.Order("email ASC").Limit(limit + 1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > limit {
			page.HasMore = true
			rows = rows[:limit]
		}
		for _, r := range rows {
			var queuedAt *int64
			if r.QueuedAt > 0 {
				v := r.QueuedAt
				queuedAt = &v
			}
			page.Items = append(page.Items, NodePendingDeleteItem{
				Email:            r.Email,
				Reason:           classifyNodePendingDeleteReason(r.RecoveryState),
				BindingStage:     deriveNodePendingDeleteStage(r.RemoteRecord),
				QueuedAt:         queuedAt,
				LastAttemptAt:    nanosToMillisPtr(r.LastAttemptAt),
				NextRetryAfterAt: itemNextRetryAfterAt(r.LastAttemptAt, r.RecoveryState),
			})
			page.NextCursor = r.Email
		}

		if p.IncludeSummary {
			summary, err := queryNodePendingDeletesSummary(tx, nodeID)
			if err != nil {
				return err
			}
			page.Summary = summary
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func queryNodePendingDeletesSummary(tx *gorm.DB, nodeID int) (*NodePendingDeletesSummary, error) {
	var agg struct {
		TotalPending                int64
		Quarantined                 int64
		Ordinary                    int64
		OriginalIdentityUnavailable int64
		ReceiverIdentityMismatch    int64
		BoundPeerRequired           int64
		Other                       int64
		OldestQueuedAt              int64
		NeverAttempted              int64
		NextDueNs                   int64
	}
	err := tx.Model(&model.NodePendingClientDelete{}).
		Where("node_id = ?", nodeID).
		Select(
			"COUNT(*) AS total_pending, "+
				"COALESCE(SUM(CASE WHEN recovery_state <> '' THEN 1 ELSE 0 END), 0) AS quarantined, "+
				"COALESCE(SUM(CASE WHEN recovery_state = '' THEN 1 ELSE 0 END), 0) AS ordinary, "+
				"COALESCE(SUM(CASE WHEN recovery_state = 'original_identity_unavailable' THEN 1 ELSE 0 END), 0) AS original_identity_unavailable, "+
				"COALESCE(SUM(CASE WHEN recovery_state = 'receiver_identity_mismatch' THEN 1 ELSE 0 END), 0) AS receiver_identity_mismatch, "+
				"COALESCE(SUM(CASE WHEN recovery_state = 'bound_peer_required' THEN 1 ELSE 0 END), 0) AS bound_peer_required, "+
				"COALESCE(SUM(CASE WHEN recovery_state NOT IN ('', 'original_identity_unavailable', 'receiver_identity_mismatch', 'bound_peer_required') THEN 1 ELSE 0 END), 0) AS other, "+
				"COALESCE(MIN(CASE WHEN queued_at > 0 THEN queued_at END), 0) AS oldest_queued_at, "+
				"COALESCE(SUM(CASE WHEN last_attempt_at <= 0 THEN 1 ELSE 0 END), 0) AS never_attempted, "+
				"COALESCE(MIN(CASE WHEN last_attempt_at > 0 THEN "+nodeDeleteRetryDue+" END), 0) AS next_due_ns",
			nodeClientDeleteRetryDelay.Nanoseconds(),
			nodeClientDeleteProbeDelay.Nanoseconds(),
		).
		Find(&agg).Error
	if err != nil {
		return nil, err
	}
	summary := &NodePendingDeletesSummary{
		TotalPending: agg.TotalPending,
		Quarantined:  agg.Quarantined,
		CountsByReason: NodePendingDeleteReasonCounts{
			Ordinary:                    agg.Ordinary,
			OriginalIdentityUnavailable: agg.OriginalIdentityUnavailable,
			ReceiverIdentityMismatch:    agg.ReceiverIdentityMismatch,
			BoundPeerRequired:           agg.BoundPeerRequired,
			Other:                       agg.Other,
		},
	}
	if agg.OldestQueuedAt > 0 {
		v := agg.OldestQueuedAt
		summary.OldestQueuedAt = &v
	}
	if agg.TotalPending > 0 && agg.NeverAttempted == 0 && agg.NextDueNs > 0 {
		summary.NextRetryAfterAt = nanosToMillisPtr(agg.NextDueNs)
	}
	return summary, nil
}
