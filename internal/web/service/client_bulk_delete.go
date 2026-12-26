package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// BulkDeleteResult counts committed final deletions. A skipped client can have
// had some of its original inbound links detached successfully.
type BulkDeleteResult struct {
	ClientNodeApplyResponse
	SkippedCount    int                `json:"skippedCount,omitempty" example:"0"`
	Deleted         int                `json:"deleted"`
	Skipped         []BulkDeleteReport `json:"skipped,omitempty"`
	CommittedDetach bool               `json:"-"`
}

type BulkDeleteReport struct {
	Email  string `json:"email"`
	Reason string `json:"reason"`
}

func (s *ClientService) BulkDelete(inboundSvc *InboundService, emails []string, keepTraffic bool) (BulkDeleteResult, bool, error) {
	return s.bulkDelete(inboundSvc, emails, nil, keepTraffic)
}

func (s *ClientService) BulkDeleteGroup(inboundSvc *InboundService, scope *GroupBulkScope, keepTraffic bool) (BulkDeleteResult, bool, error) {
	return s.bulkDelete(inboundSvc, scope.emails, scope, keepTraffic)
}

var errBulkDeleteChanged = errors.New("client or membership changed during bulk deletion; reload it and retry")

type bulkDeletePlan struct {
	generation uint64
	scope      *GroupBulkScope
	// Only the serialized writer advances revisions, after this request's own commits.
	targets map[string]clientRecordVersion
	links   map[int]map[string]string
	proven  nodeDeleteProvenMap
}

func (p *bulkDeletePlan) staleReason() string {
	if p.scope != nil {
		return p.scope.skipReason()
	}
	return errBulkDeleteChanged.Error()
}

func (p *bulkDeletePlan) load(tx *gorm.DB, emails []string) (map[string]*model.ClientRecord, error) {
	if p.generation != database.ConnectionGeneration() {
		return nil, ErrDatabaseRestoring
	}
	ids := make([]int, 0, len(emails))
	for _, email := range emails {
		ids = append(ids, p.targets[email].ID)
	}
	slices.Sort(ids)
	matches := make(map[string]*model.ClientRecord, len(ids))
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []model.ClientRecord
		q := tx.Select("id", "email", "snapshot_revision", "sub_id", "group_name").
			Where("id IN ?", batch).Order("id")
		if tx.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Find(&rows).Error; err != nil {
			return nil, err
		}
		for i := range rows {
			matches[rows[i].Email] = &rows[i]
		}
	}
	return matches, nil
}

func (p *bulkDeletePlan) matches(row *model.ClientRecord) bool {
	return row != nil && row.SnapshotRevision != "" && p.targets[row.Email] == bulkDeleteVersion(row) &&
		(p.scope == nil || row.Group == p.scope.group)
}

func bulkDeleteVersion(row *model.ClientRecord) clientRecordVersion {
	return clientRecordVersion{ID: row.Id, Email: row.Email, SnapshotRevision: row.SnapshotRevision}
}

