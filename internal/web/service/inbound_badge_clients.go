package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inbounddetails"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

// GetInboundBadgeClients reads the authorized inbound and page from one database view.
func (s *InboundService) GetInboundBadgeClients(ctx context.Context, userID, inboundID int, q inbounddetails.Query) (inbounddetails.InboundBadgePage, error) {
	generation := database.ConnectionGeneration()
	db := database.GetDB().WithContext(ctx)
	var page inbounddetails.InboundBadgePage
	useLegacy := false
	read := func(tx *gorm.DB) error {
		var ib model.Inbound
		if err := tx.Select("id", "user_id", "enable", "protocol", "tag", "node_id", "origin_node_guid").
			Where("user_id = ?", userID).First(&ib, inboundID).Error; err != nil {
			return err
		}
		now := tx.NowFunc()
		var emails []string
		available := inboundSummaryTracksClients(ib.Protocol)
		virtual := virtualtunnel.IsVirtualInboundProtocol(ib.Protocol)
		var settings inboundSummarySettings
		var err error
		if available {
			settings, err = readInboundSummarySettings(tx)
			if err != nil {
				return err
			}
		}
		if available && q.Category == inbounddetails.Online {
			if virtual {
				online, tags, onlineErr := virtualtunnel.OpenVPNOnline()
				if onlineErr != nil {
					available = false
				} else if slices.Contains(tags, ib.Tag) {
					emails = online
				}
			}
		}
		if available && q.Category == inbounddetails.Online && !virtual {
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
		var rows inboundBadgeRows
		if available {
			if virtual {
				members, loadErr := loadVirtualInboundMembers(tx, []int{ib.Id})
				if loadErr != nil {
					return loadErr
				}
				rows, err = s.legacyInboundBadgePageWithSettings(tx, &ib, virtualInboundClientsJSON(members), q, emails, now.UnixMilli(), globalTrafficFreshSince(now), settings.expireDiff, settings.trafficDiff)
			} else if useLegacy {
				rows, err = s.legacyInboundBadgePage(tx, &ib, q, emails, now.UnixMilli(), globalTrafficFreshSince(now), settings.expireDiff, settings.trafficDiff)
			} else {
				rows, err = s.readInboundBadgePage(tx, &ib, q, emails, now.UnixMilli(), globalTrafficFreshSince(now), settings.expireDiff, settings.trafficDiff)
			}
			if err != nil {
				return err
			}
		}
		page, err = inbounddetails.BuildPage(q, rows.items, rows.total, now.UnixMilli())
		page.Available = available
		scope := fmt.Sprintf("%d:%d:%d:%s:%d:%t:%s", generation, userID, inboundID, q.Category, q.PageSize, available, rows.digest)
		page.Revision = fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
		if q.Revision != "" && (q.Revision != page.Revision || q.Page > 1 && q.Offset >= rows.total) {
			page.Stale = true
			page.Items = []inbounddetails.InboundBadgeClient{}
			page.HasMore = false
		}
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

type inboundBadgeRows struct {
	items  []inbounddetails.InboundBadgeClient
	total  int
	digest string
}

func (s *InboundService) readInboundBadgePage(db *gorm.DB, ib *model.Inbound, q inbounddetails.Query, online []string, now, freshSince, expires, quota int64) (inboundBadgeRows, error) {
	onlineJSON, err := json.Marshal(append([]string{}, online...))
	if err != nil {
		return inboundBadgeRows{}, err
	}
	if bytes.Contains(onlineJSON, []byte(`\u0000`)) {
		return s.legacyInboundBadgePage(db, ib, q, online, now, freshSince, expires, quota)
	}
	members, onlineSource := sqliteBadgeMembers, "SELECT value AS email FROM json_each(?)"
	attribution := sqliteBadgeAttribution
	collation := ""
	digest := "COALESCE(xui_ordered_text_digest(email ORDER BY pos), '')"
	if db.Name() == database.DialectPostgres {
		members, onlineSource = postgresBadgeMembers, "SELECT value AS email FROM json_array_elements_text(CAST(? AS json))"
		attribution = postgresBadgeAttribution
		collation = ` COLLATE "C"`
		digest = "ENCODE(SHA256(CONVERT_TO(COALESCE(STRING_AGG(OCTET_LENGTH(email)::text || ':' || email, '' ORDER BY pos), ''), 'UTF8')), 'hex')"
	}
	var records []struct {
		Email       *string
		Comment     string
		Total       int
		Digest      string
		NeedsGoFold bool
	}
	query := "WITH members AS MATERIALIZED (" + members + "), online_emails AS (" + onlineSource + "), " +
		"traffic_sources AS MATERIALIZED (" + inboundDisplayTrafficSources + "), " +
		fmt.Sprintf(inboundBadgePageQuery, collation, attribution, digest)
	scope := []int{ib.Id}
	err = db.Raw(query, ib.Id, ib.UserId, string(onlineJSON), scope, scope, freshSince,
		ib.Enable, now, now, expires, quota, string(q.Category), q.PageSize, q.Offset).Scan(&records).Error
	if err != nil {
		return inboundBadgeRows{}, err
	}
	rows := inboundBadgeRows{items: make([]inbounddetails.InboundBadgeClient, 0, len(records))}
	for _, row := range records {
		if row.NeedsGoFold {
			return s.legacyInboundBadgePage(db, ib, q, online, now, freshSince, expires, quota)
		}
		rows.total = row.Total
		if row.Total > 0 {
			rows.digest = row.Digest
		}
		if row.Email != nil {
			rows.items = append(rows.items, inbounddetails.InboundBadgeClient{Email: *row.Email, Comment: row.Comment})
		}
	}
	return rows, nil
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
fold_check AS MATERIALIZED (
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
SELECT paged.email, COALESCE(paged.comment, '') AS comment, counts.total, counts.digest, fold.needs_go_fold
FROM (SELECT COUNT(*) AS total, %[3]s AS digest FROM matches) counts
CROSS JOIN fold_check fold
LEFT JOIN (SELECT pos, email, comment FROM matches ORDER BY pos LIMIT ? OFFSET ?) AS paged ON TRUE
ORDER BY paged.pos`

const sqliteBadgeAttribution = `attributed AS (
  SELECT m.pos, m.email, m.comment, m.enabled, t.total, t.expiry_time, t.used
  FROM members m LEFT JOIN counters t ON t.email_key = LOWER(m.email)
  WHERE NOT (SELECT needs_go_fold FROM fold_check)
)`

// Materialize the full join so PostgreSQL cannot reduce it to a nested-loop left join.
const postgresBadgeAttribution = `attributed AS MATERIALIZED (
  SELECT m.pos, m.email, m.comment, m.enabled, t.total, t.expiry_time, t.used
  FROM members m FULL JOIN counters t ON t.email_key = LOWER(m.email COLLATE "C")
  WHERE NOT (SELECT needs_go_fold FROM fold_check)
)`

func (s *InboundService) legacyInboundBadgePage(db *gorm.DB, ib *model.Inbound, q inbounddetails.Query, online []string, now, freshSince, expires, quota int64) (inboundBadgeRows, error) {
	var projection struct {
		Settings string
	}
	if err := db.Model(&model.Inbound{}).Select("settings").Where("id = ? AND user_id = ?", ib.Id, ib.UserId).Take(&projection).Error; err != nil {
		return inboundBadgeRows{}, err
	}
	return s.legacyInboundBadgePageWithSettings(db, ib, projection.Settings, q, online, now, freshSince, expires, quota)
}

func (s *InboundService) legacyInboundBadgePageWithSettings(db *gorm.DB, ib *model.Inbound, settingsJSON string, q inbounddetails.Query, online []string, now, freshSince, expires, quota int64) (inboundBadgeRows, error) {
	var settings struct {
		Clients json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal([]byte(settingsJSON), &settings); err != nil {
		return inboundBadgeRows{}, nil
	}
	clients := bytes.TrimSpace(settings.Clients)
	if len(clients) == 0 || clients[0] != '[' {
		return inboundBadgeRows{}, nil
	}
	trafficIndex, err := buildInboundDisplayTrafficIndex(db, []int{ib.Id}, freshSince)
	if err != nil {
		return inboundBadgeRows{}, err
	}
	trafficLookup := trafficIndex.lookupFor(ib.Id)
	onlineSet := make(map[string]struct{}, len(online))
	for _, email := range online {
		onlineSet[email] = struct{}{}
	}
	dec := json.NewDecoder(bytes.NewReader(clients))
	if _, err := dec.Token(); err != nil {
		return inboundBadgeRows{}, err
	}
	rows := inboundBadgeRows{items: make([]inbounddetails.InboundBadgeClient, 0, q.PageSize)}
	digest := database.NewOrderedTextDigest()
	for dec.More() {
		if err := db.Statement.Context.Err(); err != nil {
			return inboundBadgeRows{}, err
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return inboundBadgeRows{}, err
		}
		member, valid := decodeSummaryMembership(raw)
		if !valid {
			continue
		}
		var stats inboundsummary.Traffic
		if trafficLookup != nil && member.Email != "" {
			stats = trafficLookup(inboundsummary.FoldEmail(member.Email))
		}
		category, expiring := inboundsummary.Classify(ib.Enable, member, stats, now, expires, quota)
		_, isOnline := onlineSet[member.Email]
		match := q.Category == inbounddetails.All || q.Category == inbounddetails.Category(category) ||
			(q.Category == inbounddetails.Expiring && expiring) ||
			(q.Category == inbounddetails.Online && category == "active" && isOnline)
		if match {
			digest.Step(member.Email)
			if rows.total >= q.Offset && len(rows.items) < q.PageSize {
				var fields struct {
					Comment string `json:"comment"`
				}
				_ = json.Unmarshal(raw, &fields)
				rows.items = append(rows.items, inbounddetails.InboundBadgeClient{Email: member.Email, Comment: fields.Comment})
			}
			rows.total++
		}
	}
	if rows.total > 0 {
		rows.digest = digest.Done()
	}
	return rows, nil
}
