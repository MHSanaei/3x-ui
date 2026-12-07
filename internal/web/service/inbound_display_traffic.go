package service

import (
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const inboundDisplayTrafficSources = `
  SELECT t.inbound_id AS scope_id, t.id, t.email, t.up, t.down, t.total, t.expiry_time, 0 AS priority
  FROM client_traffics t WHERE t.inbound_id IN ?
  UNION ALL
  SELECT ci.inbound_id AS scope_id, t.id, t.email, t.up, t.down, t.total, t.expiry_time, 1 AS priority
  FROM client_inbounds ci JOIN clients c ON c.id = ci.client_id
  JOIN client_traffics t ON t.email = c.email
  WHERE ci.inbound_id IN ? AND COALESCE(t.inbound_id, 0) <> ci.inbound_id`

type inboundDisplayCounter struct {
	xray.ClientTraffic
	ScopeID  int
	Priority int
}

// Match the badge SQL: prefer the inbound's own counter, then the newest row ID.
func indexInboundDisplayTraffic(db *gorm.DB, ids []int, freshSince int64) (map[int]map[string]inboundsummary.Traffic, error) {
	selected := make(map[int]map[string]*inboundDisplayCounter, len(ids))
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []inboundDisplayCounter
		if err := db.Raw(inboundDisplayTrafficSources, batch, batch).Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("read inbound display traffic: %w", err)
		}
		for i := range rows {
			row := &rows[i]
			if row.Email == "" {
				continue
			}
			key := strings.ToLower(row.Email)
			counters := selected[row.ScopeID]
			if counters == nil {
				counters = make(map[string]*inboundDisplayCounter)
				selected[row.ScopeID] = counters
			}
			prev, ok := counters[key]
			if !ok || row.Priority < prev.Priority || row.Priority == prev.Priority && row.Id > prev.Id {
				counters[key] = row
			}
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	fresh, err := queryFreshGlobalTraffic(db, freshSince)
	if err != nil {
		return nil, fmt.Errorf("check fresh global traffic: %w", err)
	}

	index := make(map[int]map[string]inboundsummary.Traffic, len(selected))
	var overlay []*xray.ClientTraffic
	if fresh {
		for _, counters := range selected {
			for _, row := range counters {
				overlay = append(overlay, &row.ClientTraffic)
			}
		}
		// A sibling spelling must not affect this counter's exact global identity.
		if err := applyFreshGlobalTrafficByIdentity(db, overlay, freshSince, func(email string) string { return email }); err != nil {
			return nil, fmt.Errorf("read fresh global traffic: %w", err)
		}
	}
	for id, counters := range selected {
		traffic := make(map[string]inboundsummary.Traffic, len(counters))
		for key, row := range counters {
			traffic[key] = inboundsummary.Traffic{
				Up: row.Up, Down: row.Down, Total: row.Total, ExpiryTime: row.ExpiryTime,
			}
		}
		index[id] = traffic
	}
	return index, nil
}
