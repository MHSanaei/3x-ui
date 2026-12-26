package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type nodeDeleteIdentityKey struct {
	nodeID int
	email  string
}

// nodeDeleteProvenIdentity binds a pre-detach receiver-proven delete identity
// to the exact canonical record and node enrollment observed before detachment.
type nodeDeleteProvenIdentity struct {
	clientID      int
	canonicalTS   int64
	canonicalSub  string
	nodeGuid      string
	nodeCreatedAt int64
	identity      string
}

type nodeDeleteProvenMap map[nodeDeleteIdentityKey]nodeDeleteProvenIdentity

type provenSettingsEntry struct {
	Email     string `json:"email"`
	SubID     string `json:"subId"`
	CreatedAt int64  `json:"created_at"`
}

// extractSettingsEntriesForEmails reads only the requested emails from ib.Settings,
// reusing fastSettingsIndex so ordinary deletes avoid decoding the whole client list.
func extractSettingsEntriesForEmails(db *gorm.DB, ib *model.Inbound, emails []string) (map[string][]provenSettingsEntry, bool) {
	if len(emails) == 0 || ib.Settings == "" {
		return nil, true
	}
	idx := inboundSettingsIdxCache.getOne(database.GetDB(), ib.Id)
	if idx == nil || idx.raw != ib.Settings {
		if parsed, ok := parseFastSettingsIndex(ib.Settings); ok {
			idx = parsed
		} else {
			idx = nil
		}
	}
	if idx != nil {
		out := make(map[string][]provenSettingsEntry, len(emails))
		for _, email := range emails {
			for _, pos := range idx.findExactPositions(email) {
				sp := idx.spans[pos]
				var entry provenSettingsEntry
				if err := json.Unmarshal([]byte(idx.raw[sp.start:sp.end]), &entry); err != nil {
					return nil, false
				}
				if entry.Email == email {
					out[email] = append(out[email], entry)
				}
			}
		}
		return out, true
	}
	var doc struct {
		Clients []provenSettingsEntry `json:"clients"`
	}
	if err := json.Unmarshal([]byte(ib.Settings), &doc); err != nil {
		return nil, false
	}
	wanted := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		wanted[email] = struct{}{}
	}
	out := make(map[string][]provenSettingsEntry, len(emails))
	for _, entry := range doc.Clients {
		if _, ok := wanted[entry.Email]; ok {
			out[entry.Email] = append(out[entry.Email], entry)
		}
	}
	return out, true
}

