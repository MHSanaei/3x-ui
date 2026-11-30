package service

import (
	"context"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

type trafficLocalApplyAction uint8

const (
	trafficAddUser trafficLocalApplyAction = iota + 1
	trafficRemoveUser
	trafficDisableInbound
)

type trafficLocalApplyPlan struct {
	action  trafficLocalApplyAction
	inbound model.Inbound
	client  map[string]any
	email   string
}

type trafficMutationBatch struct {
	localPlans  []trafficLocalApplyPlan
	remotePlans []trafficInboundUpdatePlan
	nodeIDs     map[int]struct{}
	// renewedEmails get their MTProto sidecar quota zeroed once the tick commits.
	renewedEmails []string
}

type trafficInboundUpdatePlan struct{ oldInbound, newInbound model.Inbound }

func newTrafficMutationBatch() *trafficMutationBatch {
	return &trafficMutationBatch{nodeIDs: make(map[int]struct{})}
}

func (b *trafficMutationBatch) addNode(nodeID int) {
	if nodeID > 0 {
		b.nodeIDs[nodeID] = struct{}{}
	}
}

func (b *trafficMutationBatch) markNodesTx(tx *gorm.DB) error {
	if b == nil {
		return nil
	}
	nodeSvc := NodeService{}
	for nodeID := range b.nodeIDs {
		if err := nodeSvc.MarkNodeDirtyTx(tx, nodeID); err != nil {
			return err
		}
	}
	return nil
}

// Reserve on the writer after maintenance commits so a newer client edit cannot pass it.
func reserveTrafficRemoteTurns(plans []trafficInboundUpdatePlan) map[int]*nodeConfigTurn {
	if len(plans) == 0 {
		return nil
	}
	turns := make(map[int]*nodeConfigTurn)
	for i := range plans {
		if id := plans[i].newInbound.NodeID; id != nil {
			if _, seen := turns[*id]; !seen {
				turns[*id] = reserveNodeConfigTurn(*id, nodeClientDelta)
			}
		}
	}
	return turns
}

// The wait and pushes share one budget per node. Dirty state covers a skipped push.
func (s *InboundService) applyTrafficRemotePlans(plans []trafficInboundUpdatePlan, turns map[int]*nodeConfigTurn) bool {
	byNode := make(map[int][]int)
	var nodeIDs []int
	for i := range plans {
		id := plans[i].newInbound.NodeID
		if id == nil || turns[*id] == nil {
			continue
		}
		nodeID := *id
		if _, seen := byNode[nodeID]; !seen {
			nodeIDs = append(nodeIDs, nodeID)
		}
		byNode[nodeID] = append(byNode[nodeID], i)
	}
	failed, panics := fanoutInboundResults(nodeIDs, nodeFanoutConcurrency, func(n int) bool {
		turn := turns[nodeIDs[n]]
		defer turn.release()
		ctx, cancel := nodePushContext()
		defer cancel()
		select {
		case <-turn.ready:
		case <-ctx.Done():
			return false
		}
		indexes := byNode[nodeIDs[n]]
		nodeFailed, nodePanics := fanoutInboundResults(indexes, inboundFanoutConcurrency, func(k int) bool {
			plan := &plans[indexes[k]]
			rt, push, _, err := s.nodePushPlan(&plan.newInbound)
			if err == nil && push {
				err = rt.UpdateInbound(ctx, &plan.oldInbound, &plan.newInbound)
				if remote, ok := rt.(*runtime.Remote); ok && err != nil {
					remote.ForgetPushedInbound(plan.newInbound.Tag)
				}
			}
			if err != nil {
				logger.Debug("traffic post-commit remote apply failed:", err)
			}
			return err != nil
		})
		return slices.Contains(nodeFailed, true) || slices.ContainsFunc(nodePanics, func(p error) bool { return p != nil })
	})
	needRestart := false
	for i := range failed {
		needRestart = needRestart || failed[i] || panics[i] != nil
	}
	return needRestart
}

func (s *InboundService) applyTrafficMutationBatch(b *trafficMutationBatch) bool {
	if b == nil || len(b.localPlans) == 0 {
		return false
	}
	needRestart := false
	process := currentXrayProcess()
	var original *xray.Config
	if process != nil {
		original = process.GetConfig()
	}
	var removed map[string]map[string]struct{}
	for i := range b.localPlans {
		plan := &b.localPlans[i]
		if plan.inbound.Protocol == model.MTProto {
			s.applyLocalMtproto(plan.inbound.Id)
			continue
		}
		if plan.inbound.Protocol == model.AmneziaWG {
			s.applyLocalAmneziaWG(plan.inbound.Id)
			continue
		}
		if plan.inbound.Protocol == model.TUIC {
			s.applyLocalTuic(plan.inbound.Id)
			continue
		}
		rt, err := s.runtimeFor(&plan.inbound)
		if err == nil {
			switch plan.action {
			case trafficAddUser:
				err = rt.AddUser(context.Background(), &plan.inbound, plan.client)
			case trafficRemoveUser:
				err = rt.RemoveUser(context.Background(), &plan.inbound, plan.email)
				if err != nil && strings.Contains(err.Error(), "not found") {
					err = nil
				}
				if err == nil && original != nil && removalLeavesXraySessions(&plan.inbound) {
					if removed == nil {
						removed = make(map[string]map[string]struct{})
					}
					if removed[plan.inbound.Tag] == nil {
						removed[plan.inbound.Tag] = make(map[string]struct{})
					}
					removed[plan.inbound.Tag][plan.email] = struct{}{}
				}
			case trafficDisableInbound:
				err = rt.DelInbound(context.Background(), &plan.inbound)
				if xray.IsMissingHandlerErr(err) {
					err = nil
				}
			}
		}
		if err != nil {
			logger.Debug("traffic post-commit runtime apply failed:", err)
			needRestart = true
		}
	}
	if len(removed) > 0 {
		// A restart or reconcile may have replaced the snapshot while an API
		// call was running. Only amend the snapshot we applied against.
		lock.Lock()
		if process == currentXrayProcess() && process.IsRunning() &&
			process.GetConfig() == original && process.DropInboundUsers(removed) {
			persistHotConfig(process)
		}
		lock.Unlock()
	}
	return needRestart
}
