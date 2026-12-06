package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

const depletionDeliveryPage = 1024
const depletionRetryInterval = 5 * time.Second

var remoteDepletionDispatchActive atomic.Bool

func depletionNodeBinding(n *model.Node) string {
	fields := []any{n.Id, n.CreatedAt, n.Scheme, n.Address, n.Port, n.BasePath, n.ApiToken,
		n.AllowPrivateAddress, n.TlsVerifyMode, n.PinnedCertSha256, n.OutboundTag}
	raw, _ := json.Marshal(fields)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func queueRemoteDepletion(tx *gorm.DB, byNode map[int][]string) error {
	var nodes []model.Node
	if err := tx.Where("id IN ?", slices.Sorted(maps.Keys(byNode))).Find(&nodes).Error; err != nil {
		return err
	}
	generation := uuid.NewString()
	for _, node := range nodes {
		binding := depletionNodeBinding(&node)
		for _, batch := range chunkStrings(byNode[node.Id], sqlInChunk) {
			var clients []model.ClientRecord
			if err := tx.Select("id", "email", "updated_at").Where("email IN ?", batch).Find(&clients).Error; err != nil {
				return err
			}
			if len(clients) == 0 {
				continue
			}
			rows := make([]model.NodePendingDepletion, 0, len(clients))
			for _, client := range clients {
				rows = append(rows, model.NodePendingDepletion{
					NodeID: node.Id, Email: client.Email, ClientID: client.Id, ClientVersion: client.UpdatedAt,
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

// Retry during the existing traffic tick alongside the normal config recovery.
func dispatchRemoteDepletion(db *gorm.DB) {
	if db == nil || runtime.GetManager() == nil || !remoteDepletionDispatchActive.CompareAndSwap(false, true) {
		return
	}
	common.GoRecover("deliver-node-depletion", func() {
		defer remoteDepletionDispatchActive.Store(false)
		due := time.Now().Add(-depletionRetryInterval).UnixMilli()
		var ids []int
		if err := db.Model(&model.NodePendingDepletion{}).Where("last_attempt_at <= ?", due).
			Group("node_id").Order("MIN(last_attempt_at), node_id").Limit(128).Pluck("node_id", &ids).Error; err != nil {
			logger.Warning("read pending node depletion:", err)
			return
		}
		fanoutInboundResults(ids, nodeFanoutConcurrency, func(i int) bool {
			ctx, cancel := nodePushContext()
			defer cancel()
			if err := deliverRemoteDepletion(ctx, db, ids[i], due); err != nil {
				logger.Debugf("node %d depletion delivery deferred: %v", ids[i], err)
				return true
			}
			return false
		})
	})
}

func updateDepletionPage(db *gorm.DB, rows []model.NodePendingDepletion, attempt int64, remove bool) error {
	generations := make(map[string][]string)
	for _, row := range rows {
		generations[row.Generation] = append(generations[row.Generation], row.Email)
	}
	for generation, emails := range generations {
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			query := db.Model(&model.NodePendingDepletion{}).Where("node_id = ? AND generation = ? AND email IN ?", rows[0].NodeID, generation, batch)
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
	}
	return nil
}

func deliverRemoteDepletion(ctx context.Context, db *gorm.DB, nodeID int, due int64) error {
	turn := reserveNodeConfigTurn(nodeID, 0, nodeFullReconcile)
	defer turn.release()
	if !turn.wait(ctx) {
		return ctx.Err()
	}
	db = db.WithContext(ctx)
	queue := func() *gorm.DB {
		return db.Model(&model.NodePendingDepletion{}).Where("node_id = ?", nodeID)
	}
	var node model.Node
	if err := db.First(&node, nodeID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return queue().Delete(&model.NodePendingDepletion{}).Error
		}
		return err
	}
	var rows []model.NodePendingDepletion
	if err := queue().Where("last_attempt_at <= ?", due).Order("last_attempt_at, email").Limit(depletionDeliveryPage).Find(&rows).Error; err != nil {
		return err
	}
	if err := updateDepletionPage(db, rows, time.Now().UnixMilli(), false); err != nil || len(rows) == 0 || !node.Enable {
		return err
	}

	fences, err := readNodeMoveFences(db, nodeID)
	if err != nil || len(fences.inbounds) > 0 {
		return err
	}
	binding := depletionNodeBinding(&node)
	var candidates []string
	for _, row := range rows {
		if row.Binding == binding && (row.ReceiverGUID == "" || row.ReceiverGUID == node.Guid) {
			candidates = append(candidates, row.Email)
		}
	}
	versions := make(map[string]model.ClientRecord, len(candidates))
	for _, batch := range chunkStrings(candidates, sqlInChunk) {
		var clients []model.ClientRecord
		if err := db.Model(&model.ClientRecord{}).Select("id", "email", "updated_at").
			Where("email IN ? AND enable = ?", batch, false).
			Where("EXISTS (SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = ?)", nodeID).
			Find(&clients).Error; err != nil {
			return err
		}
		for _, client := range clients {
			versions[client.Email] = client
		}
	}
	var remove, live []model.NodePendingDepletion
	var emails []string
	for _, row := range rows {
		client := versions[row.Email]
		if row.Binding != binding || (row.ReceiverGUID != "" && row.ReceiverGUID != node.Guid) ||
			client.Id == 0 || row.ClientID != client.Id || row.ClientVersion != client.UpdatedAt {
			remove = append(remove, row)
		} else {
			live = append(live, row)
			emails = append(emails, row.Email)
		}
	}
	if err := updateDepletionPage(db, remove, 0, true); err != nil || len(live) == 0 {
		return err
	}
	remote, err := runtime.GetManager().RemoteFor(&node)
	if err != nil {
		return err
	}
	modern, err := remote.SupportsDepletionCutoff(ctx)
	if err != nil {
		return err
	}
	if !modern {
		// One legacy forced restart covers every cutoff queued before this batch.
		// Consume them first since a lost acknowledgement is ambiguous.
		generations := make(map[string]struct{})
		for _, row := range live {
			generations[row.Generation] = struct{}{}
		}
		for _, batch := range chunkStrings(slices.Sorted(maps.Keys(generations)), sqlInChunk) {
			if err := queue().Where("binding = ? AND (receiver_guid = '' OR receiver_guid = ?) AND generation IN ?", binding,
				node.Guid, batch).Delete(&model.NodePendingDepletion{}).Error; err != nil {
				return err
			}
		}
		return remote.DropDepletedSessions(ctx, emails)
	}
	if node.Guid == "" {
		return errors.New("waiting for receiver identity")
	}
	if err := remote.ConfirmDepletionCutoff(ctx, node.Guid, emails); err != nil {
		return err
	}
	return updateDepletionPage(db, live, 0, true)
}
