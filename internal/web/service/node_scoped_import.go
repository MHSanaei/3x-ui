package service

import (
	"context"
	"errors"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	ScopedImportOutcomeImported       = "imported"
	ScopedImportOutcomeAlreadyPresent = "already_present"
	ScopedImportOutcomeDeferred       = "deferred"
	ScopedImportOutcomeConflict       = "conflict"
)

var ErrInvalidScopedImportRequest = errors.New("invalid scoped inbound import request")

type NodeScopedInboundImportRequest struct {
	RemoteInboundID int    `json:"remoteInboundId" example:"7"`
	Tag             string `json:"tag" example:"in-443"`
}

type NodeScopedInboundImportResult struct {
	Outcome          string `json:"outcome" example:"imported"`
	Reason           string `json:"reason,omitempty" example:"pending_delete_overlap"`
	NodeId           int    `json:"nodeId" example:"2"`
	RemoteInboundId  int    `json:"remoteInboundId" example:"7"`
	Tag              string `json:"tag" example:"in-443"`
	CentralInboundId int    `json:"centralInboundId,omitempty" example:"42"`
	ClientCount      int    `json:"clientCount" example:"3"`
}

func scopedImportOutcome(nodeID int, req NodeScopedInboundImportRequest, outcome, reason string) *NodeScopedInboundImportResult {
	return &NodeScopedInboundImportResult{
		Outcome:         outcome,
		Reason:          reason,
		NodeId:          nodeID,
		RemoteInboundId: req.RemoteInboundID,
		Tag:             req.Tag,
	}
}

func classifyReceiverProofDenial(reason string) (outcome, mapped string) {
	switch reason {
	case "sibling_membership",
		"shared_sub_id",
		"shared_credential",
		"ambiguous_alias",
		"ambiguous_listener",
		"ambiguous_client_identity",
		"nonlocal_inbound",
		"fallback_inbound",
		"pending_receiver_work",
		"unprovable_or_foreign_provenance",
		"divergent_client_record",
		"oversize_inbound",
		"malformed_hosts",
		"host_budget_exceeded":
		return ScopedImportOutcomeConflict, reason
	case "stale_snapshot",
		"move_in_progress",
		"inbound_not_found",
		"unsupported_protocol",
		"incomplete_membership",
		"malformed_settings",
		"receiver_identity_unavailable":
		return ScopedImportOutcomeDeferred, reason
	default:
		return ScopedImportOutcomeDeferred, "receiver_proof_denied"
	}
}

// ImportSelectedNodeInbound performs one explicit, request-scoped, all-or-nothing
// adoption of a single provably independent selected inbound from a directly enrolled node.
func (s *InboundService) ImportSelectedNodeInbound(ctx context.Context, nodeID int, req NodeScopedInboundImportRequest) (*NodeScopedInboundImportResult, error) {
	return s.ImportSelectedNodeInboundWithFence(ctx, runtime.GetManager(), nodeID, req, nil)
}

