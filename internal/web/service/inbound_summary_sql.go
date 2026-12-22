package service

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

type inboundSummaryAggregate struct {
	ID int
	inboundsummary.Counts
	Online         int
	NextRefreshAt  int64
	Network        string
	AllowedNetwork string
	UDP            bool
	Fallback       string
}

func readInboundSummaryAggregates(db *gorm.DB, userID int, ids []int, presence map[int]int, online [][]string, now time.Time, settings inboundSummarySettings) (map[int]inboundSummaryAggregate, error) {
	result := make(map[int]inboundSummaryAggregate, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	onlineJSON, err := json.Marshal(online)
	if err != nil {
		return nil, err
	}
	scopeJSON, err := json.Marshal(presence)
	if err != nil {
		return nil, err
	}
	source, attribution := sqliteSummarySource, sqliteSummaryTraffic
	if db.Name() == database.DialectPostgres {
		var server struct {
			Version   int
			ASCIIFold bool `gorm:"column:ascii_fold"`
		}
		if err := db.Raw("SELECT CAST(current_setting('server_version_num') AS integer) AS version, LOWER('ABCDEFGHIJKLMNOPQRSTUVWXYZ') = 'abcdefghijklmnopqrstuvwxyz' AS ascii_fold").Scan(&server).Error; err != nil {
			return nil, err
		}
		if server.Version < 160000 || !server.ASCIIFold {
			reason := "postgres_legacy_json"
			if !server.ASCIIFold {
				reason = "postgres_collation"
			}
			for _, id := range ids {
				result[id] = inboundSummaryAggregate{ID: id, Fallback: reason}
			}
			return result, nil
		}
		source, attribution = postgresSummarySource, postgresSummaryTraffic
	}
	query := "WITH " + source + inboundSummaryGlobals + attribution + inboundSummaryClassification
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []inboundSummaryAggregate
		if err := db.Raw(query, userID, batch, string(scopeJSON), string(onlineJSON), globalTrafficFreshSince(now), now.UnixMilli(),
			settings.expireDiff, settings.trafficDiff).Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("aggregate inbound summaries: %w", err)
		}
		for _, row := range rows {
			result[row.ID] = row
		}
	}
	if len(result) != len(ids) {
		return nil, fmt.Errorf("incomplete inbound summary aggregation")
	}
	return result, nil
}

const sqliteSummarySource = `
scope AS MATERIALIZED (
  SELECT id, COALESCE(enable,FALSE) AS enable, CASE WHEN json_valid(COALESCE(NULLIF(settings,''),'{}'))
    THEN jsonb(COALESCE(NULLIF(settings,''),'{}')) END AS doc
  FROM inbounds WHERE user_id = ? AND id IN ?
), documents AS MATERIALIZED (
  SELECT id, enable, doc IS NOT NULL AS document_ok,
    CASE WHEN json_type(doc,'$.clients') = 'array' THEN jsonb_extract(doc, '$.clients') END AS roster,
    COALESCE(json_array_length(doc,'$.clients'),0) AS roster_length,
    json_type(doc,'$.clients') IN ('array','null') OR json_type(doc,'$.clients') IS NULL AS roster_type_ok,
    NOT EXISTS (
      SELECT 1 FROM json_each(doc)
      WHERE LOWER(key) IN ('clients','network','allowednetwork','udp') OR OCTET_LENGTH(key) <> LENGTH(key)
      GROUP BY key HAVING COUNT(*) > 1 OR key NOT IN ('clients','network','allowedNetwork','udp')
    ) AS root_keys_ok,
    CASE WHEN json_type(doc,'$.network')='text' THEN json_extract(doc,'$.network') ELSE '' END AS network,
    CASE WHEN json_type(doc,'$.allowedNetwork')='text' THEN json_extract(doc,'$.allowedNetwork') ELSE '' END AS allowed_network,
    COALESCE(json_type(doc,'$.udp')='true',FALSE) AS udp
  FROM scope
), members AS MATERIALIZED (
  SELECT d.id, json_extract(m.value, '$.email') AS email, json_extract(m.value, '$.enable') AS enabled,
    m.type = 'object' AND json_type(m.value,'$.email') = 'text' AND json_type(m.value,'$.enable') IN ('true','false')
      AND (SELECT COUNT(*) FROM json_each(m.value) WHERE key IN ('email','enable')) = 2 AS valid
  FROM documents d CROSS JOIN jsonb_each(d.roster) m
  WHERE m.type = 'object'
), observed AS MATERIALIZED (
  SELECT CAST(key AS integer) AS id, value AS group_id FROM json_each(?)
), online_emails AS MATERIALIZED (
  SELECT g.key AS group_id, e.value AS email FROM json_each(?) g CROSS JOIN json_each(g.value) e
),
`

