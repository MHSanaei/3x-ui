package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

const (
	depletionDeliveryPage         = 1024
	depletionRetryInterval        = 5 * time.Second
	depletionBusyRetryInterval    = 15 * time.Second
	depletionBusyRetryOffset      = depletionBusyRetryInterval - depletionRetryInterval
	depletionPendingRetryInterval = 30 * time.Second
	depletionPendingRetryOffset   = depletionPendingRetryInterval - depletionRetryInterval
)

var (
	remoteDepletionDispatch     atomic.Pointer[chan struct{}]
	deferredDepletionNodes      sync.Map
	errLegacyDepletionUncertain = errors.New("legacy depletion cutoff is unconfirmed; upgrade the receiver to verify it")
)

func depletionNodeBinding(n *model.Node, auth string) string {
	fields := []any{
		n.Id, n.CreatedAt, n.Scheme, n.Address, n.Port, n.BasePath, auth,
		n.AllowPrivateAddress, n.TlsVerifyMode, n.PinnedCertSha256, n.OutboundTag,
	}
	raw, _ := json.Marshal(fields)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s depletionReceiver) matches(row model.NodePendingDepletion) bool {
	if row.ReceiverGUID == "" {
		return row.Binding == s.withToken
	}
	endpoint, _, _ := strings.Cut(row.Binding, ":")
	return row.ReceiverGUID == s.guid && (endpoint == s.endpoint || row.Binding == s.withToken)
}

func (s depletionReceiver) allowsLegacy(row model.NodePendingDepletion) bool {
	_, tokenBinding, ok := strings.Cut(row.Binding, ":")
	if ok {
		return tokenBinding == s.withToken
	}
	return row.Binding == s.withToken
}

type depletionReceiver struct {
	guid, withToken, endpoint string
}

func depletionReceiverBinding(n *model.Node) depletionReceiver {
	return depletionReceiver{
		guid: n.Guid, withToken: depletionNodeBinding(n, n.ApiToken),
		endpoint: depletionNodeBinding(n, ""),
	}
}

func queueRemoteDepletion(tx *gorm.DB, byNode map[int][]string) error {
	var nodes []model.Node
	if err := tx.Where("id IN ?", slices.Sorted(maps.Keys(byNode))).Find(&nodes).Error; err != nil {
		return err
	}
	generation := uuid.NewString()
	for _, node := range nodes {
		receiver := depletionReceiverBinding(&node)
		binding := receiver.endpoint + ":" + receiver.withToken
		if node.Guid == "" {
			binding = receiver.withToken
		}
		for _, batch := range chunkStrings(byNode[node.Id], sqlInChunk) {
			var clients []model.ClientRecord
			if err := tx.Select("id", "email", "created_at").Where("email IN ?", batch).Find(&clients).Error; err != nil {
				return err
			}
			if len(clients) == 0 {
				continue
			}
			rows := make([]model.NodePendingDepletion, 0, len(clients))
			for _, client := range clients {
				rows = append(rows, model.NodePendingDepletion{
					NodeID: node.Id, Email: client.Email, ClientID: client.Id, ClientCreatedAt: client.CreatedAt,
					Binding: binding, ReceiverGUID: node.Guid, Generation: generation,
				})
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "node_id"}, {Name: "email"}},
				UpdateAll: true,
			}).CreateInBatches(rows, 100).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// WaitRemoteDepletionDispatch joins the current delivery after its callers have stopped.