// ImportSelectedNodeInboundWithFence lets tests supply an isolated manager and config fence.
func (s *InboundService) ImportSelectedNodeInboundWithFence(
	ctx context.Context,
	mgr *runtime.Manager,
	nodeID int,
	req NodeScopedInboundImportRequest,
	fence *NodeConfigFence,
) (*NodeScopedInboundImportResult, error) {
	if nodeID <= 0 {
		return nil, ErrInvalidNodeID
	}
	if req.RemoteInboundID <= 0 || req.Tag == "" || req.Tag != strings.TrimSpace(req.Tag) || strings.ContainsRune(req.Tag, 0) {
		return nil, ErrInvalidScopedImportRequest
	}

	db := database.GetDB()
	var sampled model.Node
	if err := db.WithContext(ctx).
		Select("id", "created_at", "inbounds_adopted_at", "enable", "status", "guid", "uptime_secs",
			"scheme", "address", "port", "base_path", "api_token", "allow_private_address",
			"tls_verify_mode", "pinned_cert_sha256", "outbound_tag", "config_dirty", "config_dirty_at",
			"inbound_sync_mode", "inbound_tags").
		Where("id = ?", nodeID).
		First(&sampled).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNodeNotFound
		}
		return nil, err
	}
	decryptToken(&sampled)

	if !sampled.Enable || sampled.Status != "online" {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "node_offline"), nil
	}
	if sampled.InboundSyncMode != "selected" {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "not_selected_mode"), nil
	}
	if !slices.Contains(sampled.InboundTags, req.Tag) {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "not_selected"), nil
	}
	if mgr == nil {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "runtime_unavailable"), nil
	}
	if fence == nil {
		var releaseFence func()
		fence, releaseFence = AcquireNodeConfigFence(&sampled)
		defer releaseFence()
	}

	// Capture authority and move state before any remote RPC. A stable awaitingObservation
	// phase is allowed only as a no-concurrent-apply fence, never as a clean acknowledgment.
	authority, err := fence.Capture(ctx, &sampled)
	if err != nil {
		if errors.Is(err, ErrIneligibleNodeSnapshot) {
			return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "concurrent_change"), nil
		}
		return nil, err
	}
	if authority.phase != nil && authority.phase.applying {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "config_apply_in_progress"), nil
	}
	moveStamp, err := ReadNodeMovePollStamp(ctx, nodeID)
	if err != nil {
		return nil, err
	}

	rt, err := ScheduledRemote(ctx, mgr, &sampled)
	if err != nil {
		if errors.Is(err, ErrIneligibleNodeSnapshot) {
			return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "concurrent_change"), nil
		}
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "runtime_unavailable"), nil
	}
	supported, err := rt.SupportsScopedInboundImportProof(ctx)
	if err != nil {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "receiver_unreachable"), nil
	}
	if !supported {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "peer_upgrade_required"), nil
	}

	// Acquire fresh compact snapshot with raw Attachments preserved before expansion.
	scopedSnap, err := rt.FetchTrafficSnapshotForScopedImport(ctx)
	if err != nil {
		if errors.Is(err, runtime.ErrScopedImportSnapshotUnsupported) {
			return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "peer_upgrade_required"), nil
		}
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "snapshot_unavailable"), nil
	}

	snapIb, candidateErrOutcome, candidateErrReason := selectScopedImportCandidate(scopedSnap.Snapshot, req, sampled.Guid)
	if candidateErrOutcome != "" {
		return scopedImportOutcome(nodeID, req, candidateErrOutcome, candidateErrReason), nil
	}

	settingsClients, statByEmail, memberOutcome, memberReason := validateScopedSnapshotMembership(scopedSnap, snapIb)
	if memberOutcome != "" {
		return scopedImportOutcome(nodeID, req, memberOutcome, memberReason), nil
	}

	// Prepare off-writer master Settings scan before the final receiver proof to minimize proof-to-commit gap.
	preScan, preErr := scanMasterLegacySettingsForScopedImport(ctx, db, snapIb.Protocol, settingsClients)
	if preErr != nil {
		return nil, preErr
	}

	// Ask receiver to prove locality, complete membership, provenance, hosts, and exclusivity at exact revision.
	proof, err := rt.FetchScopedInboundImportProof(ctx, snapIb.Id, snapIb.Tag, scopedSnap.Revision)
	if err != nil {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "receiver_proof_unavailable"), nil
	}
	if !proof.Eligible {
		outcome, reason := classifyReceiverProofDenial(proof.Reason)
		return scopedImportOutcome(nodeID, req, outcome, reason), nil
	}
	if proof.ReceiverGuid == "" || (sampled.Guid != "" && proof.ReceiverGuid != sampled.Guid) ||
		proof.InboundID != snapIb.Id || proof.Tag != snapIb.Tag || proof.SnapshotRevision != scopedSnap.Revision {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "stale_snapshot"), nil
	}
	if proof.ClientCount != len(settingsClients) || len(proof.Clients) != len(settingsClients) {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "stale_snapshot"), nil
	}

	// Validate adoptable host groups match the exact receiver host count and compute content digest.
	hostGroups, hostDigest, hostOutcome, hostReason := validateScopedImportHostGroups(scopedSnap.HostGroups, snapIb.Id, proof.HostCount)
	if hostOutcome != "" {
		return scopedImportOutcome(nodeID, req, hostOutcome, hostReason), nil
	}

	// Verify cryptographic proof binding against exact snapshot settings, counters, metadata, and hosts.
	proofClientByEmail := make(map[string]runtime.ScopedImportProofClient, len(proof.Clients))
	digestClients := make([]runtime.ScopedImportProofDigestClient, 0, len(proof.Clients))
	for _, pc := range proof.Clients {
		st, ok := statByEmail[pc.Email]
		if !ok {
			return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "stale_snapshot"), nil
		}
		if _, dup := proofClientByEmail[pc.Email]; dup {
			return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "stale_snapshot"), nil
		}
		proofClientByEmail[pc.Email] = pc
		digestClients = append(digestClients, runtime.ScopedImportProofDigestClient{
			Email:        pc.Email,
			CreatedAt:    pc.CreatedAt,
			SubID:        pc.SubID,
			Enable:       st.Enable,
			Up:           st.Up,
			Down:         st.Down,
			Total:        st.Total,
			ExpiryTime:   st.ExpiryTime,
			Reset:        st.Reset,
			ResetDay:     st.ResetDay,
			ResetWeekday: st.ResetWeekday,
			ResetMax:     st.ResetMax,
			ResetCount:   st.ResetCount,
		})
	}
	expectedDigest := runtime.ComputeScopedInboundProofDigest(runtime.ScopedImportProofDigestInput{
		ReceiverGuid:          proof.ReceiverGuid,
		InboundID:             snapIb.Id,
		Tag:                   snapIb.Tag,
		Enable:                snapIb.Enable,
		Listen:                snapIb.Listen,
		Port:                  snapIb.Port,
		Protocol:              string(snapIb.Protocol),
		Remark:                snapIb.Remark,
		Up:                    snapIb.Up,
		Down:                  snapIb.Down,
		Total:                 snapIb.Total,
		ExpiryTime:            snapIb.ExpiryTime,
		Settings:              snapIb.Settings,
		StreamSettings:        snapIb.StreamSettings,
		Sniffing:              snapIb.Sniffing,
		TrafficReset:          snapIb.TrafficReset,
		TrafficResetDay:       snapIb.TrafficResetDay,
		LastTrafficResetTime:  snapIb.LastTrafficResetTime,
		PreserveClientTraffic: snapIb.PreservesClientTraffic(),
		ShareAddrStrategy:     snapIb.ShareAddrStrategy,
		ShareAddr:             snapIb.ShareAddr,
		SubSortIndex:          snapIb.SubSortIndex,
		ExcludeFromSub:        snapIb.ExcludeFromSub,
		DisableFlow:           snapIb.DisableFlow,
		HostCount:             proof.HostCount,
		HostDigest:            hostDigest,
		Clients:               digestClients,
	})
	if expectedDigest != proof.MembershipDigest {
		return scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "stale_snapshot"), nil
	}

	masterGuid, _ := (&SettingService{}).GetPanelGuid()
	var (
		outcomeResult *NodeScopedInboundImportResult
		adoptedWire   *model.Inbound
	)

	// Commit atomically on the serialized traffic writer using the exact production lock order:
	// trafficWriter -> nodeSnapshotMergeMu -> authority.lockReset -> beginNodeAccountingTx.
	writeErr := submitTrafficWriteContext(ctx, func() error {
		nodeSnapshotMergeMu.Lock()
		defer nodeSnapshotMergeMu.Unlock()

		resetUnlock, lockErr := authority.lockReset()
		if lockErr != nil {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "concurrent_change")
			return nil
		}
		defer resetUnlock()

		tx, lockedNode, txErr := beginNodeAccountingTx(ctx, db, &sampled, true)
		if txErr != nil {
			if tx != nil {
				_ = tx.Rollback().Error
			}
			if errors.Is(txErr, ErrIneligibleNodeSnapshot) {
				outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "concurrent_change")
				return nil
			}
			return txErr
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback().Error
			}
		}()

		if tx.Name() != database.DialectPostgres {
			lockedNode, txErr = loadLockedNodeScope(tx, &sampled)
			if txErr != nil {
				if errors.Is(txErr, ErrIneligibleNodeSnapshot) {
					outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "concurrent_change")
					return nil
				}
				return txErr
			}
		}

		// Recheck every pre-fetch authority fence inside the write transaction before any check/write.
		if database.ConnectionGeneration() != authority.generation ||
			!runtime.SameNodeEnrollment(&sampled, &lockedNode) ||
			!runtime.SameNodeSnapshotScope(&sampled, &lockedNode) ||
			!lockedNode.Enable || lockedNode.Status != "online" ||
			lockedNode.InboundSyncMode != "selected" || !slices.Contains(lockedNode.InboundTags, req.Tag) ||
			lockedNode.ConfigDirty != authority.dirty ||
			lockedNode.ConfigDirtyAt != authority.dirtyAt ||
			lockedNode.InboundsAdoptedAt != authority.adoptedAt ||
			authority.phase != fence.phase.Load() ||
			(authority.phase != nil && authority.phase.applying) {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "concurrent_change")
			return nil
		}

		latestMove, moveErr := readNodeMovePollStamp(tx, nodeID)
		if moveErr != nil {
			return moveErr
		}
		if latestMove.generation != moveStamp.generation || !slices.Equal(latestMove.jobs, moveStamp.jobs) {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "move_in_progress")
			return nil
		}
		moveFences, fenceErr := readNodeMoveFences(tx, nodeID)
		if fenceErr != nil {
			return fenceErr
		}
		if moveFences.protectsRemote(runtime.RemoteInboundOption{
			Id: snapIb.Id, Tag: snapIb.Tag, Listen: snapIb.Listen, Protocol: snapIb.Protocol, Port: snapIb.Port,
		}) {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "move_in_progress")
			return nil
		}

		// Verify unambiguous node origin GUID (reject cloned/shared GUIDs).
		if lockedNode.Guid == "" || lockedNode.Guid != proof.ReceiverGuid {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "ambiguous_origin_guid")
			return nil
		}
		selfKey, keyErr := effectiveNodeKeyWithDB(tx, &lockedNode, masterGuid)
		if keyErr != nil {
			return keyErr
		}
		if selfKey != lockedNode.Guid {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "ambiguous_origin_guid")
			return nil
		}
		originGuid := nodeSnapshotOriginKey(snapIb, lockedNode.Guid, selfKey)

		// Check existing master inbounds on this node for idempotent presence vs tag/listener conflict.
		chosenTag, existingID, slotOutcome, slotReason, slotErr := resolveScopedImportInboundSlot(tx, nodeID, originGuid, selfKey, snapIb)
		if slotErr != nil {
			return slotErr
		}
		if slotOutcome != "" {
			res := scopedImportOutcome(nodeID, req, slotOutcome, slotReason)
			res.CentralInboundId = existingID
			outcomeResult = res
			return nil
		}

		// Check every master table and in-memory fence for client/identity/queue/move collisions BEFORE any write.
		conflictOutcome, conflictReason, conflictErr := checkScopedImportMasterConflicts(tx, nodeID, snapIb.Protocol, settingsClients, moveFences, preScan)
		if conflictErr != nil {
			return conflictErr
		}
		if conflictOutcome != "" {
			outcomeResult = scopedImportOutcome(nodeID, req, conflictOutcome, conflictReason)
			return nil
		}

		// Verify host row budget and master group-ID uniqueness before any write.
		var hostRowBudget int
		if proof.HostCount > 0 {
			hostRowBudget, err = adoptedHostRowBudget(tx, nodeID)
			if err != nil {
				return err
			}
			previewRows, skipped := adoptedHostRows(hostGroups, snapIb.Id, 0, hostRowBudget)
			if skipped > 0 || len(previewRows) != proof.HostCount {
				outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "host_budget_exceeded")
				return nil
			}
			groupIDs := make([]string, 0, len(previewRows))
			for _, row := range previewRows {
				if row.GroupId != "" {
					groupIDs = append(groupIDs, row.GroupId)
				}
			}
			for _, batch := range chunkStrings(uniqueNonEmptyStrings(groupIDs), sqlInChunk) {
				var existing int64
				if err := tx.Model(&model.Host{}).Where("group_id IN ?", batch).Count(&existing).Error; err != nil {
					return err
				}
				if existing > 0 {
					outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "host_group_conflict")
					return nil
				}
			}
		}

		defaultUserID := resolveAdoptedInboundUserID(tx, nodeID)

		// Atomic materialization: insert new inbound, hosts, traffic rows, canonical clients/links,
		// node baselines, and verified delivered fingerprint. Any failure rolls back everything.
		newIb := buildAdoptedInboundRow(defaultUserID, nodeID, originGuid, chosenTag, snapIb)
		if err := tx.Create(&newIb).Error; err != nil {
			return err
		}

		if proof.HostCount > 0 {
			hostRows, skipped := adoptedHostRows(hostGroups, snapIb.Id, newIb.Id, hostRowBudget)
			if skipped > 0 || len(hostRows) != proof.HostCount {
				outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "host_budget_exceeded")
				return nil
			}
			if err := tx.Create(&hostRows).Error; err != nil {
				return err
			}
		}

		trafficRows := make([]xray.ClientTraffic, 0, len(settingsClients))
		syncClients := make([]model.Client, 0, len(settingsClients))
		baselineChanges := make(map[string]model.NodeClientTraffic, len(settingsClients))
		for _, sc := range settingsClients {
			st := statByEmail[sc.Email]
			pc := proofClientByEmail[sc.Email]
			row := xray.ClientTraffic{
				InboundId:    newIb.Id,
				Email:        st.Email,
				Enable:       st.Enable,
				Total:        st.Total,
				ExpiryTime:   st.ExpiryTime,
				Reset:        st.Reset,
				ResetDay:     st.ResetDay,
				ResetWeekday: st.ResetWeekday,
				ResetMax:     st.ResetMax,
				ResetCount:   st.ResetCount,
				Up:           st.Up,
				Down:         st.Down,
				LastOnline:   st.LastOnline,
			}
			trafficRows = append(trafficRows, row)
			baselineChanges[st.Email] = model.NodeClientTraffic{
				NodeId:     nodeID,
				Email:      st.Email,
				Up:         st.Up,
				Down:       st.Down,
				ResetCount: st.ResetCount,
			}

			clientCopy := sc
			if pc.CreatedAt > 0 {
				clientCopy.CreatedAt = pc.CreatedAt
			}
			stCopy := st
			applyMasterClientLifecycle(&clientCopy, &row, &stCopy)
			syncClients = append(syncClients, clientCopy)
		}
		if len(trafficRows) > 0 {
			if err := tx.CreateInBatches(&trafficRows, 200).Error; err != nil {
				return err
			}
		}

		var linkResult nodeInboundSyncResult
		rejected, syncErr := withClientSyncSavepoint(tx, func() error {
			return s.clientService.syncInboundClients(tx, newIb.Id, syncClients, nil, true, &linkResult)
		})
		if syncErr != nil {
			return syncErr
		}
		if rejected != nil || len(linkResult.detached) > 0 {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "client_sync_rejected")
			return nil
		}

		// Verify exact materialized row counts inside the transaction before committing.
		var linkedCount, trafficCount int64
		if err := tx.Table("client_inbounds").Where("inbound_id = ?", newIb.Id).Count(&linkedCount).Error; err != nil {
			return err
		}
		if err := tx.Model(&xray.ClientTraffic{}).Where("inbound_id = ?", newIb.Id).Count(&trafficCount).Error; err != nil {
			return err
		}
		if int(linkedCount) != len(syncClients) || int(trafficCount) != len(syncClients) {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeConflict, "membership_count_mismatch")
			return nil
		}

		if err := upsertNodeBaselines(tx, baselineChanges); err != nil {
			return err
		}

		// Seed NodeDeliveredFp only if the persisted row matches the observed wire fields
		// and builds a valid push payload (single build pass under the writer).
		var persistedIb model.Inbound
		if err := tx.Where("id = ?", newIb.Id).Take(&persistedIb).Error; err != nil {
			return err
		}
		observedWire := adoptedWireInboundForRow(&persistedIb, snapIb, snapIb.Settings, true)
		if !adoptedWireFieldsEqual(&persistedIb, observedWire) {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "wire_parity_mismatch")
			return nil
		}
		persistedBuilt, buildErr := s.buildInboundForNodePush(tx, &persistedIb)
		if buildErr != nil {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "wire_parity_mismatch")
			return nil
		}
		builtFP := runtime.InboundWireFingerprint(persistedBuilt, nodeID)
		if builtFP == "" {
			outcomeResult = scopedImportOutcome(nodeID, req, ScopedImportOutcomeDeferred, "wire_parity_mismatch")
			return nil
		}
		if err := setInboundDeliveredFingerprintTx(tx, newIb.Id, nodeID, builtFP); err != nil {
			return err
		}

		if err := tx.Commit().Error; err != nil {
			return nodeAccountingCommitError(db.Name(), err)
		}
		committed = true
		// Advance the per-node accounting reset epoch while holding reset.gate so any
		// pre-import in-flight poll with lower counters cannot roll back seeded baselines.
		authority.reset.epoch.Add(1)
		delete(s.snapshotMerges, nodeID)
		adoptedWire = persistedBuilt
		res := scopedImportOutcome(nodeID, req, ScopedImportOutcomeImported, "")
		res.CentralInboundId = newIb.Id
		res.ClientCount = len(syncClients)
		outcomeResult = res
		return nil
	}, true)
	if writeErr != nil {
		return nil, writeErr
	}

	if outcomeResult != nil && outcomeResult.Outcome == ScopedImportOutcomeImported && adoptedWire != nil {
		// Recheck generation and enrollment before stamping volatile runtime memory.
		if database.ConnectionGeneration() == authority.generation {
			if current, curErr := loadCurrentNodeScope(ctx, &sampled); curErr == nil &&
				runtime.SameNodeEnrollment(&sampled, &current) && runtime.SameNodeSnapshotScope(&sampled, &current) {
				if verifiedRT, rtErr := ScheduledRemote(ctx, mgr, &sampled); rtErr == nil {
					verifiedRT.RecordAdoptedInbound(adoptedWire)
				}
			}
		}
		InvalidateSubData()
	}
	return outcomeResult, nil
}