func (s *ClientService) bulkDelete(inboundSvc *InboundService, emails []string, scope *GroupBulkScope, keepTraffic bool) (BulkDeleteResult, bool, error) {
	result := BulkDeleteResult{}
	emails = trimmedUniqueEmails(emails)
	if len(emails) == 0 {
		return result, false, nil
	}
	plan := bulkDeletePlan{
		generation: database.ConnectionGeneration(), scope: scope,
		targets: make(map[string]clientRecordVersion), links: make(map[int]map[string]string),
	}
	skipped := make(map[string]string)
	emailsByInbound := make(map[int][]string)
	var remoteInboundIDs []int
	var matched map[string]*model.ClientRecord
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if plan.generation != database.ConnectionGeneration() || scope != nil && scope.deleteGeneration != plan.generation {
			return ErrDatabaseRestoring
		}
		identity := tx.Select("id", "email", "snapshot_revision", "group_name", "created_at", "sub_id").Session(&gorm.Session{})
		records, err := scope.records(identity, emails, false)
		if err != nil {
			return err
		}
		byID := make(map[int]string, len(records))
		matched = make(map[string]*model.ClientRecord, len(records))
		ids := make([]int, 0, len(records))
		for _, email := range emails {
			row := records[email]
			switch {
			case row == nil:
				skipped[email] = scope.skipReason()
			case row.SnapshotRevision == "" || scope != nil && scope.deleteRevisions[email] != row.SnapshotRevision:
				skipped[email] = plan.staleReason()
			default:
				ids = append(ids, row.Id)
				byID[row.Id] = email
				matched[email] = row
				plan.targets[email] = bulkDeleteVersion(row)
			}
		}
		for _, batch := range chunkInts(ids, sqlInChunk) {
			var links []model.ClientInbound
			if err := tx.Select("client_id", "inbound_id", "incarnation").Where("client_id IN ?", batch).Find(&links).Error; err != nil {
				return err
			}
			for _, link := range links {
				email := byID[link.ClientId]
				if plan.links[link.InboundId] == nil {
					plan.links[link.InboundId] = make(map[string]string)
				}
				plan.links[link.InboundId][email] = link.Incarnation
				emailsByInbound[link.InboundId] = append(emailsByInbound[link.InboundId], email)
			}
		}
		for _, batch := range chunkInts(sortedInboundIds(emailsByInbound), sqlInChunk) {
			var remoteIDs []int
			if err := tx.Model(&model.Inbound{}).Where("id IN ? AND node_id IS NOT NULL", batch).Pluck("id", &remoteIDs).Error; err != nil {
				return err
			}
			remoteInboundIDs = append(remoteInboundIDs, remoteIDs...)
		}
		return nil
	}); err != nil {
		return result, false, err
	}
	if len(remoteInboundIDs) > 0 {
		if end, allowed := BeginDatabaseWork(); allowed {
			if plan.generation == database.ConnectionGeneration() {
				proven, pErr := captureNodeDeleteProvenIdentities(database.GetDB(), inboundSvc, matched, remoteInboundIDs)
				if pErr != nil && plan.generation == database.ConnectionGeneration() {
					end()
					return result, false, pErr
				}
				plan.proven = proven
			}
			end()
		}
	}

	needRestart := false
	inboundIDs := sortedInboundIds(emailsByInbound)
	parts, panics := fanoutClientInboundResults(inboundIDs, inboundFanoutConcurrency, func(i int) bulkInboundDeleteResult {
		id := inboundIDs[i]
		return s.bulkDelInboundClients(inboundSvc, id, emailsByInbound[id], &plan)
	})
	for i, part := range parts {
		if panics[i] != nil {
			needRestart = true
			for _, email := range emailsByInbound[inboundIDs[i]] {
				if _, exists := skipped[email]; !exists {
					skipped[email] = panics[i].Error()
				}
			}
			continue
		}
		needRestart = needRestart || part.needRestart
		result.CommittedDetach = result.CommittedDetach || part.committed
		for email, reason := range part.perEmailSkipped {
			if _, exists := skipped[email]; !exists {
				skipped[email] = reason
			}
		}
	}

	var candidates []string
	for _, email := range emails {
		if _, failed := skipped[email]; !failed {
			candidates = append(candidates, email)
		}
	}
	deleted, err := plan.finalize(candidates, keepTraffic, skipped)
	if err != nil {
		for _, email := range candidates {
			if _, exists := skipped[email]; !exists {
				skipped[email] = err.Error()
			}
		}
	}
	result.Deleted = deleted
	for _, email := range emails {
		if reason, exists := skipped[email]; exists {
			result.Skipped = append(result.Skipped, BulkDeleteReport{Email: email, Reason: reason})
		}
	}
	result.SkippedCount = len(result.Skipped)
	return result, needRestart, err
}

