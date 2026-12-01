package service

import "gorm.io/gorm"

type nodeDashboardCounts[K int | string] struct {
	Bucket        K
	InboundCount  int
	ClientCount   int
	DepletedCount int
	DisabledCount int
	ActiveCount   int
}

// loadNodeDashboardCounts groups memberships before looking up counters.
// Each bucket is a physical node ID in a flat tree or the effective origin
// GUID in a chained tree. Only the final counts are transferred to Go.
func loadNodeDashboardCounts[K int | string](db, inboundBuckets *gorm.DB, now int64) (map[K]nodeDashboardCounts[K], error) {
	var rows []nodeDashboardCounts[K]
	// The email is unique in client_traffics; its inbound_id can be stale.
	// A missing client still counts as a membership, but has no status.
	// Subtract the nonnegative operand from the positive quota to keep the
	// comparison exact without overflowing a signed 64-bit sum.
	err := db.Raw(`
		WITH inbound_buckets AS (?),
		inbound_counts AS (
			SELECT bucket, COUNT(*) AS inbound_count
			FROM inbound_buckets GROUP BY bucket
		),
		memberships AS (
			SELECT DISTINCT b.bucket, ci.client_id
			FROM inbound_buckets b
			JOIN client_inbounds ci ON ci.inbound_id = b.inbound_id
			WHERE b.node_id IS NOT NULL
		),
		classified AS (
			SELECT m.bucket, CASE
				WHEN c.id IS NULL THEN NULL
				WHEN ct.expiry_time > 0 AND ct.expiry_time <= ? THEN 'depleted'
				WHEN CASE
					WHEN COALESCE(ct.total, 0) <= 0 THEN FALSE
					WHEN COALESCE(ct.down, 0) >= 0 THEN COALESCE(ct.up, 0) >= ct.total - COALESCE(ct.down, 0)
					WHEN COALESCE(ct.up, 0) >= 0 THEN COALESCE(ct.down, 0) >= ct.total - COALESCE(ct.up, 0)
					ELSE FALSE
				END THEN 'depleted'
				WHEN NOT COALESCE(c.enable, FALSE) THEN 'disabled'
				ELSE 'active'
			END AS status
			FROM memberships m
			LEFT JOIN clients c ON c.id = m.client_id
			LEFT JOIN client_traffics ct ON ct.email = c.email
		),
		client_counts AS (
			SELECT bucket, COUNT(*) AS client_count,
				COUNT(CASE WHEN status = 'depleted' THEN 1 END) AS depleted_count,
				COUNT(CASE WHEN status = 'disabled' THEN 1 END) AS disabled_count,
				COUNT(CASE WHEN status = 'active' THEN 1 END) AS active_count
			FROM classified GROUP BY bucket
		)
		SELECT i.bucket, i.inbound_count, COALESCE(c.client_count, 0) AS client_count,
			COALESCE(c.depleted_count, 0) AS depleted_count, COALESCE(c.disabled_count, 0) AS disabled_count,
			COALESCE(c.active_count, 0) AS active_count
		FROM inbound_counts i LEFT JOIN client_counts c ON c.bucket = i.bucket
	`, inboundBuckets, now).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	counts := make(map[K]nodeDashboardCounts[K], len(rows))
	for _, row := range rows {
		counts[row.Bucket] = row
	}
	return counts, nil
}
