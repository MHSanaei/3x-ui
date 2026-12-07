package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inbounddetails"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

// GetInboundBadgeClients reads the authorized inbound and page from one database view.
func (s *InboundService) GetInboundBadgeClients(ctx context.Context, userID, inboundID int, q inbounddetails.Query) (inbounddetails.InboundBadgePage, error) {
	db := database.GetDB().WithContext(ctx)
	var page inbounddetails.InboundBadgePage
	useLegacy := false
	read := func(tx *gorm.DB) error {
		var ib model.Inbound
		if err := tx.Select("id", "user_id", "enable", "protocol", "tag", "node_id", "origin_node_guid").
			Where("user_id = ?", userID).First(&ib, inboundID).Error; err != nil {
			return err
		}
		settings, err := readInboundSummarySettings(tx)
		if err != nil {
			return err
		}
		now := tx.NowFunc()
		var emails []string
		available := true
		if q.Category == inbounddetails.Online {
			guid := ib.OriginNodeGuid
			if guid == "" {
				if ib.NodeID != nil {
					guid = synthNodeGuid(*ib.NodeID)
				} else {
					guid = settings.guid
				}
			}
			onlineByGUID, activeByGUID := inboundSummaryPresence(settings.guid)
			active, observed := activeByGUID[guid]
			var hasEmails bool
			emails, hasEmails = onlineByGUID[guid]
			available, _ = inboundSummaryOnline(&ib, observed, active, hasEmails)
			if active != nil && !slices.Contains(active, ib.Tag) {
				emails = nil
			}
		}
		var items []inbounddetails.InboundBadgeClient
		total := 0
		if available && inboundSummaryTracksClients(ib.Protocol) {
			if useLegacy {
				items, total, err = s.legacyInboundBadgePage(tx, &ib, q, emails, now.UnixMilli(), settings.expireDiff, settings.trafficDiff)
			} else {
				items, total, err = s.readInboundBadgePage(tx, &ib, q, emails, now.UnixMilli(), globalTrafficFreshSince(now), settings.expireDiff, settings.trafficDiff)
			}
			if err != nil {
				return err
			}
		}
		page, err = inbounddetails.BuildPage(q, items, total, now.UnixMilli())
		page.Available = available
		return err
	}
	err := readNodeSnapshot(db, read)
	var pgErr *pgconn.PgError
	if db.Name() == database.DialectPostgres && errors.As(err, &pgErr) && (pgErr.Code == "22P02" || pgErr.Code == "22P05") {
		// PostgreSQL rejects invalid JSON and escaped NULs when extracting text.
		// The fallback needs a new read view after the failed transaction.
		useLegacy = true
		err = readNodeSnapshot(db, read)
	}
	return page, err
}

func (s *InboundService) readInboundBadgePage(db *gorm.DB, ib *model.Inbound, q inbounddetails.Query, online []string, now, freshSince, expires, quota int64) ([]inbounddetails.InboundBadgeClient, int, error) {
	onlineJSON, err := json.Marshal(append([]string{}, online...))
	if err != nil {
		return nil, 0, err
	}
	if bytes.Contains(onlineJSON, []byte(`\u0000`)) {
		return s.legacyInboundBadgePage(db, ib, q, online, now, expires, quota)
	}
	members, onlineSource := sqliteBadgeMembers, "SELECT value AS email FROM json_each(?)"
	attribution := sqliteBadgeAttribution
	collation := ""
	if db.Name() == database.DialectPostgres {
		members, onlineSource = postgresBadgeMembers, "SELECT value AS email FROM json_array_elements_text(CAST(? AS json))"
		attribution = postgresBadgeAttribution
		collation = ` COLLATE "C"`
	}
	var records []struct {
		Email       *string
		Comment     string
		Total       int
		NeedsGoFold bool
	}
	query := "WITH members AS MATERIALIZED (" + members + "), online_emails AS (" + onlineSource + "), " +
		fmt.Sprintf(inboundBadgePageQuery, collation, attribution)
	err = db.Raw(query, ib.Id, ib.UserId, string(onlineJSON), ib.Id, ib.Id, ib.Id, freshSince,
		ib.Enable, now, now, expires, quota, string(q.Category), q.PageSize, q.Offset).Scan(&records).Error
	if err != nil {
		return nil, 0, err
	}
	items := make([]inbounddetails.InboundBadgeClient, 0, len(records))
	total := 0
	for _, row := range records {
		if row.NeedsGoFold {
			return s.legacyInboundBadgePage(db, ib, q, online, now, expires, quota)
		}
		total = row.Total
		if row.Email != nil {
			items = append(items, inbounddetails.InboundBadgeClient{Email: *row.Email, Comment: row.Comment})
		}
	}
	return items, total, nil
}