func selectScopedImportCandidate(snap *runtime.TrafficSnapshot, req NodeScopedInboundImportRequest, nodeGuid string) (*model.Inbound, string, string) {
	if snap == nil {
		return nil, ScopedImportOutcomeDeferred, "snapshot_unavailable"
	}
	var byID, byTag []*model.Inbound
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		if ib.Id == req.RemoteInboundID {
			byID = append(byID, ib)
		}
		if ib.Tag == req.Tag {
			byTag = append(byTag, ib)
		}
	}
	if len(byID) == 0 && len(byTag) == 0 {
		return nil, ScopedImportOutcomeDeferred, "remote_inbound_not_found"
	}
	if len(byID) != 1 || len(byTag) != 1 || byID[0] != byTag[0] {
		return nil, ScopedImportOutcomeConflict, "ambiguous_remote_inbound"
	}
	candidate := byID[0]
	if candidate.NodeID != nil || (candidate.OriginNodeGuid != "" && nodeGuid != "" && candidate.OriginNodeGuid != nodeGuid) {
		return nil, ScopedImportOutcomeConflict, "nonlocal_inbound"
	}
	if candidate.FallbackParent != nil {
		return nil, ScopedImportOutcomeConflict, "fallback_inbound"
	}
	if !isScopedImportSupportedProtocol(candidate.Protocol) {
		return nil, ScopedImportOutcomeDeferred, "unsupported_protocol"
	}
	if oversizeNodeInbound(candidate) != "" {
		return nil, ScopedImportOutcomeConflict, "oversize_inbound"
	}
	// Reject listener collision within the snapshot itself.
	normListen := strings.TrimSpace(candidate.Listen)
	for _, other := range snap.Inbounds {
		if other == nil || other == candidate {
			continue
		}
		if other.Protocol == candidate.Protocol && other.Port == candidate.Port && strings.TrimSpace(other.Listen) == normListen {
			return nil, ScopedImportOutcomeConflict, "ambiguous_listener"
		}
	}
	return candidate, "", ""
}

