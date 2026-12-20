package service

import (
	"context"
	"slices"
	"strings"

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
	for i := 0; i < len(b.localPlans); i++ {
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
				// Batch contiguous independent same-inbound VLESS adds via AddUsers
				// so Local resolves settings.testseed once per run even when nil.
				if end := trafficAddBatchEnd(b.localPlans, i); end-i > 1 {
					if _, ok := rt.(runtime.UserBatchRuntime); ok {
						ops := make([]runtime.UserAddOp, end-i)
						for j := range ops {
							ops[j] = runtime.UserAddOp{User: b.localPlans[i+j].client, Replace: true}
						}
						if localBatchAddUsers(rt, &plan.inbound, ops) {
							needRestart = true
						}
						i = end - 1
						continue
					}
				}
				err = rt.AddUser(context.Background(), &plan.inbound, plan.client)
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

func sameVLESSInboundSnapshot(a, b *model.Inbound) bool {
	return a.Id == b.Id &&
		a.Tag == b.Tag &&
		a.Protocol == b.Protocol &&
		a.SnapshotRevision == b.SnapshotRevision &&
		a.Settings == b.Settings
}

func vlessAddIdentity(client map[string]any) (email, id string, ok bool) {
	rawEmail, _ := client["email"].(string)
	rawID, _ := client["id"].(string)
	email = strings.ToLower(strings.TrimSpace(rawEmail))
	id = strings.ToLower(strings.TrimSpace(rawID))
	if email == "" || id == "" {
		return "", "", false
	}
	return email, id, true
}

// trafficAddBatchEnd finds the maximal contiguous run [start, end) of VLESS adds
// on the same inbound snapshot with distinct user emails and UUIDs.
func trafficAddBatchEnd(plans []trafficLocalApplyPlan, start int) int {
	first := &plans[start]
	if first.action != trafficAddUser || first.inbound.Protocol != model.VLESS {
		return start + 1
	}
	firstEmail, firstID, ok := vlessAddIdentity(first.client)
	if !ok {
		return start + 1
	}
	seenEmails := map[string]struct{}{firstEmail: {}}
	seenIDs := map[string]struct{}{firstID: {}}
	end := start + 1
	for end < len(plans) {
		p := &plans[end]
		if p.action != trafficAddUser || !sameVLESSInboundSnapshot(&first.inbound, &p.inbound) {
			break
		}
		email, id, ok := vlessAddIdentity(p.client)
		if !ok {
			break
		}
		if _, dup := seenEmails[email]; dup {
			break
		}
		if _, dup := seenIDs[id]; dup {
			break
		}
		seenEmails[email] = struct{}{}
		seenIDs[id] = struct{}{}
		end++
	}
	return end
}