func (p *bulkDeletePlan) finalize(candidates []string, keepTraffic bool, skipped map[string]string) (int, error) {
	if len(candidates) == 0 {
		return 0, nil
	}
	var deletedEmails []string
	var promotedReplicaNodes []int
	err := runSerializedTxThen(func(tx *gorm.DB) error {
		records, err := p.load(tx, candidates)
		if err != nil {
			return err
		}
		ids := make([]int, 0, len(records))
		for _, email := range candidates {
			if p.matches(records[email]) {
				ids = append(ids, records[email].Id)
			} else {
				skipped[email] = p.staleReason()
			}
		}
		// PostgreSQL may have waited on the parent after an independent insert
		// obtained KEY SHARE. Read links in a new statement after taking the locks.
		linked, err := linkedBulkDeleteClients(tx, ids)
		if err != nil {
			return err
		}
		ids = ids[:0]
		var subIDs []string
		for _, email := range candidates {
			if _, failed := skipped[email]; failed {
				continue
			}
			row := records[email]
			if linked[row.Id] {
				skipped[email] = p.staleReason()
				continue
			}
			ids = append(ids, row.Id)
			deletedEmails = append(deletedEmails, email)
			if subID := strings.TrimSpace(row.SubID); subID != "" {
				subIDs = append(subIDs, subID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		promotedReplicaNodes, err = promoteClientReplicaRetirementsTx(tx, ids)
		if err != nil {
			return err
		}
		if err := adjustGroupBaselinesForRemovedTraffic(tx, deletedEmails); err != nil {
			return err
		}
		for _, batch := range chunkInts(ids, sqlInChunk) {
			result := tx.Where("id IN ?", batch).Where(noClientMembership).Delete(&model.ClientRecord{})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(batch)) {
				return errBulkDeleteChanged
			}
			if err := tx.Where("client_id IN ?", batch).Delete(&model.ClientExternalLink{}).Error; err != nil {
				return err
			}
		}
		if err := deleteUnownedOrphanHWIDs(tx, subIDs); err != nil {
			return err
		}
		if keepTraffic {
			return nil
		}
		return deleteFinalOrphanTraffic(tx, deletedEmails)
	}, func() {
		tombstoneClientEmails(deletedEmails)
		NotifyReplicaRetirementsPending(promotedReplicaNodes...)
	})
	if err != nil {
		return 0, err
	}
	if len(deletedEmails) != 0 {
		InvalidateSubData()
	}
	return len(deletedEmails), nil
}

type bulkInboundDeleteResult struct {
	perEmailSkipped map[string]string
	needRestart     bool
	committed       bool
}

func (s *ClientService) bulkDelInboundClients(inboundSvc *InboundService, inboundID int, emails []string, plan *bulkDeletePlan) bulkInboundDeleteResult {
	res := bulkInboundDeleteResult{perEmailSkipped: make(map[string]string)}
	fail := func(err error) bulkInboundDeleteResult {
		for _, email := range emails {
			if _, skipped := res.perEmailSkipped[email]; !skipped {
				res.perEmailSkipped[email] = err.Error()
			}
		}
		return res
	}
	mutation := beginInboundClientMutation(inboundID)
	defer mutation.close()
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return fail(ErrDatabaseRestoring)
	}
	defer end()
	inbound, err := inboundSvc.GetInbound(inboundID)
	if err != nil {
		return fail(err)
	}

	var pending []model.NodePendingClientDelete
	var removeEmails []string
	var next map[string]*model.ClientRecord
	err = mutation.commitThen(inbound, nodeFullClientDelete, func(tx *gorm.DB) error {
		records, err := plan.load(tx, emails)
		if err != nil {
			return err
		}
		ids := make([]int, 0, len(records))
		for _, email := range emails {
			if plan.matches(records[email]) {
				ids = append(ids, records[email].Id)
			}
		}
		slices.Sort(ids)
		links := make(map[int]string, len(ids))
		for _, batch := range chunkInts(ids, sqlInChunk) {
			var rows []model.ClientInbound
			q := tx.Select("client_id", "incarnation").Where("inbound_id = ? AND client_id IN ?", inboundID, batch).Order("client_id")
			if tx.Name() == database.DialectPostgres {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			if err := q.Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				links[row.ClientId] = row.Incarnation
			}
		}
		var detach []string
		wanted := make(map[string]struct{})
		for _, email := range emails {
			row := records[email]
			if !plan.matches(row) || links[row.Id] == "" || links[row.Id] != plan.links[inboundID][email] {
				res.perEmailSkipped[email] = plan.staleReason()
				continue
			}
			detach = append(detach, email)
			wanted[email] = struct{}{}
		}
		if len(detach) == 0 {
			return errBulkDeleteChanged
		}
		var raw string
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inboundID).Pluck("settings", &raw).Error; err != nil {
			return err
		}
		inbound.Settings, removeEmails, err = bulkRemoveClientSettings(tx, inbound, raw, wanted)
		if err != nil {
			return err
		}
		if inbound.Settings != raw {
			if err := commitInboundSettingsDirectWithIdx(tx, inboundID, inbound.Settings, nil); err != nil {
				return err
			}
		}
		if err := s.ApplyInboundClientDelta(tx, inboundID, nil, detach); err != nil {
			return err
		}
		slices.Sort(detach)
		pending, err = queueNodeClientDeletes(tx, inbound.NodeID, detach, plan.proven)
		if err != nil {
			return err
		}
		// Detaching a link can change the effective flow on the canonical row.
		// Advance only to revisions observed in this mutation's own transaction.
		next, err = plan.load(tx, detach)
		return err
	}, func() {
		for email, row := range next {
			plan.targets[email] = bulkDeleteVersion(row)
		}
	})
	if err != nil {
		if !errors.Is(err, errBulkDeleteChanged) && !errors.Is(err, ErrDatabaseRestoring) {
			s.recordClientNodeFailure(inbound.NodeID, &err)
		}
		return fail(err)
	}
	res.committed = true
	InvalidateSubData()

	// The per-node dirty generation and pending-delete ticket protect the
	// committed detach during delivery. Only a final delete tombstones the email.
	if inbound.NodeID == nil {
		if len(removeEmails) > 0 {
			rt, err := inboundSvc.runtimeFor(inbound)
			if err != nil {
				noteLocalXrayRevocation(inbound)
				res.needRestart = true
			} else {
				removed, restart := localBatchRemoveUsers(rt, inbound, removeEmails)
				res.needRestart = restart || removed && endDroppedClientSessions(inbound)
			}
		}
		return res
	}
	if len(pending) == 0 || len(pending) > nodeBulkPushThreshold {
		s.recordClientNodeDeferred(inbound.NodeID)
		return res
	}
	rt, push, _, err := inboundSvc.nodePushPlan(inbound)
	if err != nil {
		logger.Warning("BulkDelete: node runtime lookup after commit failed:", err)
	} else if push {
		mutation.push(s, rt, inbound, func(ctx context.Context, batch *nodeClientBatch) bool {
			complete := true
			for _, row := range pending {
				result, attempted, err := applyNodeClientDelete(ctx, rt, row)
				if !batch.acknowledge(result, err) {
					return false
				}
				complete = complete && attempted
			}
			return complete
		})
	}
	if err != nil || !push {
		s.recordClientNodeDeferred(inbound.NodeID)
	}
	return res
}