func WaitRemoteDepletionDispatch(ctx context.Context) error {
	done := remoteDepletionDispatch.Load()
	if done == nil {
		return nil
	}
	select {
	case <-*done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Retry during the existing traffic tick alongside the normal config recovery.
func dispatchRemoteDepletion() {
	if runtime.GetManager() == nil || remoteDepletionDispatch.Load() != nil {
		return
	}
	done := make(chan struct{})
	if !remoteDepletionDispatch.CompareAndSwap(nil, &done) {
		return
	}
	finish := func() {
		close(done)
		remoteDepletionDispatch.Store(nil)
	}
	end, admitted := BeginDatabaseWork()
	if !admitted {
		finish()
		return
	}
	db := database.GetDB()
	if db == nil {
		end()
		finish()
		return
	}
	common.GoRecover("deliver-node-depletion", func() {
		defer finish()
		defer end()
		due := time.Now().Add(-depletionRetryInterval).UnixMilli()
		var ids []int
		if err := db.Model(&model.NodePendingDepletion{}).Where("last_attempt_at <= ?", due).
			Where("NOT EXISTS (SELECT 1 FROM nodes WHERE nodes.id = node_pending_depletions.node_id AND nodes.enable = ?)", false).
			Group("node_id").Order("MIN(last_attempt_at), node_id").Limit(128).Pluck("node_id", &ids).Error; err != nil {
			logger.Warning("read pending node depletion:", err)
			return
		}
		fanoutInboundResults(ids, nodeFanoutConcurrency, func(i int) bool {
			ctx, cancel := nodePushContext()
			defer cancel()
			if err := deliverRemoteDepletion(ctx, db, ids[i], due); err != nil {
				logger.Debugf("node %d depletion delivery deferred (%T)", ids[i], err)
				return true
			}
			return false
		})
	})
}

func updateDepletionPage(db *gorm.DB, rows []model.NodePendingDepletion, attempt int64, remove bool) error {
	if len(rows) == 0 {
		return nil
	}
	nodeID := rows[0].NodeID
	for start := 0; start < len(rows); start += sqlInChunk {
		batch := rows[start:min(start+sqlInChunk, len(rows))]
		query := db.Model(&model.NodePendingDepletion{})
		if len(batch) == 1 {
			query = query.Where("node_id = ? AND email = ? AND generation = ?", nodeID, batch[0].Email, batch[0].Generation)
		} else {
			pairs := make([][]any, len(batch))
			for i, row := range batch {
				pairs[i] = []any{row.Email, row.Generation}
			}
			query = query.Where("node_id = ? AND (email, generation) IN ?", nodeID, pairs)
		}
		var err error
		if remove {
			err = query.Delete(&model.NodePendingDepletion{}).Error
		} else {
			err = query.Update("last_attempt_at", attempt).Error
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type deferredDepletionHint struct {
	dbGeneration uint64
	untilMilli   int64
}

func clearDeferredDepletionHint(nodeID int) {
	if nodeID > 0 {
		deferredDepletionNodes.Delete(nodeID)
	}
}

func recordDeferredDepletionHint(nodeID int, dbGeneration uint64, untilMilli int64) {
	if nodeID <= 0 {
		return
	}
	for {
		raw, loaded := deferredDepletionNodes.Load(nodeID)
		if !loaded {
			if _, raced := deferredDepletionNodes.LoadOrStore(nodeID, deferredDepletionHint{
				dbGeneration: dbGeneration,
				untilMilli:   untilMilli,
			}); !raced {
				return
			}
			continue
		}
		prev := raw.(deferredDepletionHint)
		if prev.dbGeneration == dbGeneration && prev.untilMilli >= untilMilli {
			return
		}
		if deferredDepletionNodes.CompareAndSwap(nodeID, raw, deferredDepletionHint{
			dbGeneration: dbGeneration,
			untilMilli:   untilMilli,
		}) {
			return
		}
	}
}

func loadDeferredDepletionHint(nodeID int, dbGeneration uint64, nowMilli int64) (deferredDepletionHint, bool) {
	if nodeID <= 0 {
		return deferredDepletionHint{}, false
	}
	raw, ok := deferredDepletionNodes.Load(nodeID)
	if !ok {
		return deferredDepletionHint{}, false
	}
	hint := raw.(deferredDepletionHint)
	if hint.dbGeneration != dbGeneration || hint.untilMilli <= nowMilli {
		deferredDepletionNodes.CompareAndDelete(nodeID, raw)
		return deferredDepletionHint{}, false
	}
	return hint, true
}

func pruneDeferredDepletionHint(db *gorm.DB, nodeID int, dbGeneration uint64) {
	now := time.Now().UnixMilli()
	hint, ok := loadDeferredDepletionHint(nodeID, dbGeneration, now)
	if !ok {
		return
	}
	var count int64
	if err := db.Model(&model.NodePendingDepletion{}).
		Where("node_id = ? AND last_attempt_at > ?", nodeID, now).
		Limit(1).Count(&count).Error; err == nil && count == 0 {
		deferredDepletionNodes.CompareAndDelete(nodeID, hint)
	}
}

// Re-arm genuinely future pending-state anchors after a full node reconcile converges (#7547).
func rearmDeferredNodeDepletion(ctx context.Context, nodeID int, dbGeneration uint64) {
	if ctx == nil || ctx.Err() != nil {
		return
	}
	now := time.Now().UnixMilli()
	hint, ok := loadDeferredDepletionHint(nodeID, dbGeneration, now)
	if !ok {
		return
	}
	end, admitted := BeginDatabaseWork()
	if !admitted {
		return
	}
	defer end()
	db := database.GetDB()
	if db == nil || database.ConnectionGeneration() != dbGeneration {
		deferredDepletionNodes.CompareAndDelete(nodeID, hint)
		return
	}
	if err := db.WithContext(ctx).Model(&model.NodePendingDepletion{}).
		Where("node_id = ? AND last_attempt_at > ?", nodeID, now).
		Update("last_attempt_at", 0).Error; err != nil {
		logger.Debugf("node %d depletion rearm failed: %v", nodeID, err)
		return
	}
	deferredDepletionNodes.CompareAndDelete(nodeID, hint)
}

// Re-arm genuinely future anchors for clients attached to an inbound that just pushed (#7547).
func rearmDeferredInboundDepletion(ctx context.Context, nodeID, inboundID int, dbGeneration uint64) {
	if ctx == nil || ctx.Err() != nil || inboundID <= 0 {
		return
	}
	now := time.Now().UnixMilli()
	hint, ok := loadDeferredDepletionHint(nodeID, dbGeneration, now)
	if !ok {
		return
	}
	end, admitted := BeginDatabaseWork()
	if !admitted {
		return
	}
	defer end()
	db := database.GetDB()
	if db == nil || database.ConnectionGeneration() != dbGeneration {
		deferredDepletionNodes.CompareAndDelete(nodeID, hint)
		return
	}
	subquery := db.Table("clients").
		Select("clients.email").
		Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
		Where("client_inbounds.inbound_id = ?", inboundID)
	res := db.WithContext(ctx).Model(&model.NodePendingDepletion{}).
		Where("node_id = ? AND last_attempt_at > ?", nodeID, now).
		Where("email IN (?)", subquery).
		Update("last_attempt_at", 0)
	if res.Error != nil {
		logger.Debugf("node %d inbound %d depletion rearm failed: %v", nodeID, inboundID, res.Error)
		return
	}
	if res.RowsAffected > 0 {
		pruneDeferredDepletionHint(db.WithContext(ctx), nodeID, dbGeneration)
	}
}

func filterLiveDepletionRows(db *gorm.DB, node *model.Node, receiver depletionReceiver, rows []model.NodePendingDepletion) (live, remove []model.NodePendingDepletion, emails []string, uncertain bool, err error) {
	var candidates []string
	for _, row := range rows {
		if receiver.matches(row) {
			candidates = append(candidates, row.Email)
		}
	}
	clientsByEmail := make(map[string]model.ClientRecord, len(candidates))
	for _, batch := range chunkStrings(candidates, sqlInChunk) {
		var clients []model.ClientRecord
		if err = db.Model(&model.ClientRecord{}).Select("id", "email", "created_at").
			Where("email IN ? AND enable = ?", batch, false).
			Where("EXISTS (SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = ?)", node.Id).
			Find(&clients).Error; err != nil {
			return nil, nil, nil, false, err
		}
		for _, client := range clients {
			clientsByEmail[client.Email] = client
		}
	}
	for _, row := range rows {
		switch {
		case row.ReceiverGUID != "" && node.Guid != "" && row.ReceiverGUID != node.Guid:
			remove = append(remove, row)
		case receiver.matches(row):
			client := clientsByEmail[row.Email]
			if client.Id == 0 || row.ClientID != client.Id ||
				(row.ClientCreatedAt != 0 && row.ClientCreatedAt != client.CreatedAt) {
				remove = append(remove, row)
				continue
			}
			live = append(live, row)
			emails = append(emails, row.Email)
			uncertain = uncertain || row.LegacyAttemptID != "" || !receiver.allowsLegacy(row)
		}
	}
	return live, remove, emails, uncertain, nil
}

func deliverRemoteDepletion(ctx context.Context, db *gorm.DB, nodeID int, due int64) error {
	turn := reserveNodeConfigTurn(nodeID, 0, nodeDepletionCutoff)
	defer turn.release()
	if !turn.wait(ctx) {
		return ctx.Err()
	}
	dbGeneration := database.ConnectionGeneration()
	db = db.WithContext(ctx)
	queue := func() *gorm.DB {
		return db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", nodeID)
	}
	var node model.Node
	if err := db.First(&node, nodeID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if database.ConnectionGeneration() != dbGeneration {
				return errors.New("database changed during depletion delivery")
			}
			clearDeferredDepletionHint(nodeID)
			return queue().Delete(&model.NodePendingDepletion{}).Error
		}
		return err
	}
	if !node.Enable {
		return nil
	}
	var rows []model.NodePendingDepletion
	if err := queue().Where("last_attempt_at <= ?", due).Order("last_attempt_at, email").Limit(depletionDeliveryPage).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	if err := updateDepletionPage(db, rows, time.Now().UnixMilli(), false); err != nil {
		return err
	}

	fences, err := readNodeMoveFences(db, nodeID)
	if err != nil || len(fences.inbounds) > 0 {
		return err
	}
	receiver := depletionReceiverBinding(&node)
	live, remove, _, uncertain, err := filterLiveDepletionRows(db, &node, receiver, rows)
	if err != nil {
		return err
	}
	if err := updateDepletionPage(db, remove, 0, true); err != nil {
		return err
	}
	if len(remove) > 0 {
		pruneDeferredDepletionHint(db, nodeID, dbGeneration)
	}
	if len(live) == 0 {
		return nil
	}
	remote, err := runtime.GetManager().RemoteFor(&node)
	if err != nil {
		return err
	}
	modern, err := remote.SupportsDepletionCutoff(ctx, uncertain)
	if err != nil {
		return err
	}
	if database.ConnectionGeneration() != dbGeneration {
		return errors.New("database changed during depletion delivery")
	}
	var current model.Node
	if err := db.First(&current, nodeID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if database.ConnectionGeneration() != dbGeneration {
				return errors.New("database changed during depletion delivery")
			}
			clearDeferredDepletionHint(nodeID)
			return queue().Delete(&model.NodePendingDepletion{}).Error
		}
		return err
	}
	if !runtime.SameNodeEnrollment(&node, &current) ||
		current.Guid != node.Guid ||
		current.ConfigDirty != node.ConfigDirty ||
		current.ConfigDirtyAt != node.ConfigDirtyAt ||
		current.InboundsAdoptedAt != node.InboundsAdoptedAt {
		return errors.New("node configuration or receiver binding changed during depletion delivery")
	}
	fences, err = readNodeMoveFences(db, nodeID)
	if err != nil || len(fences.inbounds) > 0 {
		return err
	}
	var emails []string
	live, remove, emails, _, err = filterLiveDepletionRows(db, &current, receiver, live)
	if err != nil {
		return err
	}
	if database.ConnectionGeneration() != dbGeneration {
		return errors.New("database changed during depletion delivery")
	}
	if err := updateDepletionPage(db, remove, 0, true); err != nil {
		return err
	}
	if len(remove) > 0 {
		pruneDeferredDepletionHint(db, nodeID, dbGeneration)
	}
	if len(live) == 0 {
		return nil
	}
	if !modern {
		if current.ConfigDirty {
			return nil
		}
		return deliverLegacyDepletion(ctx, db, remote, nodeID, live, receiver, dbGeneration)
	}
	if current.Guid == "" {
		return errors.New("waiting for receiver identity")
	}
	err = remote.ConfirmDepletionCutoff(ctx, current.Guid, emails)
	if database.ConnectionGeneration() != dbGeneration {
		return errors.Join(err, errors.New("database changed before depletion settlement"))
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), depletionRetryInterval)
	defer cancel()
	finishDB := db.WithContext(finishCtx)
	if err != nil {
		var (
			retryOffset   time.Duration
			recordPending bool
		)
		switch {
		case errors.Is(err, runtime.ErrDepletionDesiredStatePending):
			retryOffset = depletionPendingRetryOffset
			recordPending = true
		case errors.Is(err, runtime.ErrDepletionReceiverBusy), errors.Is(err, context.DeadlineExceeded):
			retryOffset = depletionBusyRetryOffset
		}
		if retryOffset > 0 {
			// Anchor LastAttemptAt ahead by the interval delta so due = now - 5s enforces the classified cooldown.
			nextAnchor := time.Now().Add(retryOffset).UnixMilli()
			if updateErr := updateDepletionPage(finishDB, live, nextAnchor, false); updateErr != nil {
				return errors.Join(err, updateErr)
			}
			if recordPending {
				recordDeferredDepletionHint(nodeID, dbGeneration, nextAnchor)
			}
		}
		return err
	}
	if err := updateDepletionPage(finishDB, live, 0, true); err != nil {
		return err
	}
	pruneDeferredDepletionHint(finishDB, nodeID, dbGeneration)
	return nil
}

func deliverLegacyDepletion(ctx context.Context, db *gorm.DB, remote *runtime.Remote, nodeID int, rows []model.NodePendingDepletion, receiver depletionReceiver, dbGeneration uint64) error {
	generations := make(map[string]struct{})
	for _, row := range rows {
		if row.LegacyAttemptID == "" && receiver.allowsLegacy(row) {
			generations[row.Generation] = struct{}{}
		}
	}
	if len(generations) == 0 {
		return errLegacyDepletionUncertain
	}

	attempt := uuid.NewString()
	var claimed int64
	// The outcome is unknown if the master stops any time after the claim commits.
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, batch := range chunkStrings(slices.Sorted(maps.Keys(generations)), sqlInChunk) {
			result := tx.Model(&model.NodePendingDepletion{}).
				Where("node_id = ? AND generation IN ? AND legacy_attempt_id = ''", nodeID, batch).
				Update("legacy_attempt_id", attempt)
			if result.Error != nil {
				return result.Error
			}
			claimed += result.RowsAffected
		}
		return nil
	}); err != nil || claimed == 0 {
		return err
	}
	if database.ConnectionGeneration() != dbGeneration {
		return errors.New("database changed before legacy depletion dispatch")
	}

	mayHaveDispatched, err := remote.TryLegacyDepletionCutoff(ctx)
	if err != nil && mayHaveDispatched {
		logger.Warningf("node %d legacy depletion cutoff unconfirmed for %d entries; upgrade the receiver to verify it", nodeID, claimed)
		return errors.Join(errLegacyDepletionUncertain, err)
	}
	if database.ConnectionGeneration() != dbGeneration {
		return errors.Join(err, errors.New("database changed before legacy depletion settlement"))
	}
	// Cancellation of the RPC must not prevent settlement of a known result.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), depletionRetryInterval)
	defer cancel()
	query := db.WithContext(finishCtx).Model(&model.NodePendingDepletion{}).
		Where("node_id = ? AND legacy_attempt_id = ?", nodeID, attempt)
	if err != nil {
		return errors.Join(err, query.Update("legacy_attempt_id", "").Error)
	}
	return query.Delete(&model.NodePendingDepletion{}).Error
}
