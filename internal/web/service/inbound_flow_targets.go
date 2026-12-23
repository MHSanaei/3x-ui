package service

import (
	"fmt"
	"sort"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// InboundFlowTarget is the add-client decision for one inbound id.
type InboundFlowTarget struct {
	Id          int
	Remark      string
	Protocol    model.Protocol
	FlowCapable bool
}

// GetInboundFlowTargets resolves panel-wide remarks and Flow capability for ids.
func (s *InboundService) GetInboundFlowTargets(ids []int) (map[int]InboundFlowTarget, map[int]error) {
	return inboundFlowTargets(database.GetDB(), ids)
}

func inboundFlowTargets(db *gorm.DB, ids []int) (map[int]InboundFlowTarget, map[int]error) {
	out := make(map[int]InboundFlowTarget, len(ids))
	errs := make(map[int]error)
	unique := uniqueInts(ids)
	if len(unique) == 0 {
		return out, errs
	}
	if db == nil {
		for _, id := range unique {
			errs[id] = gorm.ErrInvalidDB
		}
		return out, errs
	}

	rows := make(map[int]inboundOptionRow, len(unique))
	for _, batch := range chunkInts(unique, sqlInChunk) {
		var chunk []inboundOptionRow
		err := db.Table("inbounds").
			Select("inbounds.id, inbounds.remark, inbounds.protocol, inbounds.disable_flow, inbounds.snapshot_revision").
			Where("inbounds.id IN ?", batch).
			Scan(&chunk).Error
		if err != nil {
			for _, id := range batch {
				errs[id] = err
			}
			continue
		}
		for _, r := range chunk {
			rows[r.Id] = r
		}
	}

	hints := make(map[int]inboundOptionHints, len(rows))
	var missing []int
	for id, r := range rows {
		if cached, ok := cachedInboundOptionHints(inboundOptionHintsKey{db, r.Id, r.SnapshotRevision}); ok {
			hints[id] = cached
		} else {
			missing = append(missing, id)
		}
	}
	sort.Ints(missing)

	// A miss rereads the row so metadata and hints share one revision.
	reread := make(map[int]inboundOptionRow, len(missing))
	for _, batch := range chunkInts(missing, sqlInChunk) {
		var full []inboundOptionRow
		err := db.Table("inbounds").
			Select("inbounds.id, inbounds.remark, inbounds.protocol, inbounds.disable_flow, inbounds.snapshot_revision, inbounds.stream_settings, inbounds.settings").
			Where("inbounds.id IN ?", batch).
			Scan(&full).Error
		if err != nil {
			for _, id := range batch {
				errs[id] = err
			}
			continue
		}
		for _, r := range full {
			derived := deriveInboundOptionHints(r.Protocol, r.StreamSettings, r.Settings)
			rememberInboundOptionHints(inboundOptionHintsKey{db, r.Id, r.SnapshotRevision}, derived)
			hints[r.Id] = derived
			r.StreamSettings, r.Settings = "", ""
			reread[r.Id] = r
		}
	}

	for _, id := range unique {
		if errs[id] != nil {
			continue
		}
		if _, ok := rows[id]; !ok {
			errs[id] = fmt.Errorf("%w: inbound %d", gorm.ErrRecordNotFound, id)
			continue
		}
		if fresh, ok := reread[id]; ok {
			rows[id] = fresh
		}
		h, ok := hints[id]
		if !ok {
			errs[id] = fmt.Errorf("%w: inbound %d", gorm.ErrRecordNotFound, id)
			continue
		}
		r := rows[id]
		out[id] = InboundFlowTarget{
			Id:          id,
			Remark:      r.Remark,
			Protocol:    model.Protocol(r.Protocol),
			FlowCapable: !r.DisableFlow && h.tlsFlowCapable,
		}
	}
	return out, errs
}