// captureNodeDeleteProvenIdentities derives per-node fallback delete identities
// before detachment off the serialized writer from inbounds carrying NodeDeliveredFp.
func captureNodeDeleteProvenIdentities(db *gorm.DB, inboundSvc *InboundService, records map[string]*model.ClientRecord, inboundIDs []int) (nodeDeleteProvenMap, error) {
	if len(records) == 0 || len(inboundIDs) == 0 {
		return nil, nil
	}
	if inboundSvc == nil {
		inboundSvc = &InboundService{}
	}
	byID := make(map[int]*model.ClientRecord, len(records))
	clientIDs := make([]int, 0, len(records))
	for _, rec := range records {
		if rec == nil || rec.Id <= 0 || rec.Email == "" || rec.CreatedAt <= 0 {
			continue
		}
		if _, seen := byID[rec.Id]; !seen {
			byID[rec.Id] = rec
			clientIDs = append(clientIDs, rec.Id)
		}
	}
	if len(clientIDs) == 0 {
		return nil, nil
	}
	slices.Sort(clientIDs)

	var remoteNodeIDs []int
	for _, batch := range chunkInts(uniqueInts(inboundIDs), sqlInChunk) {
		var ids []int
		if err := db.Model(&model.Inbound{}).
			Where("id IN ? AND node_id IS NOT NULL", batch).
			Distinct().Pluck("node_id", &ids).Error; err != nil {
			return nil, err
		}
		remoteNodeIDs = append(remoteNodeIDs, ids...)
	}
	remoteNodeIDs = uniqueInts(remoteNodeIDs)
	if len(remoteNodeIDs) == 0 {
		return nil, nil
	}
	slices.Sort(remoteNodeIDs)

	type clientInboundLink struct {
		ClientID  int
		InboundID int
	}
	var links []clientInboundLink
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var rows []clientInboundLink
		if err := db.Table("client_inbounds").
			Select("client_inbounds.client_id, client_inbounds.inbound_id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("client_inbounds.client_id IN ? AND inbounds.node_id IN ?", batch, remoteNodeIDs).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		links = append(links, rows...)
	}
	if len(links) == 0 {
		return nil, nil
	}

	emailsByInbound := make(map[int][]string)
	for _, link := range links {
		if rec := byID[link.ClientID]; rec != nil {
			emailsByInbound[link.InboundID] = append(emailsByInbound[link.InboundID], rec.Email)
		}
	}
	linkedInboundIDs := slices.Sorted(maps.Keys(emailsByInbound))

	inboundsByID := make(map[int]model.Inbound, len(linkedInboundIDs))
	for _, batch := range chunkInts(linkedInboundIDs, sqlInChunk) {
		var rows []model.Inbound
		if err := db.Where("id IN ? AND node_id IS NOT NULL", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			inboundsByID[row.Id] = row
		}
	}
	if len(inboundsByID) == 0 {
		return nil, nil
	}

	type parsedNodeInbound struct {
		exact   bool
		byEmail map[string][]provenSettingsEntry
	}
	parsedEntries := make(map[int]map[string][]provenSettingsEntry, len(inboundsByID))
	driftedNodes := make(map[int]bool)
	for ibID, ib := range inboundsByID {
		if ib.NodeID == nil || ib.NodeDeliveredFp == "" {
			continue
		}
		emails := uniqueStrings(emailsByInbound[ibID])
		byEmail, ok := extractSettingsEntriesForEmails(db, &ib, emails)
		if !ok {
			continue
		}
		parsedEntries[ibID] = byEmail
		if driftedNodes[*ib.NodeID] {
			continue
		}
		for _, email := range emails {
			rec := records[email]
			if rec == nil {
				continue
			}
			for _, entry := range byEmail[email] {
				if (entry.CreatedAt > 0 && entry.CreatedAt != rec.CreatedAt) || entry.SubID != rec.SubID {
					driftedNodes[*ib.NodeID] = true
					break
				}
			}
			if driftedNodes[*ib.NodeID] {
				break
			}
		}
	}
	// Ordinary deletes without timestamp or SubID drift skip wire hashing and node reads.
	if len(driftedNodes) == 0 {
		return nil, nil
	}

	driftedNodeIDs := slices.Sorted(maps.Keys(driftedNodes))
	nodesByID := make(map[int]model.Node, len(driftedNodeIDs))
	for _, batch := range chunkInts(driftedNodeIDs, sqlInChunk) {
		var rows []model.Node
		if err := db.Select("id", "guid", "created_at").Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			nodesByID[row.Id] = row
		}
	}

	ctx := db.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	deliveredInbounds := make(map[int]parsedNodeInbound, len(parsedEntries))
	for ibID, byEmail := range parsedEntries {
		ib := inboundsByID[ibID]
		if ib.NodeID == nil || !driftedNodes[*ib.NodeID] {
			continue
		}
		if err := inboundmove.CheckInboundFence(ctx, db, ib.Id); errors.Is(err, inboundmove.ErrReserved) {
			continue
		} else if err != nil {
			return nil, err
		}
		exact := false
		if built, err := inboundSvc.buildInboundForNodePush(db, &ib); err == nil {
			exact = runtime.InboundWireFingerprint(built, *ib.NodeID) == ib.NodeDeliveredFp
		}
		deliveredInbounds[ibID] = parsedNodeInbound{exact: exact, byEmail: byEmail}
	}
	if len(deliveredInbounds) == 0 {
		return nil, nil
	}

	type nodeClientProjection struct {
		rec               *model.ClientRecord
		exactMinCreatedAt int64
		dirtyMinCreatedAt int64
		exactSub          string
		exactSubAmbiguous bool
		dirtySubMismatch  bool
		invalidTS         bool
		hasNonExact       bool
	}
	projections := make(map[nodeDeleteIdentityKey]*nodeClientProjection)
	for _, link := range links {
		rec := byID[link.ClientID]
		ib, ok := inboundsByID[link.InboundID]
		if rec == nil || !ok || ib.NodeID == nil || !driftedNodes[*ib.NodeID] {
			continue
		}
		key := nodeDeleteIdentityKey{nodeID: *ib.NodeID, email: rec.Email}
		proj := projections[key]
		if proj == nil {
			proj = &nodeClientProjection{rec: rec}
			projections[key] = proj
		}
		parsed, delivered := deliveredInbounds[ib.Id]
		if !delivered {
			proj.hasNonExact = true
			continue
		}
		entries := parsed.byEmail[rec.Email]
		if len(entries) == 0 {
			proj.hasNonExact = true
			continue
		}
		if !parsed.exact {
			proj.hasNonExact = true
		}
		for _, entry := range entries {
			if parsed.exact {
				if entry.SubID == "" {
					proj.exactSubAmbiguous = true
				} else if proj.exactSub == "" {
					proj.exactSub = entry.SubID
				} else if proj.exactSub != entry.SubID {
					proj.exactSubAmbiguous = true
				}
			} else if entry.SubID != rec.SubID {
				proj.dirtySubMismatch = true
			}
			if entry.CreatedAt <= 0 {
				continue
			}
			if entry.CreatedAt < rec.CreatedAt {
				proj.invalidTS = true
				continue
			}
			if parsed.exact {
				if proj.exactMinCreatedAt == 0 || entry.CreatedAt < proj.exactMinCreatedAt {
					proj.exactMinCreatedAt = entry.CreatedAt
				}
			} else {
				if proj.dirtyMinCreatedAt == 0 || entry.CreatedAt < proj.dirtyMinCreatedAt {
					proj.dirtyMinCreatedAt = entry.CreatedAt
				}
			}
		}
	}

	var out nodeDeleteProvenMap
	for key, proj := range projections {
		if proj.invalidTS {
			continue
		}
		node, ok := nodesByID[key.nodeID]
		if !ok {
			continue
		}
		var provenTS int64
		var provenSub string
		switch {
		case proj.exactMinCreatedAt > 0 && !proj.exactSubAmbiguous && proj.exactSub == proj.rec.SubID:
			provenTS = proj.exactMinCreatedAt
			provenSub = proj.rec.SubID
		case proj.exactMinCreatedAt > 0 && !proj.exactSubAmbiguous && !proj.hasNonExact && proj.exactSub != "":
			provenTS = proj.exactMinCreatedAt
			provenSub = proj.exactSub
		case proj.exactMinCreatedAt == 0 && proj.dirtyMinCreatedAt > proj.rec.CreatedAt && !proj.dirtySubMismatch:
			provenTS = proj.dirtyMinCreatedAt
			provenSub = proj.rec.SubID
		default:
			continue
		}
		provenID := (&model.ClientRecord{
			Email:     proj.rec.Email,
			CreatedAt: provenTS,
			SubID:     provenSub,
		}).ClientDeleteIdentity()
		if provenID == "" || provenID == proj.rec.ClientDeleteIdentity() {
			continue
		}
		if out == nil {
			out = make(nodeDeleteProvenMap)
		}
		out[key] = nodeDeleteProvenIdentity{
			clientID:      proj.rec.Id,
			canonicalTS:   proj.rec.CreatedAt,
			canonicalSub:  proj.rec.SubID,
			nodeGuid:      node.Guid,
			nodeCreatedAt: node.CreatedAt,
			identity:      provenID,
		}
	}
	return out, nil
}