const sqliteBadgeMembers = `
SELECT pos,
  CASE WHEN json_type(member, '$.email') = 'text' THEN json_extract(member, '$.email') ELSE '' END AS email,
  CASE WHEN json_type(member, '$.comment') = 'text' THEN json_extract(member, '$.comment') ELSE '' END AS comment,
  CASE json_type(member, '$.enable')
    WHEN 'false' THEN FALSE WHEN 'null' THEN FALSE
    WHEN 'integer' THEN json_extract(member, '$.enable') <> 0
    WHEN 'real' THEN json_extract(member, '$.enable') <> 0
    WHEN 'text' THEN json_extract(member, '$.enable') <> ''
    ELSE json_type(member, '$.enable') IS NOT NULL
  END AS enabled
FROM (
  SELECT key AS pos, CASE WHEN type = 'object' THEN value ELSE '{}' END AS member, type
  FROM json_each((SELECT CASE WHEN json_type(doc, '$.clients') = 'array' THEN doc END
    FROM (SELECT CASE WHEN json_valid(settings) THEN settings ELSE '{}' END AS doc
      FROM inbounds WHERE id = ? AND user_id = ?) AS valid), '$.clients')
) AS source
WHERE type = 'object'`

const postgresBadgeMembers = `
SELECT pos,
  CASE WHEN json_typeof(member->'email') = 'string' THEN member->>'email' ELSE '' END AS email,
  CASE WHEN json_typeof(member->'comment') = 'string' THEN member->>'comment' ELSE '' END AS comment,
  CASE json_typeof(member->'enable')
    WHEN 'boolean' THEN CAST(member->>'enable' AS boolean) WHEN 'null' THEN FALSE
    WHEN 'number' THEN CAST(member->>'enable' AS numeric) <> 0
    WHEN 'string' THEN member->>'enable' <> ''
    ELSE member->'enable' IS NOT NULL
  END AS enabled
FROM json_array_elements((SELECT CASE WHEN json_typeof(clients) = 'array' THEN clients END
  FROM (SELECT CAST(settings AS json)->'clients' AS clients FROM inbounds WHERE id = ? AND user_id = ?) AS parsed))
  WITH ORDINALITY AS source(member, pos)
WHERE json_typeof(member) = 'object'`

const inboundBadgePageQuery = `
traffic_sources AS MATERIALIZED (
  SELECT t.id, t.email, t.up, t.down, t.total, t.expiry_time, 0 AS priority
  FROM client_traffics t WHERE t.inbound_id = ?
  UNION ALL
  SELECT t.id, t.email, t.up, t.down, t.total, t.expiry_time, 1 AS priority
  FROM client_inbounds ci JOIN clients c ON c.id = ci.client_id
  JOIN client_traffics t ON t.email = c.email
  WHERE ci.inbound_id = ? AND COALESCE(t.inbound_id, 0) <> ?
), fold_check AS MATERIALIZED (
  SELECT EXISTS (SELECT 1 FROM members WHERE OCTET_LENGTH(email) <> LENGTH(email))
    OR EXISTS (SELECT 1 FROM traffic_sources WHERE OCTET_LENGTH(email) <> LENGTH(email)) AS needs_go_fold
), ranked AS MATERIALIZED (
  SELECT *, LOWER(email%[1]s) AS email_key,
    ROW_NUMBER() OVER (PARTITION BY LOWER(email%[1]s) ORDER BY priority, id DESC) AS counter_rank
  FROM traffic_sources
  WHERE NOT (SELECT needs_go_fold FROM fold_check)
), globals AS (
  SELECT email, MAX(up) AS up, MAX(down) AS down
  FROM client_global_traffics
  WHERE updated_at >= ? AND email IN (SELECT email FROM ranked WHERE counter_rank = 1)
  GROUP BY email
), counters AS (
  SELECT r.email_key, r.total, r.expiry_time,
    CAST(CASE WHEN g.up > r.up THEN g.up ELSE r.up END AS DOUBLE PRECISION) +
    CAST(CASE WHEN g.down > r.down THEN g.down ELSE r.down END AS DOUBLE PRECISION) AS used
  FROM ranked r LEFT JOIN globals g ON g.email = r.email
  WHERE r.counter_rank = 1
), %[2]s, classified AS (
  SELECT m.pos, m.email, m.comment,
    CASE WHEN m.email = '' THEN '' WHEN NOT CAST(? AS boolean) THEN 'disabled'
      WHEN (m.expiry_time > 0 AND m.expiry_time <= ?) OR (m.total > 0 AND m.used >= m.total) THEN 'depleted'
      WHEN NOT m.enabled THEN 'disabled' ELSE 'active'
    END AS category,
    (m.expiry_time > 0 AND m.expiry_time - ? < ?) OR (m.total > 0 AND m.total - m.used < ?) AS expiring
  FROM attributed m WHERE m.pos IS NOT NULL
), selection AS (SELECT CAST(? AS text) AS category), matches AS MATERIALIZED (
  SELECT c.pos, c.email, c.comment
  FROM classified c CROSS JOIN selection f
  WHERE f.category = 'all' OR f.category = c.category
    OR (c.category = 'active' AND f.category = 'expiring' AND c.expiring)
    OR (c.category = 'active' AND f.category = 'online' AND c.email IN (SELECT email FROM online_emails))
)
SELECT paged.email, COALESCE(paged.comment, '') AS comment, counts.total, fold.needs_go_fold
FROM (SELECT COUNT(*) AS total FROM matches) counts
CROSS JOIN fold_check fold
LEFT JOIN (SELECT pos, email, comment FROM matches ORDER BY pos LIMIT ? OFFSET ?) AS paged ON TRUE
ORDER BY paged.pos`