func validateScopedSnapshotMembership(
	scopedSnap *runtime.ScopedInboundSnapshot,
	candidate *model.Inbound,
) ([]model.Client, map[string]xray.ClientTraffic, string, string) {
	settingsClients, err := ParseInboundSettingsClients(candidate.Settings)
	if err != nil {
		return nil, nil, ScopedImportOutcomeDeferred, "malformed_settings"
	}
	byExact := make(map[string]model.Client, len(settingsClients))
	byLower := make(map[string]struct{}, len(settingsClients))
	seenSubs := make(map[string]struct{}, len(settingsClients))
	seenCreds := make(map[string]struct{}, len(settingsClients))
	for _, sc := range settingsClients {
		if sc.Email == "" || sc.Email != strings.TrimSpace(sc.Email) || validateClientEmail(sc.Email) != nil {
			return nil, nil, ScopedImportOutcomeDeferred, "malformed_settings"
		}
		lower := strings.ToLower(sc.Email)
		if _, dup := byLower[lower]; dup {
			return nil, nil, ScopedImportOutcomeConflict, "ambiguous_client_identity"
		}
		cred, credOK := scopedImportCandidateCredential(candidate.Protocol, sc)
		if !credOK {
			return nil, nil, ScopedImportOutcomeDeferred, "malformed_settings"
		}
		if _, dup := seenCreds[cred]; dup {
			return nil, nil, ScopedImportOutcomeConflict, "shared_credential"
		}
		seenCreds[cred] = struct{}{}
		if sc.SubID != strings.TrimSpace(sc.SubID) {
			return nil, nil, ScopedImportOutcomeDeferred, "malformed_settings"
		}
		if len(model.EffectiveClientHostRuleIds(sc)) > 0 {
			return nil, nil, ScopedImportOutcomeConflict, "malformed_hosts"
		}
		if sc.SubID != "" {
			if _, dup := seenSubs[sc.SubID]; dup {
				return nil, nil, ScopedImportOutcomeConflict, "shared_sub_id"
			}
			seenSubs[sc.SubID] = struct{}{}
		}
		byExact[sc.Email] = sc
		byLower[lower] = struct{}{}
	}

	// Verify raw normalized Attachments BEFORE expand (catches stat-less normalized-only users).
	rawAttached := make(map[string]struct{}, len(settingsClients))
	rawAttachedLower := make(map[string]struct{}, len(settingsClients))
	for _, att := range scopedSnap.Attachments {
		if att.InboundID == candidate.Id {
			if att.Email == "" {
				return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
			}
			lower := strings.ToLower(att.Email)
			if _, dup := rawAttachedLower[lower]; dup {
				return nil, nil, ScopedImportOutcomeConflict, "ambiguous_client_identity"
			}
			if _, ok := byExact[att.Email]; !ok {
				return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
			}
			rawAttached[att.Email] = struct{}{}
			rawAttachedLower[lower] = struct{}{}
		} else if att.Email != "" {
			if _, hit := byLower[strings.ToLower(att.Email)]; hit {
				return nil, nil, ScopedImportOutcomeConflict, "sibling_membership"
			}
		}
	}
	if len(rawAttached) != len(settingsClients) {
		return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
	}

	// Verify expanded ClientStats match settingsClients 1-to-1 with zero orphaned or missing stats.
	if len(candidate.ClientStats) != len(settingsClients) {
		return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
	}
	statByEmail := make(map[string]xray.ClientTraffic, len(candidate.ClientStats))
	for _, st := range candidate.ClientStats {
		if _, ok := byExact[st.Email]; !ok {
			return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
		}
		if _, dup := statByEmail[st.Email]; dup {
			return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
		}
		statByEmail[st.Email] = st
	}
	if len(statByEmail) != len(settingsClients) {
		return nil, nil, ScopedImportOutcomeDeferred, "incomplete_membership"
	}

	// Cross-check sibling/unselected inbounds in snapshot for email, SubID, or semantic credential overlap.
	// Fail closed whenever a sibling's Settings roster cannot be decoded even after legacy normalization.
	if len(settingsClients) > 0 {
		for _, other := range scopedSnap.Snapshot.Inbounds {
			if other == nil || other == candidate {
				continue
			}
			for _, st := range other.ClientStats {
				if _, hit := byLower[strings.ToLower(st.Email)]; hit {
					return nil, nil, ScopedImportOutcomeConflict, "sibling_membership"
				}
			}
			otherClients, ok := parseScopedImportRosterClients(other.Settings)
			if !ok {
				return nil, nil, ScopedImportOutcomeDeferred, "malformed_settings"
			}
			for _, oc := range otherClients {
				if _, hit := byLower[strings.ToLower(strings.TrimSpace(oc.Email))]; hit {
					return nil, nil, ScopedImportOutcomeConflict, "sibling_membership"
				}
				if oc.SubID != "" {
					if _, hit := seenSubs[oc.SubID]; hit {
						return nil, nil, ScopedImportOutcomeConflict, "shared_sub_id"
					}
				}
				if cred := scopedImportOtherClientSemanticCredential(candidate.Protocol, other.Protocol, oc); cred != "" {
					if _, hit := seenCreds[cred]; hit {
						return nil, nil, ScopedImportOutcomeConflict, "shared_credential"
					}
				}
			}
		}
	}
	return settingsClients, statByEmail, "", ""
}