func queueNodeClientDeletes(tx *gorm.DB, nodeID *int, emails []string, proven ...nodeDeleteProvenMap) ([]model.NodePendingClientDelete, error) {
	if nodeID == nil || len(emails) == 0 {
		return nil, nil
	}
	clients := make(map[string]model.ClientRecord, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var records []model.ClientRecord
		if err := tx.Select("id", "email", "created_at", "sub_id").
			Where("email IN ?", batch).Find(&records).Error; err != nil {
			return nil, err
		}
		for _, record := range records {
			clients[record.Email] = record
		}
	}
	var provenMap nodeDeleteProvenMap
	if len(proven) > 0 {
		provenMap = proven[0]
	}
	var node model.Node
	nodeOK := false
	if len(provenMap) > 0 {
		err := tx.Select("id", "guid", "created_at").Where("id = ?", *nodeID).Take(&node).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		nodeOK = err == nil
	}
	generation := uuid.NewString()
	queuedAt := time.Now().UnixMilli()
	rows := make([]model.NodePendingClientDelete, 0, len(emails))
	for _, email := range emails {
		client := clients[email]
		identity := client.ClientDeleteIdentity()
		fallbackIdentity := ""
		if nodeOK && identity != "" {
			if p, ok := provenMap[nodeDeleteIdentityKey{nodeID: *nodeID, email: email}]; ok &&
				p.identity != "" && p.identity != identity &&
				client.Id == p.clientID &&
				client.CreatedAt == p.canonicalTS &&
				client.SubID == p.canonicalSub &&
				node.Guid == p.nodeGuid &&
				node.CreatedAt == p.nodeCreatedAt {
				fallbackIdentity = p.identity
			}
		}
		rows = append(rows, model.NodePendingClientDelete{
			NodeId: *nodeID, Email: email, ClientId: client.Id, Generation: generation,
			Identity: identity, FallbackIdentity: fallbackIdentity, QueuedAt: queuedAt,
		})
	}
	err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "node_id"}, {Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{"client_id", "generation", "last_attempt_at", "identity", "fallback_identity", "remote_record", "remote_version", "queued_at", "recovery_state"}),
	}).CreateInBatches(rows, 200).Error
	if err != nil {
		return nil, err
	}
	if err := database.ClearNodeClientReplicasForFullDeleteTx(tx, *nodeID, emails); err != nil {
		return nil, err
	}
	return rows, nil
}