const postgresSummarySource = `
scope AS MATERIALIZED (
  SELECT id, COALESCE(enable,FALSE) AS enable FROM inbounds WHERE user_id = ? AND id IN ?
), documents AS MATERIALIZED (
  SELECT s.id, doc IS NOT NULL AS document_ok,
    CASE WHEN jsonb_typeof(doc->'clients')='array' THEN doc->'clients' END AS roster,
    CASE WHEN jsonb_typeof(doc->'clients')='array' THEN jsonb_array_length(doc->'clients') ELSE 0 END AS roster_length,
    jsonb_typeof(doc->'clients') IN ('array','null') OR doc->'clients' IS NULL AS roster_type_ok,
    NOT EXISTS (SELECT 1 FROM jsonb_object_keys(CASE WHEN jsonb_typeof(doc)='object' THEN doc ELSE '{}'::jsonb END) AS k(key)
      WHERE (LOWER(key COLLATE "C") IN ('clients','network','allowednetwork','udp')
        AND key NOT IN ('clients','network','allowedNetwork','udp')) OR OCTET_LENGTH(key) <> LENGTH(key)) AS root_keys_ok,
    CASE WHEN jsonb_typeof(doc->'network')='string' THEN doc->>'network' ELSE '' END AS network,
    CASE WHEN jsonb_typeof(doc->'allowedNetwork')='string' THEN doc->>'allowedNetwork' ELSE '' END AS allowed_network,
    COALESCE(doc->'udp' = 'true'::jsonb,FALSE) AS udp
  FROM scope s JOIN inbounds i ON i.id=s.id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN pg_input_is_valid(COALESCE(NULLIF(i.settings,''),'{}'),'jsonb')
      THEN CAST(COALESCE(NULLIF(i.settings,''),'{}') AS jsonb) END AS doc OFFSET 0
  ) parsed
), members AS MATERIALIZED (
  SELECT d.id, m.value->>'email' AS email, (m.value->>'enable')='true' AS enabled,
    jsonb_typeof(m.value->'email')='string' AND jsonb_typeof(m.value->'enable')='boolean' AS valid
  FROM documents d CROSS JOIN LATERAL jsonb_array_elements(d.roster) m
), observed AS MATERIALIZED (
  SELECT CAST(key AS integer) AS id, CAST(value AS integer) AS group_id FROM jsonb_each_text(CAST(? AS jsonb))
), online_emails AS MATERIALIZED (
  SELECT CAST(g.pos - 1 AS integer) AS group_id, e.value AS email
  FROM jsonb_array_elements(CAST(? AS jsonb)) WITH ORDINALITY g(value,pos)
  CROSS JOIN LATERAL jsonb_array_elements_text(g.value) e
),
`

const inboundSummaryGlobals = `
globals AS MATERIALIZED (
  SELECT email, MAX(up) AS up, MAX(down) AS down
  FROM client_global_traffics WHERE updated_at >= ? GROUP BY email
), thresholds AS (
  SELECT CAST(? AS bigint) AS now, CAST(? AS bigint) AS expires, CAST(? AS bigint) AS quota
),
`