const sqliteBadgeAttribution = `attributed AS (
  SELECT m.pos, m.email, m.comment, m.enabled, t.total, t.expiry_time, t.used
  FROM members m LEFT JOIN counters t ON t.email_key = LOWER(m.email)
  WHERE NOT (SELECT needs_go_fold FROM fold_check)
)`

// Partitioning the two inputs avoids nested-loop scans when PostgreSQL underestimates the JSON roster.
const postgresBadgeAttribution = `member_counters AS (
  SELECT m.pos, m.email, m.comment, m.enabled, LOWER(m.email COLLATE "C") AS email_key,
    NULL AS total, NULL AS expiry_time, NULL AS used
  FROM members m WHERE NOT (SELECT needs_go_fold FROM fold_check)
  UNION ALL
  SELECT NULL, NULL, NULL, NULL, t.email_key, t.total, t.expiry_time, t.used
  FROM counters t
), attributed AS (
  SELECT pos, email, comment, enabled,
    MAX(total) OVER email_partition AS total,
    MAX(expiry_time) OVER email_partition AS expiry_time,
    MAX(used) OVER email_partition AS used
  FROM member_counters
  WINDOW email_partition AS (PARTITION BY email_key)
)`

func (s *InboundService) legacyInboundBadgePage(db *gorm.DB, ib *model.Inbound, q inbounddetails.Query, online []string, now, expires, quota int64) ([]inbounddetails.InboundBadgeClient, int, error) {
	var projection struct {
		Settings string
	}
	if err := db.Model(&model.Inbound{}).Select("settings").Where("id = ? AND user_id = ?", ib.Id, ib.UserId).Take(&projection).Error; err != nil {
		return nil, 0, err
	}
	var settings struct {
		Clients json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal([]byte(projection.Settings), &settings); err != nil {
		return nil, 0, nil
	}
	clients := bytes.TrimSpace(settings.Clients)
	if len(clients) == 0 || clients[0] != '[' {
		return nil, 0, nil
	}
	if err := attachClientStats(db, []*model.Inbound{ib}, summaryTrafficColumns...); err != nil {
		return nil, 0, err
	}
	if _, err := s.loadBackfilledClientStats(db, []*model.Inbound{ib}, summaryTrafficColumns...); err != nil {
		return nil, 0, err
	}
	if err := overlayInboundSummaryTraffic(db, []*model.Inbound{ib}); err != nil {
		return nil, 0, err
	}
	traffic := make(map[string]inboundsummary.Traffic, len(ib.ClientStats))
	for _, row := range ib.ClientStats {
		traffic[strings.ToLower(row.Email)] = inboundsummary.Traffic{
			Email: row.Email, Total: row.Total, Up: row.Up, Down: row.Down, ExpiryTime: row.ExpiryTime,
		}
	}
	onlineSet := make(map[string]struct{}, len(online))
	for _, email := range online {
		onlineSet[email] = struct{}{}
	}
	dec := json.NewDecoder(bytes.NewReader(clients))
	if _, err := dec.Token(); err != nil {
		return nil, 0, err
	}
	items := make([]inbounddetails.InboundBadgeClient, 0, q.PageSize)
	total := 0
	for dec.More() {
		if err := db.Statement.Context.Err(); err != nil {
			return nil, 0, err
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, 0, err
		}
		member, valid := decodeSummaryMembership(raw)
		if !valid {
			continue
		}
		stats := traffic[strings.ToLower(member.Email)]
		category, expiring := inboundsummary.Classify(ib.Enable, member, stats, now, expires, quota)
		_, isOnline := onlineSet[member.Email]
		match := q.Category == inbounddetails.All || q.Category == inbounddetails.Category(category) ||
			(q.Category == inbounddetails.Expiring && expiring) ||
			(q.Category == inbounddetails.Online && category == "active" && isOnline)
		if match {
			if total >= q.Offset && len(items) < q.PageSize {
				var fields struct {
					Comment string `json:"comment"`
				}
				_ = json.Unmarshal(raw, &fields)
				items = append(items, inbounddetails.InboundBadgeClient{Email: member.Email, Comment: fields.Comment})
			}
			total++
		}
	}
	return items, total, nil
}