// Capture which enabled runtime users still need removing while their traffic
// and the settings being detached are both available in the transaction.
func bulkRemoveClientSettings(tx *gorm.DB, inbound *model.Inbound, raw string, wanted map[string]struct{}) (string, []string, error) {
	var enabled []string
	// The membership check proved only these targets. Skip the optional
	// orphan sweep, which would scan all other settings clients under the writer.
	settings, removed, fast := removeClientsFast(nil, inbound.Id, raw, wanted)
	if fast {
		for _, client := range removed {
			if client.enable {
				enabled = append(enabled, client.email)
			}
		}
	} else {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return "", nil, err
		}
		clients, _ := parsed["clients"].([]any)
		kept := make([]any, 0, len(clients))
		for _, entry := range clients {
			client, email := clientEntryEmail(entry)
			if _, drop := wanted[email]; !drop {
				kept = append(kept, entry)
			} else if on, _ := client["enable"].(bool); on {
				enabled = append(enabled, email)
			}
		}
		if kept == nil {
			kept = []any{}
		}
		parsed["clients"] = kept
		data, err := json.MarshalIndent(parsed, "", "  ")
		if err != nil {
			return "", nil, err
		}
		settings = string(data)
	}
	var remove []string
	if inbound.NodeID == nil {
		for _, batch := range chunkStrings(trimmedUniqueEmails(enabled), sqlInChunk) {
			var active []string
			if err := tx.Model(&xray.ClientTraffic{}).Where("email IN ? AND enable = ?", batch, true).Pluck("email", &active).Error; err != nil {
				return "", nil, err
			}
			remove = append(remove, active...)
		}
	}
	return settings, remove, nil
}
