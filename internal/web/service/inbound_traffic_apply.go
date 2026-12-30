package service

import (
	"context"
	"errors"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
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

type trafficLocalApplyOutcome struct {
	process           *xray.Process
	config            *xray.Config
	removalsConfirmed bool
}

type trafficMutationBatch struct {
	localPlans   []trafficLocalApplyPlan
	localOutcome trafficLocalApplyOutcome
	remotePlans  []trafficInboundUpdatePlan
	nodeIDs      map[int]struct{}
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

// addLocalUsers plans putting the named clients of a local inbound back into the running core.
func (b *trafficMutationBatch) addLocalUsers(ib *model.Inbound, emails map[string]struct{}) {
	fields, _ := settingsObject(ib.Settings)
	clients, _ := fields["clients"].([]any)
	cipher := ""
	if ib.Protocol == model.Shadowsocks {
		cipher, _ = fields["method"].(string)
	}
	for _, entry := range clients {
		client, email := clientEntryEmail(entry)
		if _, ok := emails[email]; !ok {
			continue
		}
		b.localPlans = append(b.localPlans, trafficLocalApplyPlan{
			action: trafficAddUser, inbound: *ib, client: apiUserFromClient(client, cipher),
		})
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

// Read in the maintenance transaction, so each scope matches the roster it travels with.
func (b *trafficMutationBatch) scopeRemoteRostersTx(tx *gorm.DB) error {
	inbounds := make([]*model.Inbound, len(b.remotePlans))
	for i := range b.remotePlans {
		inbounds[i] = &b.remotePlans[i].newInbound
	}
	return scopeRosterTx(tx, inbounds...)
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
			dbGen := turn.generation
			if dbGen != database.ConnectionGeneration() {
				return false
			}
			rt, push, _, err := s.nodePushPlan(&plan.newInbound)
			if err == nil && push {
				var sent *model.Inbound
				err = checkNodeDeliveryPeer(ctx, database.GetDB(), rt, turn.nodeID, dbGen)
				if err == nil {
					sent, err = s.buildInboundForNodePush(database.GetDB().WithContext(ctx), &plan.newInbound)
				}
				if err == nil {
					err = joinsOfNode(database.GetDB().WithContext(ctx), turn.nodeID).name(sent, false)
				}
				if err == nil {
					if err = rt.UpdateInbound(ctx, &plan.oldInbound, sent); err != nil {
						err = errors.Join(err, loosenInboundBase(ctx, sent, turn.nodeID))
					}
				}
				if err == nil && plan.newInbound.NodeID != nil {
					if rem, ok := rt.(*runtime.Remote); ok {
						if pErr := persistInboundDeliveredFingerprint(ctx, deliveredFingerprintGuard{
							inboundID:  plan.newInbound.Id,
							nodeID:     *plan.newInbound.NodeID,
							generation: dbGen,
							remote:     rem,
							rosterMark: plan.newInbound.RosterRemovalMark,
						}, sent); pErr != nil {
							rem.ForgetPushedInbound(plan.newInbound.Tag)
							err = pErr
						}
					}
					if err == nil {
						rearmDeferredInboundDepletion(ctx, *plan.newInbound.NodeID, plan.newInbound.Id, dbGen)
					}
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
	if b == nil {
		return false
	}
	b.localOutcome = trafficLocalApplyOutcome{}
	if len(b.localPlans) == 0 {
		return false
	}
	needRestart := false
	process := currentXrayProcess()
	var original *xray.Config
	if process != nil {
		original = process.GetConfig()
	}
	var processCapable, capabilityChecked bool
	var broadTargetedCutoff bool
	var eligibleInbounds map[string]bool
	removePlans := 0
	removalsConfirmed := true
	var removed map[string]map[string]struct{}
	var resolvedSeeds map[int]resolvedTrafficTestseed
	for i := range b.localPlans {
		plan := &b.localPlans[i]
		if plan.action == trafficDisableInbound {
			removalsConfirmed = false
		}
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
		if virtualtunnel.IsVirtualInboundProtocol(plan.inbound.Protocol) {
			switch plan.action {
			case trafficDisableInbound:
				if err := virtualTunnelStopInbound(plan.inbound.Id); err != nil {
					logger.Warningf("virtual tunnel %d stop failed: %v", plan.inbound.Id, err)
				}
			case trafficRemoveUser, trafficAddUser:
				var kick []string
				if plan.action == trafficRemoveUser && plan.email != "" {
					kick = append(kick, plan.email)
				}
				if err := virtualTunnelReconcileInbound(plan.inbound.Id, kick...); err != nil {
					logger.Warningf("virtual tunnel %d reconcile failed: %v", plan.inbound.Id, err)
				}
			}
			continue
		}
		rt, err := s.runtimeFor(&plan.inbound)
		if err == nil {
			switch plan.action {
			case trafficAddUser:
				if localRt, ok := rt.(*runtime.Local); ok && plan.inbound.Protocol == model.VLESS {
					entry, cached := resolvedSeeds[plan.inbound.Id]
					if !cached || !sameVLESSInboundSnapshot(&entry.inbound, &plan.inbound) {
						if resolvedSeeds == nil {
							resolvedSeeds = make(map[int]resolvedTrafficTestseed)
						}
						entry = resolvedTrafficTestseed{
							inbound: plan.inbound,
							seed:    xray.InboundTestseed(string(plan.inbound.Protocol), plan.inbound.Settings),
						}
						resolvedSeeds[plan.inbound.Id] = entry
					}
					err = localRt.AddUserWithResolvedTestseed(context.Background(), &plan.inbound, plan.client, entry.seed)
				} else {
					err = rt.AddUser(context.Background(), &plan.inbound, plan.client)
				}
			case trafficRemoveUser:
				eligible := removalLeavesXraySessions(&plan.inbound)
				var proofRequested bool
				if eligible {
					removePlans++
					if !capabilityChecked {
						capabilityChecked = true
						processCapable = processSupportsTargetedCutoff(process)
						broadTargetedCutoff = processHasBroadTargetedCutoff(process)
					}
					if processCapable {
						supported, checked := eligibleInbounds[plan.inbound.Tag]
						if !checked {
							if eligibleInbounds == nil {
								eligibleInbounds = make(map[string]bool)
							}
							supported = runningInboundSupportsTargetedCutoffForCore(original, plan.inbound.Tag, broadTargetedCutoff)
							eligibleInbounds[plan.inbound.Tag] = supported
						}
						proofRequested = supported
					}
					if !proofRequested {
						removalsConfirmed = false
					}
				}
				if proofRequested {
					if localRt, ok := rt.(*runtime.Local); ok {
						var rawConfirmed bool
						rawConfirmed, err = localRt.RemoveUserWithCutoffEvidence(context.Background(), &plan.inbound, plan.email, process)
						if !rawConfirmed {
							removalsConfirmed = false
						}
					} else {
						removalsConfirmed = false
						err = rt.RemoveUser(context.Background(), &plan.inbound, plan.email)
					}
				} else {
					err = rt.RemoveUser(context.Background(), &plan.inbound, plan.email)
				}
				rawErr := err
				if plan.inbound.Protocol != model.WireGuard && xray.UserRemovalConfirmed(err) {
					err = nil
				}
				if eligible && rawErr != nil {
					removalsConfirmed = false
				}
				if err == nil && original != nil && eligible {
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
			removalsConfirmed = false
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
			amended := process.GetConfig()
			if removePlans > 0 && removalsConfirmed && !needRestart &&
				original != nil && amended != nil && amended != original &&
				targetedCutoffAuthorityValidLocked(process, amended) {
				b.localOutcome = trafficLocalApplyOutcome{
					process:           process,
					config:            amended,
					removalsConfirmed: true,
				}
			}
		}
		lock.Unlock()
	}
	return needRestart
}

type resolvedTrafficTestseed struct {
	inbound model.Inbound
	seed    []uint32
}

func sameVLESSInboundSnapshot(a, b *model.Inbound) bool {
	return a.Id == b.Id &&
		a.Tag == b.Tag &&
		a.Protocol == b.Protocol &&
		a.SnapshotRevision == b.SnapshotRevision &&
		a.Settings == b.Settings
}
