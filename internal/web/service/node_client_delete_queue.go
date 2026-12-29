package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// inboundRowDeleteIdentities returns, per email, the identity each entry of one inbound
// row carries. Builds before #7852 stamped created_at per inbound, apart from the record.
func inboundRowDeleteIdentities(inboundID int, settings string, emails []string) map[string][]string {
	found := make(map[string][]string, len(emails))
	idx := inboundSettingsIdxCache.getOne(database.GetDB(), inboundID)
	if idx == nil || idx.raw != settings {
		if idx, _ = parseFastSettingsIndex(settings); idx == nil {
			return found
		}
	}
	for _, email := range emails {
		for _, position := range idx.findExactPositions(email) {
			span := idx.spans[position]
			var entry struct {
				CreatedAt int64  `json:"created_at"`
				SubID     string `json:"subId"`
			}
			if json.Unmarshal([]byte(idx.raw[span.start:span.end]), &entry) != nil {
				continue
			}
			row := model.ClientRecord{Email: email, CreatedAt: entry.CreatedAt, SubID: entry.SubID}
			if identity := row.ClientDeleteIdentity(); identity != "" && !slices.Contains(found[email], identity) {
				found[email] = append(found[email], identity)
			}
		}
	}
	return found
}

// nodeDeleteIdentities gathers the row identities of one delete request per node:
// the request detaches a node's inbounds one by one, and only the last one binds.
type nodeDeleteIdentities struct {
	mu     sync.Mutex
	byNode map[int]map[string][]string
}

// add records what one inbound row held and returns, for its emails, everything gathered so far.
func (g *nodeDeleteIdentities) add(nodeID int, emails []string, found map[string][]string) map[string][]string {
	if g == nil {
		return found
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byNode == nil {
		g.byNode = make(map[int]map[string][]string)
	}
	node := g.byNode[nodeID]
	if node == nil {
		node = make(map[string][]string, len(emails))
		g.byNode[nodeID] = node
	}
	gathered := make(map[string][]string, len(emails))
	for _, email := range emails {
		for _, identity := range found[email] {
			if !slices.Contains(node[email], identity) {
				node[email] = append(node[email], identity)
			}
		}
		gathered[email] = slices.Clone(node[email])
	}
	return gathered
}

func queueNodeClientDeletes(tx *gorm.DB, nodeID *int, emails []string, rowIdentities map[string][]string) ([]model.NodePendingClientDelete, error) {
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
	generation := uuid.NewString()
	queuedAt := time.Now().UnixMilli()
	rows := make([]model.NodePendingClientDelete, 0, len(emails))
	for _, email := range emails {
		client := clients[email]
		identity := client.ClientDeleteIdentity()
		var others []string
		for _, candidate := range rowIdentities[email] {
			if candidate != identity {
				others = append(others, candidate)
			}
		}
		rows = append(rows, model.NodePendingClientDelete{
			NodeId: *nodeID, Email: email, ClientId: client.Id, Generation: generation, Identity: identity,
			NodeIdentities: strings.Join(others, " "), QueuedAt: queuedAt,
		})
	}
	err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "node_id"}, {Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"client_id", "generation", "last_attempt_at", "identity", "node_identities", "remote_record", "remote_version", "queued_at", "recovery_state",
		}),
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
		Desired       bool
		RemoteRecord  *int
		RemoteVersion string
		RecoveryState string
	}
	result := sameNodeClientDelete(db, row).
		Select("EXISTS (" +
			"SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id " +
			"WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = node_pending_client_deletes.node_id) AS desired, " +
			"node_pending_client_deletes.remote_record, node_pending_client_deletes.remote_version, node_pending_client_deletes.recovery_state").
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
				binding, err := bindNodeClientDelete(ctx, db, remote, row)
				if err != nil || binding == nil {
					return applied, false, err
				}
				target.RemoteRecord, target.RemoteVersion = &binding.record, binding.version
			}
			applied, err = remote.DeleteBoundClient(ctx, row.Email, target.RemoteVersion, *target.RemoteRecord)
			if runtime.AnsweredByNode(err) {
				// Another record has the email now, so the node is asked anew whose it is.
				wasGone := *target.RemoteRecord == 0
				binding, bindErr := bindNodeClientDelete(ctx, db, remote, row)
				switch {
				case wasGone && errors.Is(bindErr, runtime.ErrNodeDeleteBindingMismatch):
					err = nil
				case bindErr != nil || binding == nil:
					return applied, false, bindErr
				default:
					applied, err = remote.DeleteBoundClient(ctx, row.Email, binding.version, binding.record)
				}
			}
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

type nodeClientDeleteBinding struct {
	record  int
	version string
}