func validateScopedImportHostGroups(raw []*entity.HostGroup, remoteInboundID, expectedHostCount int) ([]*entity.HostGroup, string, string, string) {
	adoptable := adoptableHostGroups(raw)
	adoptableSet := make(map[*entity.HostGroup]struct{}, len(adoptable))
	for _, g := range adoptable {
		adoptableSet[g] = struct{}{}
	}
	for _, g := range raw {
		if g == nil || !slices.Contains(g.InboundIds, remoteInboundID) {
			continue
		}
		if _, ok := adoptableSet[g]; !ok {
			return nil, "", ScopedImportOutcomeConflict, "malformed_hosts"
		}
	}
	preview, skipped := adoptedHostRows(adoptable, remoteInboundID, 0, maxAdoptedHostRows)
	if skipped > 0 || len(preview) != expectedHostCount {
		return nil, "", ScopedImportOutcomeDeferred, "stale_snapshot"
	}
	return adoptable, runtime.ComputeScopedImportHostProjectionDigest(preview), "", ""
}

func adoptedWireFieldsEqual(a, b *model.Inbound) bool {
	return a.Enable == b.Enable &&
		a.Remark == b.Remark &&
		a.SubSortIndex == b.SubSortIndex &&
		a.ExcludeFromSub == b.ExcludeFromSub &&
		a.Listen == b.Listen &&
		a.Port == b.Port &&
		a.Protocol == b.Protocol &&
		a.Total == b.Total &&
		a.ExpiryTime == b.ExpiryTime &&
		a.Settings == b.Settings &&
		a.StreamSettings == b.StreamSettings &&
		a.Sniffing == b.Sniffing &&
		a.TrafficReset == b.TrafficReset &&
		a.TrafficResetDay == b.TrafficResetDay &&
		a.PreservesClientTraffic() == b.PreservesClientTraffic() &&
		a.ShareAddrStrategy == b.ShareAddrStrategy &&
		a.ShareAddr == b.ShareAddr &&
		a.DisableFlow == b.DisableFlow
}

