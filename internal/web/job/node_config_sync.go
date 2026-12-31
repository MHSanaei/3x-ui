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
	busy            bool
	cancel          context.CancelFunc
	node            *model.Node
	retryAt         time.Time
	retryGeneration int64
	retryDelay      time.Duration
	failure         string
}

const (
	nodeConfigHoldRetryMin = 10 * time.Second
	nodeConfigHoldRetryMax = time.Minute
)

// deferRetry spaces the passes over what a node keeps refusing. Caller holds dispatch.
func (c *nodeConfigPollState) deferRetry(dirtyAt int64, now time.Time, err error) {
	previous := c.retryDelay
	if c.retryGeneration != dirtyAt {
		previous = 0
	}
	c.retryAt, c.retryGeneration, c.retryDelay = service.NodeClientDeleteRetryAt(err), dirtyAt, 0
	if c.retryAt.IsZero() && service.NodeConfigHeld(err) {
		c.retryDelay = min(max(2*previous, nodeConfigHoldRetryMin), nodeConfigHoldRetryMax)
		c.retryAt = now.Add(c.retryDelay)
	}
}

func sameActiveNode(sample, current *model.Node) bool {
	return current != nil && current.Status == "online" &&
		runtime.SameNodeEnrollment(sample, current) && runtime.SameNodeSnapshotScope(sample, current)
}

// Caller holds dispatch.
func (j *NodeTrafficSyncJob) configFence(id int) *service.NodeConfigFence {
	if j.fences[id] == nil {
		j.fences[id] = &service.NodeConfigFence{}
	}
	return j.fences[id]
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
		if config.busy || config.retryGeneration == node.ConfigDirtyAt && now.Before(config.retryAt) && sameActiveNode(config.node, node) {
			continue
		}
		ctx, cancel := context.WithCancel(j.ctx)
		config.busy, config.cancel, config.node = true, cancel, node
		j.configInFlight++
		fence := j.configFence(node.Id)
		j.startWorker("node-config-sync:"+node.Name, func() {
			defer func() {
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
	config.deferRetry(dirtyAt, time.Now(), err)
	repeated := err != nil && err.Error() == config.failure
	if cleared {
		config.failure = ""
	} else if err != nil && !service.OnlyNodeReconcileCoolingDown(err) {
		config.failure = err.Error()
	}
	j.dispatch.Unlock()
	switch {
	case cleared:
		j.structural.set()
		logger.Debugf("node configuration applied: node_id=%d generation=%d elapsed_ms=%d", node.Id, dirtyAt, time.Since(started).Milliseconds())
	case err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, service.ErrNodeReconcileSuperseded) &&
		!service.OnlyNodeReconcileCoolingDown(err) && !repeated:
		logger.Warningf("node configuration reconcile: node_id=%d generation=%d elapsed_ms=%d: %v", node.Id, dirtyAt, time.Since(started).Milliseconds(), err)
	}
}

const nodeCleanupConcurrency = 2

type nodeCleanupState struct {
	busy   bool
	cancel context.CancelFunc
	node   *model.Node
}

// dispatchCleanNodeCleanup runs the work a clean, observed node still owes: queued
// client deletions and replica retirements, capped apart from config reconciliation.
func (j *NodeTrafficSyncJob) dispatchCleanNodeCleanup(mgr *runtime.Manager, nodes []*model.Node, now time.Time) {
	if j.cleanups == nil {
		j.cleanups = make(map[int]*nodeCleanupState)
	}
	for remaining := len(nodes); remaining > 0 && j.cleanupInFlight < nodeCleanupConcurrency; remaining-- {
		j.nextCleanup %= len(nodes)
		node := nodes[j.nextCleanup]
		j.nextCleanup++
		if !node.Enable || node.Status != "online" || node.ConfigDirty {
			continue
		}
		deletes := service.NodeHasDueClientDeletes(node.Id, now)
		if !deletes && !service.NodeHasDueReplicaRetirements(node.Id, now) {
			continue
		}
		if cfg := j.configs[node.Id]; cfg != nil && cfg.busy {
			continue
		}
		if fence := j.fences[node.Id]; fence != nil && !fence.IsObservedClean() {
			continue
		}
		state := j.cleanups[node.Id]
		if state == nil {
			state = &nodeCleanupState{}
			j.cleanups[node.Id] = state
		}
		if state.busy {
			continue
		}
		ctx, cancel := context.WithCancel(j.ctx)
		state.busy, state.cancel, state.node = true, cancel, node
		j.cleanupInFlight++
		j.startWorker("node-cleanup:"+node.Name, func() {
			defer func() {
				cancel()
				j.dispatch.Lock()
				state.busy, state.cancel = false, nil
				j.cleanupInFlight--
				j.dispatch.Unlock()
			}()
			if end, allowed := service.BeginDatabaseWork(); allowed {
				defer end()
				j.cleanNode(ctx, mgr, node, deletes)
			}
		})
	}
}

func (j *NodeTrafficSyncJob) cleanNode(ctx context.Context, mgr *runtime.Manager, node *model.Node, deletes bool) {
	ctx, cancel := context.WithTimeout(ctx, nodeReconcileTimeout)
	defer cancel()
	rt, err := service.ScheduledRemote(ctx, mgr, node)
	if err != nil {
		return
	}
	if deletes {
		if err := j.inboundService.DeliverScheduledNodeClientDeletes(ctx, rt, node.Id); err != nil &&
			!errors.Is(err, context.Canceled) && !service.OnlyNodeClientDeleteCoolingDown(err) {
			logger.Warningf("node client delete delivery: node_id=%d: %v", node.Id, err)
		}
	}
	if err := j.inboundService.DeliverNodeReplicaRetirements(ctx, rt, node); err != nil && !errors.Is(err, context.Canceled) {
		logger.Debugf("node replica retirement worker: node_id=%d: %v", node.Id, err)
	}
}
