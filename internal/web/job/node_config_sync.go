package job

import (
	"context"
	"errors"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type nodeConfigPollState struct {
	busy                     bool
	cancel                   context.CancelFunc
	node                     *model.Node
	deleteCooldownUntil      time.Time
	deleteCooldownGeneration int64
}

func sameActiveNode(sample, current *model.Node) bool {
	return current != nil && current.Status == "online" &&
		runtime.SameNodeEnrollment(sample, current) && runtime.SameNodeSnapshotScope(sample, current)
}

// UseSharedConfigFences binds this job to the process-wide per-node fences so
// request-scoped imports coordinate directly with scheduled config reconciliation.
func (j *NodeTrafficSyncJob) UseSharedConfigFences() {
	j.dispatch.Lock()
	j.sharedFences = true
	j.dispatch.Unlock()
}

// Caller holds dispatch.
func (j *NodeTrafficSyncJob) acquireConfigFence(node *model.Node) (*service.NodeConfigFence, func()) {
	if j.sharedFences {
		return service.AcquireNodeConfigFence(node)
	}
	if j.fences[node.Id] == nil {
		j.fences[node.Id] = &service.NodeConfigFence{}
	}
	return j.fences[node.Id], func() {}
}

// Caller holds dispatch.
func (j *NodeTrafficSyncJob) existingConfigFence(node *model.Node) *service.NodeConfigFence {
	if j.sharedFences {
		return service.ExistingNodeConfigFence(node)
	}
	return j.fences[node.Id]
}

func (j *NodeTrafficSyncJob) dispatchConfig(mgr *runtime.Manager, nodes []*model.Node, now time.Time) {
	for remaining := len(nodes); remaining > 0 && j.configInFlight < nodeConfigSyncConcurrency; remaining-- {
		j.nextConfig %= len(nodes)
		node := nodes[j.nextConfig]
		j.nextConfig++
		if !node.Enable || node.Status != "online" || !node.ConfigDirty {
			continue
		}
		config := j.configs[node.Id]
		if config == nil {
			config = &nodeConfigPollState{}
			j.configs[node.Id] = config
		}
		if config.busy || config.deleteCooldownGeneration == node.ConfigDirtyAt && now.Before(config.deleteCooldownUntil) && sameActiveNode(config.node, node) {
			continue
		}
		ctx, cancel := context.WithCancel(j.ctx)
		config.busy, config.cancel, config.node = true, cancel, node
		j.configInFlight++
		fence, releaseFence := j.acquireConfigFence(node)
		j.startWorker("node-config-sync:"+node.Name, func() {
			defer func() {
				releaseFence()
				cancel()
				j.dispatch.Lock()
				config.busy, config.cancel = false, nil
				j.configInFlight--
				j.dispatch.Unlock()
			}()
			if end, allowed := service.BeginDatabaseWork(); allowed {
				defer end()
				j.syncConfig(ctx, mgr, node, config, fence)
			}
		})
	}
}

func (j *NodeTrafficSyncJob) syncConfig(ctx context.Context, mgr *runtime.Manager, node *model.Node, config *nodeConfigPollState, fence *service.NodeConfigFence) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, nodeReconcileTimeout)
	defer cancel()
	cleared, dirtyAt, err := j.inboundService.ReconcileScheduledNode(ctx, mgr, node, fence)
	j.dispatch.Lock()
	config.deleteCooldownUntil = service.NodeClientDeleteRetryAt(err)
	config.deleteCooldownGeneration = dirtyAt
	j.dispatch.Unlock()
	switch {
	case cleared:
		j.structural.set()
		logger.Debugf("node configuration applied: node_id=%d generation=%d elapsed_ms=%d", node.Id, dirtyAt, time.Since(started).Milliseconds())
	case err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, service.ErrNodeReconcileSuperseded) &&
		!service.OnlyNodeReconcileCoolingDown(err):
		logger.Warningf("node configuration reconcile: node_id=%d generation=%d elapsed_ms=%d: %v", node.Id, dirtyAt, time.Since(started).Milliseconds(), err)
	}
}

const nodeReplicaRetireConcurrency = 2

type nodeReplicaRetireState struct {
	busy   bool
	cancel context.CancelFunc
	node   *model.Node
}

// dispatchReplicaRetirements runs bounded conditional cleanup on clean, observed
// peers using its own concurrency cap so it never starves config reconciliation.
func (j *NodeTrafficSyncJob) dispatchReplicaRetirements(mgr *runtime.Manager, nodes []*model.Node, now time.Time) {
	if j.retirements == nil {
		j.retirements = make(map[int]*nodeReplicaRetireState)
	}
	for remaining := len(nodes); remaining > 0 && j.retireInFlight < nodeReplicaRetireConcurrency; remaining-- {
		j.nextRetire %= len(nodes)
		node := nodes[j.nextRetire]
		j.nextRetire++
		if !node.Enable || node.Status != "online" || node.ConfigDirty {
			continue
		}
		if !service.NodeHasDueReplicaRetirements(node.Id, now) {
			continue
		}
		if cfg := j.configs[node.Id]; cfg != nil && cfg.busy {
			continue
		}
		if fence := j.existingConfigFence(node); fence != nil && !fence.IsObservedClean() {
			continue
		}
		state := j.retirements[node.Id]
		if state == nil {
			state = &nodeReplicaRetireState{}
			j.retirements[node.Id] = state
		}
		if state.busy {
			continue
		}
		ctx, cancel := context.WithCancel(j.ctx)
		state.busy, state.cancel, state.node = true, cancel, node
		j.retireInFlight++
		j.startWorker("node-replica-retire:"+node.Name, func() {
			defer func() {
				cancel()
				j.dispatch.Lock()
				state.busy, state.cancel = false, nil
				j.retireInFlight--
				j.dispatch.Unlock()
			}()
			if end, allowed := service.BeginDatabaseWork(); allowed {
				defer end()
				j.syncReplicaRetirements(ctx, mgr, node)
			}
		})
	}
}

func (j *NodeTrafficSyncJob) syncReplicaRetirements(ctx context.Context, mgr *runtime.Manager, node *model.Node) {
	ctx, cancel := context.WithTimeout(ctx, nodeReconcileTimeout)
	defer cancel()
	rt, err := service.ScheduledRemote(ctx, mgr, node)
	if err != nil {
		return
	}
	if err := j.inboundService.DeliverNodeReplicaRetirements(ctx, rt, node); err != nil && !errors.Is(err, context.Canceled) {
		logger.Debugf("node replica retirement worker: node_id=%d: %v", node.Id, err)
	}
}