func sameNodeClientDelete(db *gorm.DB, row model.NodePendingClientDelete) *gorm.DB {
	return db.Model(&model.NodePendingClientDelete{}).
		Where("node_pending_client_deletes.node_id = ? AND node_pending_client_deletes.email = ? AND node_pending_client_deletes.generation = ?",
			row.NodeId, row.Email, row.Generation)
}

// applyNodeClientDelete runs under the node-wide turn. Later attached clients
// push after this turn or are restored by the dirty generation on reconcile.
func applyNodeClientDelete(ctx context.Context, rt runtime.Runtime, row model.NodePendingClientDelete) (runtime.ClientApplyResult, bool, error) {
	db := database.GetDB().WithContext(ctx)
	var target struct {
		Desired          bool
		FallbackIdentity string
		RemoteRecord     *int
		RemoteVersion    string
		RecoveryState    string
	}
	result := sameNodeClientDelete(db, row).
		Select("EXISTS (" +
			"SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id " +
			"WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = node_pending_client_deletes.node_id) AS desired, " +
			"node_pending_client_deletes.fallback_identity, node_pending_client_deletes.remote_record, node_pending_client_deletes.remote_version, node_pending_client_deletes.recovery_state").
		Joins("LEFT JOIN clients ON clients.email = node_pending_client_deletes.email").
		Limit(1).Scan(&target)
	if result.Error != nil || result.RowsAffected == 0 {
		return runtime.ClientApplyResult{}, false, result.Error
	}
	// Only a desired attachment on this node supersedes its pending delete.
	// Recreating the email elsewhere must not leave the old node record behind.
	var applied runtime.ClientApplyResult
	if !target.Desired {
		var err error
		remote, isRemote := rt.(*runtime.Remote)
		bound := target.RemoteRecord != nil
		if isRemote && !bound {
			bound, err = remote.SupportsBoundClientDelete(ctx)
			if err != nil {
				return applied, false, err
			}
		}
		if isRemote && bound {
			if target.RemoteRecord == nil {
				identity, err := recoverQueuedDeleteIdentity(db, row)
				if err != nil {
					return applied, false, err
				}
				record, version, bindErr := remote.BindClientDelete(ctx, row.Email, identity)
				if errors.Is(bindErr, runtime.ErrNodeDeleteBindingMismatch) &&
					identity != "" && target.FallbackIdentity != "" && target.FallbackIdentity != identity {
					record, version, bindErr = remote.BindClientDelete(ctx, row.Email, target.FallbackIdentity)
					if bindErr == nil {
						identity = target.FallbackIdentity
					}
				}
				if bindErr != nil {
					if errors.Is(bindErr, runtime.ErrNodeDeleteOriginalUnknown) {
						bindErr = errors.Join(bindErr, quarantineNodeClientDelete(db, row, "original_identity_unavailable"))
					} else if errors.Is(bindErr, runtime.ErrNodeDeleteBindingMismatch) {
						bindErr = errors.Join(bindErr, quarantineNodeClientDelete(db, row, "receiver_identity_mismatch"))
					}
					return applied, false, bindErr
				}
				bound := sameNodeClientDelete(db, row).Updates(map[string]any{
					"identity": identity, "fallback_identity": "", "remote_record": record, "remote_version": version, "recovery_state": "",
				})
				if bound.Error != nil || bound.RowsAffected == 0 {
					return applied, false, bound.Error
				}
				target.RemoteRecord = &record
				target.RemoteVersion = version
			}
			applied, err = remote.DeleteBoundClient(ctx, row.Email, target.RemoteVersion, *target.RemoteRecord)
		} else if target.RecoveryState != "" {
			if row.QueuedAt == 0 && row.Identity == "" {
				return applied, false, runtime.ErrMigratedDeleteNeedsBoundPeer
			}
			return applied, false, runtime.ErrQuarantinedDeleteNeedsBoundPeer
		} else if row.QueuedAt == 0 && row.Identity == "" {
			return applied, false, errors.Join(runtime.ErrMigratedDeleteNeedsBoundPeer, quarantineNodeClientDelete(db, row, "bound_peer_required"))
		} else if isRemote {
			applied, err = remote.DeleteLegacyClient(ctx, row.Email)
		} else {
			applied, err = rt.DeleteClient(ctx, row.Email)
		}
		if err != nil {
			return applied, false, err
		}
		if applied.DownstreamPending {
			return applied, true, nil
		}
	}
	return applied, !target.Desired, sameNodeClientDelete(db, row).Delete(&model.NodePendingClientDelete{}).Error
}

