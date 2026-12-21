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

const (
	nodeRoutingSyncConcurrency = 4
	// The node may run its core's config test, which loads the geo files.
	nodeRoutingSyncTimeout = 45 * time.Second
	// A refused or undelivered policy is tried again this often; an edit retries at once.
	nodeRoutingRetryInterval = time.Minute
	// A node in sync is asked again this often, which repairs one that lost its rules.
	nodeRoutingVerifyInterval = 5 * time.Minute
)

type nodeRoutingState struct {
	busy          bool
	cancel        context.CancelFunc
	node          *model.Node
	attempted     bool
	attemptedAt   time.Time
	attemptedHash string
}

// dispatchRouting delivers the shared routing rules to the nodes that must hold them
// and removes them from the nodes that still hold them after being deselected.
func (j *NodeTrafficSyncJob) dispatchRouting(mgr *runtime.Manager, nodes []*model.Node, now time.Time) {
	var (
		loaded     bool
		rules      []map[string]any
		hash, guid string
	)
	for remaining := len(nodes); remaining > 0 && j.routingInFlight < nodeRoutingSyncConcurrency; remaining-- {
		j.nextRouting %= len(nodes)
		node := nodes[j.nextRouting]
		j.nextRouting++
		if !node.Enable || node.Status != "online" {
			continue
		}
		if !node.SharedRouting && node.RoutingHash == "" && node.RoutingError == "" {
			continue
		}
		if !loaded {
			var err error
			if rules, hash, err = j.nodeService.SharedRoutingPolicy(); err != nil {
				logger.Warning("node routing sync: read the shared rules failed:", err)
				return
			}
			if guid, err = j.settingService.GetPanelGuid(); err != nil || guid == "" {
				return
			}
			loaded = true
		}
		var wantRules []map[string]any
		wantHash := ""
		if node.SharedRouting {
			wantRules, wantHash = rules, hash
		}
		state := j.routing[node.Id]
		if state == nil {
			state = &nodeRoutingState{}
			j.routing[node.Id] = state
		}
		if state.busy {
			continue
		}
		wait := nodeRoutingRetryInterval
		if node.RoutingHash == wantHash && node.RoutingError == "" {
			wait = nodeRoutingVerifyInterval
		}
		if state.attempted && state.attemptedHash == wantHash && sameActiveNode(state.node, node) && now.Sub(state.attemptedAt) < wait {
			continue
		}
		ctx, cancel := context.WithCancel(j.ctx)
		state.busy, state.cancel, state.node = true, cancel, node
		state.attempted, state.attemptedAt, state.attemptedHash = true, now, wantHash
		j.routingInFlight++
		j.startWorker("node-routing-sync:"+node.Name, func() {
			defer func() {
				cancel()
				j.dispatch.Lock()
				state.busy, state.cancel = false, nil
				j.routingInFlight--
				j.dispatch.Unlock()
			}()
			if end, allowed := service.BeginDatabaseWork(); allowed {
				defer end()
				j.syncRouting(ctx, mgr, node, guid, wantRules)
			}
		})
	}
}

func (j *NodeTrafficSyncJob) syncRouting(ctx context.Context, mgr *runtime.Manager, node *model.Node, masterGuid string, rules []map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, nodeRoutingSyncTimeout)
	defer cancel()
	remote, err := service.ScheduledRemote(ctx, mgr, node)
	if err != nil {
		return
	}
	if err := j.nodeService.DeliverSharedRouting(ctx, remote, node, masterGuid, rules); err != nil && !errors.Is(err, context.Canceled) {
		logger.Debugf("node routing sync: node_id=%d: %v", node.Id, err)
	}
}
