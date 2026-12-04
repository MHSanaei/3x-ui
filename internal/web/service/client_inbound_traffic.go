package service

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Keep multi-row writes below SQLite's legacy 999-parameter limit.
const inboundUsageBatchSize = 50

// ClientInboundUsage reports measured traffic, in bytes, for one inbound in the client's current period.
type ClientInboundUsage struct {
	InboundID      int    `json:"inboundId" example:"5"`
	InboundName    string `json:"inboundName" example:"Frankfurt"`
	Up             int64  `json:"up" example:"1048576"`
	Down           int64  `json:"down" example:"52428800"`
	StartedAt      int64  `json:"startedAt" example:"1796181398241"` // Unix milliseconds. Zero before an exact source is available.
	SynchronizedAt int64  `json:"synchronizedAt" example:"0"`        // Unix milliseconds. Zero before accepting a node snapshot.
	Stale          bool   `json:"stale,omitempty"`
	AwaitingReset  bool   `json:"awaitingReset" example:"false"`
	Attachment     string `json:"attachment" example:"attached"` // Attached, detached, or deleted, in lower case.
}

func (s *InboundService) ClientInboundTraffic(clientID int) ([]ClientInboundUsage, error) {
	return clientInboundTraffic(database.GetDB(), clientID)
}

func (s *InboundService) ClientInboundTrafficByIdentity(ctx context.Context, id int, email string) ([]ClientInboundUsage, error) {
	var rows []ClientInboundUsage
	err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(tx *gorm.DB) error {
		var client model.ClientRecord
		if err := tx.Select("id").Take(&client, "id = ? AND email = ?", id, email).Error; err != nil {
			return err
		}
		var err error
		rows, err = clientInboundTraffic(tx, id)
		return err
	})
	return rows, err
}

func clientInboundTraffic(db *gorm.DB, clientID int) ([]ClientInboundUsage, error) {
	rows := make([]ClientInboundUsage, 0)
	err := db.Raw(`
		WITH pair_ids AS (
			SELECT inbound_id FROM client_inbounds WHERE client_id = ?
			UNION SELECT inbound_id FROM client_inbound_traffics WHERE client_id = ? AND started_at > 0
		)
		SELECT p.inbound_id, COALESCE(NULLIF(i.remark, ''), NULLIF(i.tag, ''), t.inbound_name, '') AS inbound_name,
		       COALESCE(t.up, 0) AS up, COALESCE(t.down, 0) AS down, COALESCE(t.started_at, 0) AS started_at,
		       CASE WHEN t.observed AND ci.client_id IS NOT NULL AND NOT t.awaiting_reset
		            THEN COALESCE(ns.observed_at, t.synchronized, 0) ELSE COALESCE(t.synchronized, 0) END AS synchronized_at,
		       COALESCE(t.awaiting_reset, FALSE) AS awaiting_reset,
		       CASE WHEN i.node_id IS NOT NULL AND ci.client_id IS NOT NULL AND t.source_period > 0
		            THEN NOT COALESCE(t.observed, FALSE) OR COALESCE(ns.unavailable, TRUE) OR COALESCE(ns.observed_at, 0) < ?
		            ELSE FALSE END AS stale,
		       CASE WHEN i.id IS NULL THEN 'deleted' WHEN ci.client_id IS NULL THEN 'detached' ELSE 'attached' END AS attachment
		FROM pair_ids p
		LEFT JOIN client_inbound_traffics t ON t.client_id = ? AND t.inbound_id = p.inbound_id
		LEFT JOIN inbounds i ON i.id = p.inbound_id
		LEFT JOIN node_inbound_usage_snapshots ns ON ns.node_id = i.node_id AND ns.epoch = t.source_epoch
		LEFT JOIN client_inbounds ci ON ci.client_id = ? AND ci.inbound_id = p.inbound_id
		ORDER BY p.inbound_id`, clientID, clientID, time.Now().Add(-time.Minute).UnixMilli(), clientID, clientID).Scan(&rows).Error
	return rows, err
}

type inboundUsageKey struct {
	inboundID int
	email     string
}

type inboundUsageDelta struct {
	up, down int64
}

type inboundUsageIdentity struct {
	ClientID    int
	InboundID   int
	InboundName string
	Email       string
	Measured    bool
}

