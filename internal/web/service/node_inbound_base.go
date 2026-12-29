package service

import (
	"context"
	"maps"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// loadInboundBasesTx gives each inbound the base its next push is compared with. A node that was restored, or
// never confirmed the inbound, has none that holds.
func loadInboundBasesTx(tx *gorm.DB, inbounds []*model.Inbound) error {
	byID := make(map[int]*model.Inbound, len(inbounds))
	ids := make([]int, 0, len(inbounds))
	for _, ib := range inbounds {
		ib.NodeBase = nil
		if ib.NodeID != nil && ib.NodeDeliveredFp != "" && ib.NodeDeliveredFp != restoredNodeFingerprint {
			byID[ib.Id] = ib
			ids = append(ids, ib.Id)
		}
	}
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []model.NodeInboundBase
		if err := tx.Where("inbound_id IN ?", batch).Find(&rows).Error; err != nil {
			return err
		}
		for i := range rows {
			if ib := byID[rows[i].InboundId]; rows[i].NodeId == *ib.NodeID {
				ib.NodeBase = &rows[i]
			}
		}
	}
	return nil
}

func saveInboundBaseTx(tx *gorm.DB, base *model.NodeInboundBase) error {
	if base == nil || base.InboundId <= 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "inbound_id"}}, UpdateAll: true}).Create(base).Error
}

// deliveredInboundBase is the base a push the node took leaves behind.
func deliveredInboundBase(sent *model.Inbound, nodeID int) *model.NodeInboundBase {
	base, err := runtime.NewInboundBase(sent, nodeID, nil)
	if err != nil {
		logger.Debugf("inbound %d: no base for its next push: %v", sent.Id, err)
		return nil
	}
	return base
}

// loosenInboundBase forgets what the node had of the parts sent changes: once it may have taken them, putting
// the old value back is a change of this panel again.
func loosenInboundBase(ctx context.Context, sent *model.Inbound, nodeID int) error {
	fields, clients, named := runtime.InboundChanges(sent, nodeID)
	if !named {
		return nil
	}
	loosen := func(base *model.NodeInboundBase) bool {
		before := len(base.Fields) + len(base.Clients)
		maps.DeleteFunc(base.Fields, func(part, _ string) bool { return slices.Contains(fields, part) })
		changed := make(map[string]struct{}, len(clients))
		for _, email := range clients {
			changed[email] = struct{}{}
		}
		maps.DeleteFunc(base.Clients, func(email, _ string) bool { _, ok := changed[email]; return ok })
		return before != len(base.Fields)+len(base.Clients)
	}
	if !loosen(sent.NodeBase) {
		return nil
	}
	return runSerializedTxContextThen(context.WithoutCancel(ctx), func(tx *gorm.DB) error {
		var stored model.NodeInboundBase
		found := tx.Where("inbound_id = ? AND node_id = ?", sent.Id, nodeID).Limit(1).Find(&stored)
		if found.Error != nil || found.RowsAffected == 0 || !loosen(&stored) {
			return found.Error
		}
		return tx.Model(&stored).Select("Fields", "Clients").Updates(&stored).Error
	}, nil)
}

// inboundBaseSources names the report each base of the node was made from, so an unchanged one is not read again.
func inboundBaseSources(tx *gorm.DB, nodeID int) (map[int]string, error) {
	var rows []model.NodeInboundBase
	if err := tx.Select("inbound_id", "source").Where("node_id = ?", nodeID).Find(&rows).Error; err != nil {
		return nil, err
	}
	sources := make(map[int]string, len(rows))
	for i := range rows {
		sources[rows[i].InboundId] = rows[i].Source
	}
	return sources, nil
}

// adoptInboundBaseTx makes a node's report the base: the panel's row as pushed, but with the clients the node
// itself listed, so that one the panel keeps in another version still counts as its own change once it is due.
func adoptInboundBaseTx(tx *gorm.DB, pushed *model.Inbound, reported, source string, nodeID int, versions *clientVerdicts) error {
	clients, err := ParseInboundSettingsClients(reported)
	if err != nil {
		return err
	}
	own, err := ParseInboundSettingsClients(pushed.Settings)
	if err != nil {
		return err
	}
	clients = versions.baseClients(clients, own)
	if clients == nil {
		clients = []model.Client{}
	}
	base, err := runtime.NewInboundBase(pushed, nodeID, clients)
	if err != nil {
		return err
	}
	base.InboundId, base.Source = pushed.Id, source
	return saveInboundBaseTx(tx, base)
}
