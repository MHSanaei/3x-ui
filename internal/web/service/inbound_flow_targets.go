package service

import (
	"fmt"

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

	byID := make(map[int]inboundOptionRow, len(unique))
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
			byID[r.Id] = r
		}
	}
	rows := make([]inboundOptionRow, 0, len(byID))
	for _, id := range unique {
		if r, ok := byID[id]; ok {
			rows = append(rows, r)
		}
	}
	fresh, hints, err := resolveInboundOptionRows(db, rows, func(batch []int) ([]inboundOptionRow, error) {
		var full []inboundOptionRow
		err := db.Table("inbounds").
			Select("inbounds.id, inbounds.remark, inbounds.protocol, inbounds.disable_flow, inbounds.snapshot_revision, inbounds.stream_settings, inbounds.settings").
			Where("inbounds.id IN ?", batch).
			Scan(&full).Error
		if err != nil {
			for _, id := range batch {
				errs[id] = err
			}
			return nil, nil
		}
		return full, nil
	})
	if err != nil {
		for _, id := range unique {
			if errs[id] == nil {
				errs[id] = err
			}
		}
		return out, errs
	}

	for _, id := range unique {
		if errs[id] != nil {
			continue
		}
		r, ok := fresh[id]
		if !ok {
			errs[id] = fmt.Errorf("%w: inbound %d", gorm.ErrRecordNotFound, id)
			continue
		}
		h, ok := hints[id]
		if !ok {
			errs[id] = fmt.Errorf("%w: inbound %d", gorm.ErrRecordNotFound, id)
			continue
		}
		out[id] = InboundFlowTarget{
			Id:          id,
			Remark:      r.Remark,
			Protocol:    model.Protocol(r.Protocol),
			FlowCapable: inboundOptionRowFlowCapable(r, h),
		}
	}
	return out, errs
}
