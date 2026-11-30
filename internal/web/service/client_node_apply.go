package service

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type ClientNodeApplyOutcome struct {
	NodeID int    `json:"nodeId" example:"7"`
	Status string `json:"status" enum:"applied,pending,failed" example:"pending"`
	Reason string `json:"reason,omitempty" example:"timeout"`
}

type ClientNodeApplyResponse struct {
	NodePending bool                     `json:"nodePending,omitempty" example:"true"`
	NodeResults []ClientNodeApplyOutcome `json:"nodeResults"`
}

type clientNodeApplyReport struct {
	mu        sync.Mutex
	byNode    map[int]ClientNodeApplyOutcome
	deadlines map[int]time.Time
	pending   bool
}

var liveClientNodePushes = struct {
	sync.Mutex
	counts map[int]int
}{counts: make(map[int]int)}

var errClientNodePushBusy = errors.New("node client apply capacity reached")

// TrackNodeApplies gives one request its own outcome collection and push budgets.
func (s ClientService) TrackNodeApplies() ClientService {
	s.nodeApplies = &clientNodeApplyReport{
		byNode:    make(map[int]ClientNodeApplyOutcome),
		deadlines: make(map[int]time.Time),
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

func (s *ClientService) pushNodeClientChange(id int, apply func(context.Context) (runtime.ClientApplyResult, error)) (runtime.ClientApplyResult, error) {
	liveClientNodePushes.Lock()
	if liveClientNodePushes.counts[id] >= inboundFanoutConcurrency {
		liveClientNodePushes.Unlock()
		return runtime.ClientApplyResult{}, errClientNodePushBusy
	}
	liveClientNodePushes.counts[id]++
	liveClientNodePushes.Unlock()
	defer func() {
		liveClientNodePushes.Lock()
		liveClientNodePushes.counts[id]--
		if liveClientNodePushes.counts[id] == 0 {
			delete(liveClientNodePushes.counts, id)
		}
		liveClientNodePushes.Unlock()
	}()

	started := time.Now()
	deadline := started.Add(nodeClientPushTimeout)
	if report := s.nodeApplies; report != nil {
		report.mu.Lock()
		if previous, exists := report.deadlines[id]; exists {
			deadline = previous
		} else {
			report.deadlines[id] = deadline
		}
		report.mu.Unlock()
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return runtime.ClientApplyResult{}, err
	}
	result, err := apply(ctx)
	logger.Debugf("client node apply: node_id=%d rpc_ms=%d acknowledged=%t downstream_pending=%t",
		id, time.Since(started).Milliseconds(), err == nil, result.DownstreamPending)
	return result, err
}