func resolveScopedImportInboundSlot(tx *gorm.DB, nodeID int, originGuid, selfKey string, snapIb *model.Inbound) (chosenTag string, existingID int, outcome, reason string, err error) {
	var central []model.Inbound
	if err = tx.Select("id", "tag", "origin_node_guid", "protocol", "port", "listen").
		Where("node_id = ?", nodeID).
		Find(&central).Error; err != nil {
		return "", 0, "", "", err
	}

	prefix := nodeTagPrefix(&nodeID)
	normListen := strings.TrimSpace(snapIb.Listen)
	matchesTag := func(tag string) bool {
		return tag == snapIb.Tag || (prefix != "" && tag == prefix+snapIb.Tag)
	}
	matchesIdentity := func(c model.Inbound) bool {
		candOrigin := c.OriginNodeGuid
		if candOrigin == "" {
			candOrigin = selfKey
		}
		return candOrigin == originGuid && c.Protocol == snapIb.Protocol && c.Port == snapIb.Port && strings.TrimSpace(c.Listen) == normListen
	}

	var exactMatches, conflictMatches []model.Inbound
	for _, c := range central {
		tagHit := matchesTag(c.Tag)
		idHit := matchesIdentity(c)
		switch {
		case tagHit && idHit:
			exactMatches = append(exactMatches, c)
		case tagHit || idHit:
			conflictMatches = append(conflictMatches, c)
		}
	}
	if len(conflictMatches) > 0 || len(exactMatches) > 1 {
		return "", 0, ScopedImportOutcomeConflict, "tag_or_listener_conflict", nil
	}
	if len(exactMatches) == 1 {
		return "", exactMatches[0].Id, ScopedImportOutcomeAlreadyPresent, "", nil
	}

	candidates := []string{snapIb.Tag}
	if prefix != "" && !strings.HasPrefix(snapIb.Tag, prefix) {
		candidates = append(candidates, prefix+snapIb.Tag)
	}
	for _, cand := range candidates {
		var ownerID int
		findErr := tx.Model(&model.Inbound{}).Select("id").Where("tag = ?", cand).Limit(1).Find(&ownerID).Error
		if findErr != nil {
			return "", 0, "", "", findErr
		}
		if ownerID == 0 {
			return cand, 0, "", "", nil
		}
	}
	return "", 0, ScopedImportOutcomeConflict, "tag_or_listener_conflict", nil
}

