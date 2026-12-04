package service

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type ClientNodeApplyOutcome struct {
	NodeID int    `json:"nodeId" example:"7"`
	Status string `json:"status" enum:"applied,pending,failed" example:"pending"`
	Reason string `json:"reason,omitempty" example:"timeout"`
}

type ClientNodeApplyResponse struct {
	DeleteOutcome       string                   `json:"deleteOutcome,omitempty" enum:"applied,verified_absent,pending"`
	DeletePendingReason string                   `json:"deletePendingReason,omitempty" enum:"desired_record_present,child_delete_pending,legacy_membership,runtime_remnant,verification_unavailable"`
	NodePending         bool                     `json:"nodePending,omitempty" example:"true"`
	NodeResults         []ClientNodeApplyOutcome `json:"nodeResults,omitempty"`
}

type clientNodeApplyReport struct {
	mu      sync.Mutex
	byNode  map[int]ClientNodeApplyOutcome
	pending bool
}

var errClientNodePushBusy = errors.New("node client apply capacity reached")

// TrackNodeApplies gives one request its own outcome collection.
func (s ClientService) TrackNodeApplies() ClientService {
	s.nodeApplies = &clientNodeApplyReport{
		byNode: make(map[int]ClientNodeApplyOutcome),
	}
	return s
}

func (s *ClientService) NodeApplyResponse() *ClientNodeApplyResponse {
	report := s.nodeApplies
	if report == nil {
		return nil
	}
	report.mu.Lock()
	defer report.mu.Unlock()
	if len(report.byNode) == 0 {
		return nil
	}
	result := &ClientNodeApplyResponse{NodePending: report.pending, NodeResults: make([]ClientNodeApplyOutcome, 0, len(report.byNode))}
	for _, outcome := range report.byNode {
		result.NodeResults = append(result.NodeResults, outcome)
	}
	sort.Slice(result.NodeResults, func(i, j int) bool {
		return result.NodeResults[i].NodeID < result.NodeResults[j].NodeID
	})
	return result
}

func (s *ClientService) recordClientNodeFailure(id *int, err *error) {
	if id != nil && *err != nil && !errors.Is(*err, ErrClientNotInInbound) {
		s.recordClientNodeApply(*id, "failed", "local_save_failed")
	}
}

func (s *ClientService) recordClientNodePush(id int, attempted bool, result runtime.ClientApplyResult, err error) {
	status, reason := "pending", "deferred"
	switch {
	case !attempted:
	case err == nil && result.DownstreamPending:
		reason = "downstream_pending"
	case err == nil:
		status, reason = "applied", ""
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.Is(err, errClientNodePushBusy):
		reason = "busy"
	default:
		reason = "push_failed"
	}
	s.recordClientNodeApply(id, status, reason)
}

func (s *ClientService) recordClientNodeApply(id int, status, reason string) {
	report := s.nodeApplies
	if report == nil {
		return
	}
	report.mu.Lock()
	defer report.mu.Unlock()
	report.pending = report.pending || status == "pending"
	prev := report.byNode[id]
	// Keep the most severe result when several inbounds share the same node.
	if prev.Status == "failed" || prev.Status == "pending" && status == "applied" {
		return
	}
	if prev.Status == status && prev.Reason != "deferred" && (reason == "deferred" || prev.Reason <= reason) {
		return
	}
	report.byNode[id] = ClientNodeApplyOutcome{NodeID: id, Status: status, Reason: reason}
}

func (s *ClientService) recordClientNodeDeferred(id *int) {
	if id != nil {
		s.recordClientNodePush(*id, false, runtime.ClientApplyResult{}, nil)
	}
}