// The canonical counter is either the own row or the sibling backfill unless an
// own counter has a competing spelling. Ambiguous rows use the legacy ranking.
const sqliteSummaryTraffic = `
sizes AS (
  SELECT ci.inbound_id AS id, COUNT(*) AS normalized_size
  FROM client_inbounds ci JOIN scope s ON s.id=ci.inbound_id GROUP BY ci.inbound_id
), untrusted_counters AS (
  SELECT DISTINCT t.inbound_id AS scope_id FROM client_traffics t JOIN scope s ON s.id=t.inbound_id
  WHERE s.enable AND t.email <> '' AND (OCTET_LENGTH(t.email) <> LENGTH(t.email) OR EXISTS (
    SELECT 1 FROM clients alias
    JOIN client_inbounds ci ON ci.client_id=alias.id AND ci.inbound_id=s.id
    WHERE LOWER(alias.email)=LOWER(t.email) AND alias.email <> t.email
  ))
), values_by_member AS (
  SELECT m.id, m.email, m.enabled, c.id AS client_id, s.enable AS inbound_enabled,
    ci.client_id IS NOT NULL AND COALESCE(m.valid,FALSE) AND m.email <> ''
      AND OCTET_LENGTH(m.email)=LENGTH(m.email)
      AND OCTET_LENGTH(c.email)=LENGTH(c.email) AS matched,
    COALESCE(t.total,0) AS total, COALESCE(t.expiry_time,0) AS expiry,
    CAST(CASE WHEN g.up > COALESCE(t.up,0) THEN g.up ELSE COALESCE(t.up,0) END AS DOUBLE PRECISION) +
    CAST(CASE WHEN g.down > COALESCE(t.down,0) THEN g.down ELSE COALESCE(t.down,0) END AS DOUBLE PRECISION) AS used,
    e.email IS NOT NULL AS online
  FROM members m JOIN scope s ON s.id=m.id
  LEFT JOIN clients c ON LOWER(c.email)=LOWER(m.email)
  LEFT JOIN client_inbounds ci ON ci.client_id=c.id AND ci.inbound_id=m.id
  LEFT JOIN client_traffics t ON s.enable AND t.email=c.email
  LEFT JOIN globals g ON g.email=t.email
  LEFT JOIN observed o ON o.id=m.id
  LEFT JOIN online_emails e ON e.group_id=o.group_id AND e.email=m.email
),`

const postgresSummaryTraffic = `
normalized AS MATERIALIZED (
  SELECT ci.inbound_id AS id, LOWER(c.email) AS email_key, c.email, ci.client_id, s.enable,
    COALESCE(t.total,0) AS total, COALESCE(t.expiry_time,0) AS expiry,
    CAST(CASE WHEN g.up > COALESCE(t.up,0) THEN g.up ELSE COALESCE(t.up,0) END AS DOUBLE PRECISION) +
    CAST(CASE WHEN g.down > COALESCE(t.down,0) THEN g.down ELSE COALESCE(t.down,0) END AS DOUBLE PRECISION) AS used
  FROM client_inbounds ci JOIN scope s ON s.id=ci.inbound_id LEFT JOIN clients c ON c.id=ci.client_id
    LEFT JOIN client_traffics t ON s.enable AND t.email=c.email LEFT JOIN globals g ON g.email=t.email
), sizes AS (
  SELECT id, COUNT(*) AS normalized_size FROM normalized GROUP BY id
), untrusted_counters AS (
  SELECT t.inbound_id AS scope_id FROM client_traffics t JOIN scope s ON s.id=t.inbound_id
  WHERE s.enable AND OCTET_LENGTH(t.email) <> LENGTH(t.email)
  UNION
  SELECT t.inbound_id FROM client_traffics t JOIN normalized n ON n.id=t.inbound_id AND n.email_key=LOWER(t.email)
  WHERE n.enable AND t.email <> n.email AND t.email <> ''
), membership_match AS MATERIALIZED (
  SELECT m.id, m.email, m.enabled, n.client_id, m.valid, n.email AS canonical,
    n.total, n.expiry, n.used
  FROM members m LEFT JOIN normalized n ON n.id=m.id AND n.email_key=LOWER(m.email)
), values_by_member AS (
  SELECT m.id,m.email,m.enabled,m.client_id,s.enable AS inbound_enabled,
    m.client_id IS NOT NULL AND COALESCE(m.valid,FALSE) AND m.email <> ''
      AND OCTET_LENGTH(m.email)=LENGTH(m.email) AND OCTET_LENGTH(m.canonical)=LENGTH(m.canonical) AS matched,
    COALESCE(m.total,0) AS total, COALESCE(m.expiry,0) AS expiry, COALESCE(m.used,0) AS used,
    e.email IS NOT NULL AS online
  FROM membership_match m JOIN scope s ON s.id=m.id
    LEFT JOIN observed o ON o.id=m.id
    LEFT JOIN online_emails e ON e.group_id=o.group_id AND e.email=m.email
),`