type masterLegacySettingsScan struct {
	revisions      map[int]string
	conflictReason string
	malformed      bool
	untracked      bool
}

func scanMasterLegacySettingsForScopedImport(
	ctx context.Context,
	db *gorm.DB,
	protocol model.Protocol,
	clients []model.Client,
) (masterLegacySettingsScan, error) {
	scan := masterLegacySettingsScan{revisions: make(map[int]string)}
	if len(clients) == 0 {
		return scan, nil
	}

	lowerSet := make(map[string]struct{}, len(clients))
	subSet := make(map[string]struct{}, len(clients))
	credSet := make(map[string]struct{}, len(clients))
	for _, c := range clients {
		lowerSet[strings.ToLower(c.Email)] = struct{}{}
		if c.SubID != "" {
			subSet[c.SubID] = struct{}{}
		}
		if cred, ok := scopedImportCandidateCredential(protocol, c); ok {
			credSet[cred] = struct{}{}
		}
	}

	err := readNodeSnapshot(db.WithContext(ctx), func(tx *gorm.DB) error {
		var rows []struct {
			ID               int
			SnapshotRevision string
			Protocol         model.Protocol
			Settings         string
		}
		if err := tx.Model(&model.Inbound{}).
			Select("id, snapshot_revision, protocol, settings").
			Where("settings <> ''").
			Order("id").
			Find(&rows).Error; err != nil {
			return err
		}
		for _, ib := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if ib.SnapshotRevision == "" {
				scan.untracked = true
			}
			scan.revisions[ib.ID] = ib.SnapshotRevision
			if scan.conflictReason != "" || scan.malformed {
				continue
			}
			parsed, ok := parseScopedImportRosterClients(ib.Settings)
			if !ok {
				scan.malformed = true
				continue
			}
			for _, pc := range parsed {
				if _, hit := lowerSet[strings.ToLower(strings.TrimSpace(pc.Email))]; hit {
					scan.conflictReason = "legacy_settings_conflict"
					break
				}
				if pc.SubID != "" {
					if _, hit := subSet[pc.SubID]; hit {
						scan.conflictReason = "sub_id_conflict"
						break
					}
				}
				if cred := scopedImportOtherClientSemanticCredential(protocol, ib.Protocol, pc); cred != "" {
					if _, hit := credSet[cred]; hit {
						scan.conflictReason = "credential_conflict"
						break
					}
				}
			}
		}
		return nil
	})
	return scan, err
}