// Only the original local primary key can supply evidence for a migrated row.
func recoverQueuedDeleteIdentity(db *gorm.DB, row model.NodePendingClientDelete) (string, error) {
	if row.Identity != "" || row.QueuedAt != 0 || row.ClientId <= 0 {
		return row.Identity, nil
	}
	var original model.ClientRecord
	err := db.Select("id", "email", "created_at", "sub_id").Where("id = ? AND email = ?", row.ClientId, row.Email).Take(&original).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	return original.ClientDeleteIdentity(), err
}

func quarantineNodeClientDelete(db *gorm.DB, row model.NodePendingClientDelete, state string) error {
	return sameNodeClientDelete(db, row).Update("recovery_state", state).Error
}

const (
	nodeClientDeletePage       = 200
	nodeClientDeleteRetryDelay = 30 * time.Second
	nodeClientDeleteProbeDelay = 5 * time.Minute
)

const nodeDeleteRetryDue = "last_attempt_at + CASE WHEN recovery_state = '' THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END"

var ErrNodeClientDeleteCoolingDown = errors.New("node client deletes awaiting the next retry window")

type nodeClientDeleteCooldown struct{ until time.Time }

func (e *nodeClientDeleteCooldown) Error() string { return ErrNodeClientDeleteCoolingDown.Error() }
func (e *nodeClientDeleteCooldown) Unwrap() error { return ErrNodeClientDeleteCoolingDown }

type nodeClientDeleteDeliveryError struct{ cause error }

func (e *nodeClientDeleteDeliveryError) Error() string {
	return "deliver node client deletes: " + runtime.ClientDeleteFailure(e.cause)
}