// Compare complete roster and distinct link counts to detect unmatched entries
// and duplicate identities, then apply the same float64 thresholds as Classify.
const inboundSummaryClassification = `
classified AS (
  SELECT v.*, p.now, p.expires,
    CASE WHEN NOT inbound_enabled THEN 'disabled'
      WHEN (total > 0 AND used >= CAST(total AS DOUBLE PRECISION)) OR (expiry > 0 AND expiry <= p.now) THEN 'depleted'
      WHEN NOT enabled THEN 'disabled' ELSE 'active' END AS category,
    (CASE WHEN expiry > 0 THEN expiry - p.now < p.expires ELSE FALSE END) OR (total > 0 AND CAST(total AS DOUBLE PRECISION) - used < p.quota) AS expiring
  FROM values_by_member v CROSS JOIN thresholds p
), aggregates AS MATERIALIZED (
  SELECT id, COUNT(*) AS total,
    COUNT(DISTINCT client_id) AS unique_members, COUNT(*) FILTER (WHERE matched) AS matched,
    COUNT(*) FILTER (WHERE category='active') AS active,
    COUNT(*) FILTER (WHERE category='disabled') AS disabled,
    COUNT(*) FILTER (WHERE category='depleted') AS depleted,
    COUNT(*) FILTER (WHERE category='active' AND expiring) AS expiring,
    COUNT(*) FILTER (WHERE category='active' AND online) AS online,
    MIN(CASE WHEN inbound_enabled AND category <> 'depleted' AND expiry > now THEN
      CASE WHEN category='active' AND NOT expiring AND expires > 0 THEN expiry-expires+1 ELSE expiry END END) AS next_refresh_at
  FROM classified GROUP BY id
)
SELECT d.id, COALESCE(a.total,0) AS total, COALESCE(a.active,0) AS active,
  COALESCE(a.disabled,0) AS disabled, COALESCE(a.depleted,0) AS depleted,
  COALESCE(a.expiring,0) AS expiring, COALESCE(a.online,0) AS online, COALESCE(a.next_refresh_at,0) AS next_refresh_at,
  d.network, d.allowed_network, d.udp,
  CASE WHEN NOT d.document_ok OR NOT d.root_keys_ok OR NOT d.roster_type_ok THEN 'settings_shape'
       WHEN COALESCE(a.total,0) <> d.roster_length
         OR COALESCE(a.total,0) <> COALESCE(a.unique_members,0)
         OR COALESCE(a.total,0) <> COALESCE(a.matched,0)
         OR COALESCE(a.total,0) <> COALESCE(z.normalized_size,0) THEN 'membership'
       WHEN u.scope_id IS NOT NULL THEN 'counter_identity'
       ELSE '' END AS fallback
FROM documents d
LEFT JOIN aggregates a ON a.id=d.id
LEFT JOIN sizes z ON z.id=d.id
LEFT JOIN untrusted_counters u ON u.scope_id=d.id
`
