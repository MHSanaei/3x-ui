package service

import (
	"context"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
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
func reserveTrafficRemoteTurns(plans []trafficInboundUpdatePlan) []*nodeConfigTurn {
	if len(plans) == 0 {
		return nil
	}
	turns := make([]*nodeConfigTurn, len(plans))
	for i := range plans {
		ib := &plans[i].newInbound
		if ib.NodeID != nil {
			turns[i] = reserveNodeConfigTurn(*ib.NodeID, ib.Id, nodeClientDelta)
		}
	}
	return turns
}

// The wait and pushes share one budget per node. Dirty state covers a skipped push.
func (s *InboundService) applyTrafficRemotePlans(plans []trafficInboundUpdatePlan, turns []*nodeConfigTurn) bool {
	byNode := make(map[int][]int)
	var nodeIDs []int
	for i := range plans {
		id := plans[i].newInbound.NodeID
		if id == nil || turns[i] == nil {
			continue
		}
		nodeID := *id
		if _, seen := byNode[nodeID]; !seen {
			nodeIDs = append(nodeIDs, nodeID)
		}
		byNode[nodeID] = append(byNode[nodeID], i)
	}
	failed, panics := fanoutInboundResults(nodeIDs, nodeFanoutConcurrency, func(n int) bool {
		ctx, cancel := nodePushContext()
		defer cancel()
		indexes := byNode[nodeIDs[n]]
		nodeFailed, nodePanics := fanoutInboundResults(indexes, inboundFanoutConcurrency, func(k int) bool {
			index := indexes[k]
			turn := turns[index]
			defer turn.release()
			if !turn.wait(ctx) {
				return false
			}
			plan := &plans[index]
			dbGen := database.ConnectionGeneration()
			rt, push, _, err := s.nodePushPlan(&plan.newInbound)
			if err == nil && push {
				err = rt.UpdateInbound(ctx, &plan.oldInbound, &plan.newInbound)
				if err == nil && plan.newInbound.NodeID != nil {
					rearmDeferredInboundDepletion(ctx, *plan.newInbound.NodeID, plan.newInbound.Id, dbGen)
				}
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
	// Renewals can re-add many clients of one inbound; read its testseed once.
	testseeds := make(map[int][]uint32)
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
				testseed, cached := testseeds[plan.inbound.Id]
				if !cached {
					testseed = xray.InboundTestseed(string(plan.inbound.Protocol), plan.inbound.Settings)
					testseeds[plan.inbound.Id] = testseed
				}
				err = rt.AddUser(context.Background(), &plan.inbound, xray.WithTestseed(plan.client, testseed))
			case trafficRemoveUser:
				err = rt.RemoveUser(context.Background(), &plan.inbound, plan.email)
				if plan.inbound.Protocol != model.WireGuard && xray.UserRemovalConfirmed(err) {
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
				if xray.HandlerRemovalConfirmed(err) {
					err = nil
				}
			}
		}
		if err != nil {
			logger.Debug("traffic post-commit runtime apply failed:", err)
			if plan.action == trafficRemoveUser || plan.action == trafficDisableInbound {
				noteLocalXrayRevocation(&plan.inbound)
			}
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