// bindNodeClientDelete asks the node which of its records row means, 0 for none left, and keeps the answer.
// It is nil when row was superseded meanwhile.
func bindNodeClientDelete(ctx context.Context, db *gorm.DB, remote *runtime.Remote, row model.NodePendingClientDelete) (*nodeClientDeleteBinding, error) {
	identity, err := recoverQueuedDeleteIdentity(db, row)
	if err != nil {
		return nil, err
	}
	record, version, bindErr := remote.BindClientDelete(ctx, row.Email, identity)
	// The record's stamp is the earliest across every node; this node may hold its own.
	for _, candidate := range strings.Fields(row.NodeIdentities) {
		if !errors.Is(bindErr, runtime.ErrNodeDeleteBindingMismatch) {
			break
		}
		record, version, bindErr = remote.BindClientDelete(ctx, row.Email, candidate)
	}
	if bindErr != nil {
		if errors.Is(bindErr, runtime.ErrNodeDeleteOriginalUnknown) {
			bindErr = errors.Join(bindErr, quarantineNodeClientDelete(db, row, "original_identity_unavailable"))
		} else if errors.Is(bindErr, runtime.ErrNodeDeleteBindingMismatch) {
			bindErr = errors.Join(bindErr, quarantineNodeClientDelete(db, row, "receiver_identity_mismatch"))
		}
		return nil, bindErr
	}
	bound := sameNodeClientDelete(db, row).Updates(map[string]any{
		"identity": identity, "remote_record": record, "remote_version": version, "recovery_state": "",
	})
	if bound.Error != nil || bound.RowsAffected == 0 {
		return nil, bound.Error
	}
	return &nodeClientDeleteBinding{record, version}, nil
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

// nodeClientDeleteQuarantined marks a deletion only an operator or a node upgrade
// can settle. Retrying it changes nothing, so it must not hold the node's config sync.
func nodeClientDeleteQuarantined(err error) bool {
	return errors.Is(err, runtime.ErrNodeDeleteBindingMismatch) || errors.Is(err, runtime.ErrNodeDeleteOriginalUnknown) ||
		errors.Is(err, runtime.ErrMigratedDeleteNeedsBoundPeer) || errors.Is(err, runtime.ErrQuarantinedDeleteNeedsBoundPeer)
}

// deliverNodeClientDeletes sends one bounded page under the exclusive node turn.
// Its error means a deletion the master can still deliver is outstanding.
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
		if err == nil {
			continue
		}
		if nodeClientDeleteQuarantined(err) {
			if row.RecoveryState == "" {
				logger.Warningf("node client delete set aside: node_id=%d: %s", nodeID, runtime.ClientDeleteFailure(err))
			}
			continue
		}
		if firstErr == nil {
			firstErr = &nodeClientDeleteDeliveryError{cause: err}
		}
		if sendCtx.Err() != nil {
			break
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return pendingNodeClientDeletes(db, nodeID)
}

// pendingNodeClientDeletes reports the deliverable backlog as a cooldown and records
// when the whole queue, quarantined deletions included, is next due.
func pendingNodeClientDeletes(db *gorm.DB, nodeID int) error {
	generation := database.ConnectionGeneration()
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
	next := time.Unix(0, backlog.NextTurn)
	nodeClientDeleteProbes.publish(generation, nodeID, backlog.Remaining, next)
	if backlog.Remaining == 0 {
		return nil
	}
	var age int64
	if backlog.Oldest != 0 {
		age = max(time.Now().UnixMilli()-backlog.Oldest, 0)
	}
	logger.Debugf("node delete backlog: node_id=%d pending=%d quarantined=%d oldest_ms=%d", nodeID, backlog.Remaining, backlog.Quarantined, age)
	if backlog.Remaining == backlog.Quarantined {
		return nil
	}
	return &nodeClientDeleteCooldown{until: next}
}

// nodeClientDeleteProbeTimes lets a clean node's queue be probed on its own cadence
// without a query per tick while every queue is empty.
type nodeClientDeleteProbeTimes struct {
	mu         sync.Mutex
	generation uint64
	seeded     bool
	due        map[int]time.Time
}

var nodeClientDeleteProbes = &nodeClientDeleteProbeTimes{due: make(map[int]time.Time)}

func (p *nodeClientDeleteProbeTimes) publish(generation uint64, nodeID, remaining int, next time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.generation != generation {
		p.generation, p.seeded = generation, false
		clear(p.due)
	}
	if remaining == 0 {
		delete(p.due, nodeID)
		return
	}
	p.due[nodeID] = next
}

// NodeHasDueClientDeletes reports whether a queued deletion of the node is due for delivery.
func NodeHasDueClientDeletes(nodeID int, now time.Time) bool {
	p := nodeClientDeleteProbes
	generation := database.ConnectionGeneration()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.seeded || p.generation != generation {
		var queues []struct {
			NodeId   int
			NextTurn int64
		}
		if err := database.GetDB().Model(&model.NodePendingClientDelete{}).
			Select("node_id, MIN("+nodeDeleteRetryDue+") AS next_turn",
				nodeClientDeleteRetryDelay.Nanoseconds(), nodeClientDeleteProbeDelay.Nanoseconds()).
			Group("node_id").Scan(&queues).Error; err != nil {
			return false
		}
		if p.generation != generation {
			clear(p.due)
		}
		p.generation, p.seeded = generation, true
		for _, queue := range queues {
			p.due[queue.NodeId] = time.Unix(0, queue.NextTurn)
		}
	}
	next, queued := p.due[nodeID]
	return queued && !now.Before(next)
}

// DeliverScheduledNodeClientDeletes probes the queue of a clean node. A dirty node
// gets the same page from its reconciliation, before the inbound pushes.
func (s *InboundService) DeliverScheduledNodeClientDeletes(ctx context.Context, rt *runtime.Remote, nodeID int) error {
	turn := reserveNodeConfigTurn(nodeID, 0, nodeFullClientDelete)
	defer turn.release()
	if !turn.wait(ctx) {
		return ctx.Err()
	}
	db := database.GetDB()
	if err := checkNodeDeliveryPeer(ctx, db, rt, nodeID, turn.generation); err != nil {
		return err
	}
	fences, err := readNodeMoveFences(db.WithContext(ctx), nodeID)
	if err != nil {
		return err
	}
	return deliverNodeClientDeletes(ctx, nodeID, rt, fences)
}