func (e *nodeClientDeleteDeliveryError) Unwrap() error { return e.cause }

// NodeClientDeleteRetryAt returns a deferral only if no independent failure was joined with it.
func NodeClientDeleteRetryAt(err error) time.Time {
	var cooldown *nodeClientDeleteCooldown
	if OnlyNodeClientDeleteCoolingDown(err) && errors.As(err, &cooldown) {
		return cooldown.until
	}
	return time.Time{}
}

// OnlyNodeClientDeleteCoolingDown excludes independent failures joined by reconciliation.
func OnlyNodeClientDeleteCoolingDown(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !OnlyNodeClientDeleteCoolingDown(cause) {
				return false
			}
		}
		return len(causes) != 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return OnlyNodeClientDeleteCoolingDown(cause)
	}
	return errors.Is(err, ErrNodeClientDeleteCoolingDown)
}

// Reconciliation holds the exclusive node turn while delivering one bounded
// page. A failed page keeps the node dirty so snapshots cannot readopt clients.
func deliverNodeClientDeletes(ctx context.Context, nodeID int, rt runtime.Runtime, fences nodeMoveFences) error {
	db := database.GetDB().WithContext(ctx)
	var rows []model.NodePendingClientDelete
	now := time.Now()
	eligible := db.Where("node_id = ? AND last_attempt_at <= ? AND (recovery_state = '' OR last_attempt_at <= ?)", nodeID,
		now.Add(-nodeClientDeleteRetryDelay).UnixNano(), now.Add(-nodeClientDeleteProbeDelay).UnixNano())
	if len(fences.inbounds) > 0 {
		eligible = eligible.Where("LOWER(email) NOT IN (?)", fences.clientMemberships(db).Select("LOWER(client.email)"))
	}
	if err := eligible.Order("last_attempt_at, email").
		Limit(nodeClientDeletePage).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return pendingNodeClientDeletes(db, nodeID)
	}
	sendCtx, cancel := context.WithTimeout(ctx, nodeClientPushTimeout)
	defer cancel()
	var firstErr error
	for _, row := range rows {
		if err := sendCtx.Err(); err != nil {
			return errors.Join(firstErr, err)
		}
		// Record the turn before the RPC so a timed-out reply still has a retry window.
		if err := sameNodeClientDelete(db, row).Update("last_attempt_at", time.Now().UnixNano()).Error; err != nil {
			return errors.Join(firstErr, err)
		}
		applied, _, err := applyNodeClientDelete(sendCtx, rt, row)
		if applied.DownstreamPending && err == nil {
			err = applied.DeletePendingReason
		}
		if err != nil {
			if firstErr == nil {
				firstErr = &nodeClientDeleteDeliveryError{cause: err}
			}
			if sendCtx.Err() != nil {
				break
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return pendingNodeClientDeletes(db, nodeID)
}

func pendingNodeClientDeletes(db *gorm.DB, nodeID int) error {
	var backlog struct {
		Remaining   int
		Quarantined int
		Oldest      int64
		NextTurn    int64
	}
	if err := db.Model(&model.NodePendingClientDelete{}).Where("node_id = ?", nodeID).
		Select("COUNT(*) AS remaining, COUNT(*) FILTER (WHERE recovery_state <> '') AS quarantined, "+
			"COALESCE(MIN(NULLIF(queued_at, 0)), 0) AS oldest, COALESCE(MIN("+nodeDeleteRetryDue+"), 0) AS next_turn",
			nodeClientDeleteRetryDelay.Nanoseconds(), nodeClientDeleteProbeDelay.Nanoseconds()).
		Scan(&backlog).Error; err != nil {
		return err
	}
	if backlog.Remaining != 0 {
		var age int64
		if backlog.Oldest != 0 {
			age = max(time.Now().UnixMilli()-backlog.Oldest, 0)
		}
		logger.Debugf("node delete backlog: node_id=%d pending=%d quarantined=%d oldest_ms=%d", nodeID, backlog.Remaining, backlog.Quarantined, age)
		return &nodeClientDeleteCooldown{until: time.Unix(0, backlog.NextTurn)}
	}
	return nil
}