func checkScopedImportMasterConflicts(
	tx *gorm.DB,
	nodeID int,
	protocol model.Protocol,
	clients []model.Client,
	moveFences nodeMoveFences,
	preScan masterLegacySettingsScan,
) (outcome, reason string, err error) {
	if len(clients) == 0 {
		return "", "", nil
	}

	movingEmails, err := moveFences.clientEmails(tx)
	if err != nil {
		return "", "", err
	}

	emails := make([]string, 0, len(clients))
	subIDs := make([]string, 0, len(clients))
	creds := make([]string, 0, len(clients))
	credSet := make(map[string]struct{}, len(clients))
	for _, c := range clients {
		emails = append(emails, c.Email)
		if isClientEmailTombstoned(c.Email) {
			return ScopedImportOutcomeConflict, "tombstone_conflict", nil
		}
		if _, moving := movingEmails[strings.ToLower(c.Email)]; moving {
			return ScopedImportOutcomeDeferred, "move_in_progress", nil
		}
		if c.SubID != "" {
			subIDs = append(subIDs, c.SubID)
		}
		if cred, ok := scopedImportCandidateCredential(protocol, c); ok {
			creds = append(creds, cred)
			credSet[cred] = struct{}{}
		}
	}
	spellings := EmailSpellings(emails)
	for _, sp := range spellings {
		if isClientEmailTombstoned(sp) {
			return ScopedImportOutcomeConflict, "tombstone_conflict", nil
		}
	}

	// Reject any existing canonical ClientRecord (attached, unattached, or same-node) in v1.
	for _, batch := range chunkStrings(spellings, sqlInChunk) {
		var count int64
		if err := tx.Model(&model.ClientRecord{}).
			Where("LOWER(email) IN ? OR email IN ?", batch, batch).
			Count(&count).Error; err != nil {
			return "", "", err
		}
		if count > 0 {
			return ScopedImportOutcomeConflict, "canonical_client_conflict", nil
		}
	}
	for _, batch := range chunkStrings(uniqueNonEmptyStrings(subIDs), sqlInChunk) {
		var count int64
		if err := tx.Model(&model.ClientRecord{}).Where("sub_id IN ?", batch).Count(&count).Error; err != nil {
			return "", "", err
		}
		if count > 0 {
			return ScopedImportOutcomeConflict, "sub_id_conflict", nil
		}
	}
	credMatch, credErr := hasForeignScopedCredentialMatch(tx, protocol, creds, credSet, nil)
	if credErr != nil {
		return "", "", credErr
	}
	if credMatch {
		return ScopedImportOutcomeConflict, "credential_conflict", nil
	}

	// Check ClientTraffic, node baselines, pending queues, and former-replica records.
	for _, check := range []struct {
		model  any
		reason string
	}{
		{&xray.ClientTraffic{}, "traffic_row_conflict"},
		{&model.NodeClientTraffic{}, "baseline_conflict"},
		{&model.NodePendingClientDelete{}, "pending_delete_overlap"},
		{&model.NodePendingReset{}, "pending_reset_overlap"},
		{&model.NodePendingDepletion{}, "pending_depletion_overlap"},
		{&model.NodePendingReplicaRetirement{}, "pending_retirement_overlap"},
		{&model.NodeClientReplica{}, "former_replica_overlap"},
	} {
		for _, batch := range chunkStrings(spellings, sqlInChunk) {
			var count int64
			if err := tx.Model(check.model).
				Where("LOWER(email) IN ? OR email IN ?", batch, batch).
				Count(&count).Error; err != nil {
				return "", "", err
			}
			if count > 0 {
				return ScopedImportOutcomeConflict, check.reason, nil
			}
		}
	}

	// Verify the off-writer legacy Settings scan is still exact using lightweight revision metadata.
	if preScan.untracked {
		return ScopedImportOutcomeDeferred, "concurrent_change", nil
	}
	var currentRevs []struct {
		ID               int
		SnapshotRevision string
	}
	if err := tx.Model(&model.Inbound{}).
		Select("id, snapshot_revision").
		Where("settings <> ''").
		Find(&currentRevs).Error; err != nil {
		return "", "", err
	}
	if len(currentRevs) != len(preScan.revisions) {
		return ScopedImportOutcomeDeferred, "concurrent_change", nil
	}
	for _, row := range currentRevs {
		if row.SnapshotRevision == "" || preScan.revisions[row.ID] != row.SnapshotRevision {
			return ScopedImportOutcomeDeferred, "concurrent_change", nil
		}
	}
	if preScan.malformed {
		return ScopedImportOutcomeDeferred, "malformed_settings", nil
	}
	if preScan.conflictReason != "" {
		return ScopedImportOutcomeConflict, preScan.conflictReason, nil
	}
	_ = nodeID
	return "", "", nil
}

func resolveAdoptedInboundUserID(tx *gorm.DB, nodeID int) int {
	var existingUserID int
	if err := tx.Model(&model.Inbound{}).Select("user_id").Where("node_id = ?", nodeID).Limit(1).Find(&existingUserID).Error; err == nil && existingUserID > 0 {
		return existingUserID
	}
	var u model.User
	if err := tx.Model(&model.User{}).Order("id asc").First(&u).Error; err == nil && u.Id > 0 {
		return u.Id
	}
	return 1
}