func addLocalInboundUsage(tx *gorm.DB, traffics []*xray.ClientTraffic) error {
	deltas := make(map[inboundUsageKey]inboundUsageDelta)
	var emails []string
	seen := make(map[string]bool)
	for _, traffic := range traffics {
		if traffic == nil || traffic.TrafficInboundID <= 0 || traffic.Email == "" {
			continue
		}
		key := inboundUsageKey{traffic.TrafficInboundID, traffic.Email}
		delta := deltas[key]
		delta.up = addUsageBytes(delta.up, traffic.Up)
		delta.down = addUsageBytes(delta.down, traffic.Down)
		deltas[key] = delta
		if !seen[key.email] {
			emails = append(emails, key.email)
			seen[key.email] = true
		}
	}
	now := time.Now().UnixMilli()
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var pairs []inboundUsageIdentity
		if err := inboundUsageIdentities(tx).
			Select("ci.client_id, ci.inbound_id, c.email, COALESCE(NULLIF(i.remark, ''), i.tag) AS inbound_name, COALESCE(t.started_at > 0, FALSE) AS measured").
			Joins("LEFT JOIN client_inbound_traffics t ON t.client_id = ci.client_id AND t.inbound_id = ci.inbound_id").
			Where("i.node_id IS NULL AND c.email IN ?", batch).Scan(&pairs).Error; err != nil {
			return err
		}
		rows := make([]model.ClientInboundTraffic, 0, len(pairs))
		for _, pair := range pairs {
			delta, ok := deltas[inboundUsageKey{pair.InboundID, pair.Email}]
			if !ok || (pair.Measured && delta.up == 0 && delta.down == 0) {
				continue
			}
			rows = append(rows, model.ClientInboundTraffic{
				ClientID: pair.ClientID, InboundID: pair.InboundID, InboundName: pair.InboundName,
				Up: delta.up, Down: delta.down, StartedAt: now, Period: now,
				LifetimeUp: delta.up, LifetimeDown: delta.down,
			})
		}
		if err := saveLocalInboundUsage(tx, rows); err != nil {
			return err
		}
	}
	return nil
}

func inboundUsageIdentities(tx *gorm.DB) *gorm.DB {
	return tx.Table("client_inbounds ci").
		Select("ci.client_id, ci.inbound_id, c.email, COALESCE(NULLIF(i.remark, ''), i.tag) AS inbound_name").
		Joins("JOIN clients c ON c.id = ci.client_id").
		Joins("JOIN inbounds i ON i.id = ci.inbound_id").Order("ci.client_id, ci.inbound_id")
}

func addUsageBytes(current, delta int64) int64 {
	const maxInt64 = 1<<63 - 1
	return current + min(max(delta, 0), maxInt64-current)
}

func saveLocalInboundUsage(tx *gorm.DB, rows []model.ClientInboundTraffic) error {
	if len(rows) == 0 {
		return nil
	}
	const table = "client_inbound_traffics."
	updates := map[string]any{"inbound_name": gorm.Expr("excluded.inbound_name"),
		"started_at": gorm.Expr("CASE WHEN " + table + "started_at = 0 THEN excluded.started_at ELSE " + table + "started_at END"),
		"period":     gorm.Expr("CASE WHEN " + table + "period = 0 THEN excluded.period ELSE " + table + "period END"),
	}
	for _, column := range []string{"up", "down", "lifetime_up", "lifetime_down"} {
		// Subtract before adding to avoid integer overflow on either database.
		updates[column] = gorm.Expr("CASE WHEN excluded." + column + " > 9223372036854775807 - " + table + column +
			" THEN 9223372036854775807 ELSE " + table + column + " + excluded." + column + " END")
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "client_id"}, {Name: "inbound_id"}},
		DoUpdates: clause.Assignments(updates),
		Where: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "excluded.up > 0 OR excluded.down > 0 OR " +
			table + "started_at = 0 OR excluded.inbound_name <> " + table + "inbound_name"}}},
	}).CreateInBatches(rows, inboundUsageBatchSize).Error
}

func resetClientInboundUsage(tx *gorm.DB, emails []string) error {
	if emails != nil && len(emails) == 0 {
		return nil
	}
	if err := invalidateInboundUsageFingerprints(tx, emails); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	const linked = "EXISTS (SELECT 1 FROM client_inbounds ci WHERE ci.client_id = client_inbound_traffics.client_id AND ci.inbound_id = client_inbound_traffics.inbound_id)"
	updates := map[string]any{
		"up": 0, "down": 0,
		"started_at":     gorm.Expr("CASE WHEN started_at > 0 AND "+linked+" THEN CAST(? AS BIGINT) ELSE 0 END", now),
		"period":         gorm.Expr(database.GreatestExpr("period + 1", "CAST(? AS BIGINT)"), now),
		"awaiting_reset": gorm.Expr("FALSE"),
	}
	reset := func(query *gorm.DB) error {
		if err := query.Session(&gorm.Session{}).Where("NOT EXISTS (SELECT 1 FROM inbounds WHERE id = client_inbound_traffics.inbound_id)").
			Delete(&model.ClientInboundTraffic{}).Error; err != nil {
			return err
		}
		return query.Updates(updates).Error
	}
	if emails == nil {
		return reset(tx.Model(&model.ClientInboundTraffic{}).Where("1 = 1"))
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		ids := tx.Model(&model.ClientRecord{}).Select("id").Where("email IN ?", batch)
		if err := reset(tx.Model(&model.ClientInboundTraffic{}).Where("client_id IN (?)", ids)); err != nil {
			return err
		}
	}
	return nil
}

func deleteClientInboundUsage(tx *gorm.DB, query string, args ...any) error {
	clients := tx.Model(&model.ClientRecord{}).Select("id").Where(query, args...)
	return tx.Where("client_id IN (?)", clients).Delete(&model.ClientInboundTraffic{}).Error
}
