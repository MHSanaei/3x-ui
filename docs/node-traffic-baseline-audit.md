# Auditing per-node client traffic baselines

Run the query against a read-only connection to the master database. It works with SQLite and PostgreSQL and reports counts by configured node ID without returning email addresses. Each row falls into one combination of the classifications.

```sql
WITH baseline_class AS (
    SELECT t.node_id,
           CASE
               WHEN n.id IS NULL THEN 'missing node'
               WHEN n.enable THEN 'enabled node'
               ELSE 'disabled node'
           END AS peer_state,
           CASE
               WHEN c.id IS NULL THEN 'missing client'
               WHEN EXISTS (
                   SELECT 1 FROM client_inbounds ci
                   JOIN inbounds i ON i.id = ci.inbound_id
                   WHERE ci.client_id = c.id AND i.node_id = t.node_id
               ) THEN 'attached to this node'
               WHEN EXISTS (
                   SELECT 1 FROM client_inbounds ci
                   WHERE ci.client_id = c.id
               ) THEN 'has other or dangling links'
               WHEN c.sync_orphaned_at > 0 THEN 'sync orphan marked'
               ELSE 'unattached client'
           END AS ownership,
           CASE WHEN ct.id IS NULL THEN 0 ELSE 1 END AS has_local_traffic,
           CASE WHEN EXISTS (
               SELECT 1 FROM node_pending_resets r
               WHERE r.node_id = t.node_id AND r.email = t.email
           ) OR EXISTS (
               SELECT 1 FROM node_pending_client_deletes d
               WHERE d.node_id = t.node_id AND d.email = t.email
           ) OR EXISTS (
               SELECT 1 FROM node_pending_depletions d
               WHERE d.node_id = t.node_id AND d.email = t.email
           ) THEN 1 ELSE 0 END AS pending_delivery,
           CASE WHEN t.dipped_while_frozen THEN 1 ELSE 0 END AS frozen_dip
    FROM node_client_traffics t
    LEFT JOIN nodes n ON n.id = t.node_id
    LEFT JOIN clients c ON c.email = t.email
    LEFT JOIN client_traffics ct ON ct.email = t.email
)
SELECT node_id, peer_state, ownership, has_local_traffic, pending_delivery,
       frozen_dip, COUNT(*) AS baselines
FROM baseline_class
GROUP BY node_id, peer_state, ownership, has_local_traffic, pending_delivery, frozen_dip
ORDER BY node_id, peer_state, ownership, has_local_traffic, pending_delivery, frozen_dip;
```

The baseline table lacks an age and client-incarnation field. An empty client or membership lookup cannot establish deletion provenance. Include node reachability, retained traffic, any active move, and outstanding reset/deletion/depletion work when reviewing a candidate. A frozen counter dip can be renewal evidence. A baseline already associated with a recreated email may be indistinguishable from ordinary usage.

Keep unknown rows for audit. Any opt-in cleanup of reviewed rows needs positive evidence of retirement, a bounded transaction that rechecks ownership and database generation, and counts of committed changes. Use a disposable copy to validate that policy before considering production data.

## Cross-table historical-row classification (read-only)

Run these queries against a read-only connection (or a disposable restored copy) to classify `client_traffics`, `inbound_client_ips`, `client_global_traffics`, `node_client_ips`, and `client_hwids` without returning emails or raw subscription IDs. Repeat after ordinary churn on a deployed build to distinguish growing leaks from static pre-upgrade cohorts.

```sql
-- 1. client_traffics: email-keyed shared rows; inbound_id is a hint (#5958 preserves rows across detach/reuse).
SELECT
    CASE WHEN c.id IS NULL THEN 'missing normalized client'
         WHEN EXISTS (SELECT 1 FROM client_inbounds ci WHERE ci.client_id = c.id) THEN 'attached client'
         WHEN c.sync_orphaned_at > 0 THEN 'sync orphan marked'
         ELSE 'unattached client'
    END AS ownership,
    CASE WHEN ct.inbound_id = 0 THEN 'inbound_id=0'
         WHEN i.id IS NULL THEN 'stale inbound_id hint'
         ELSE 'live inbound_id'
    END AS inbound_hint,
    CASE WHEN ct.up > 0 OR ct.down > 0 THEN 1 ELSE 0 END AS has_bytes,
    COUNT(*) AS rows
FROM client_traffics ct
LEFT JOIN clients c ON c.email = ct.email
LEFT JOIN inbounds i ON i.id = ct.inbound_id
GROUP BY 1, 2, 3
ORDER BY 1, 2, 3;

-- 2. inbound_client_ips: distinguish empty/NULL, JSON-array timestamped blobs (handled by 30m retention), and legacy unparseable blobs.
SELECT
    CASE WHEN c.id IS NULL THEN 'missing normalized client' ELSE 'has client' END AS ownership,
    CASE WHEN ici.ips IS NULL OR ici.ips = '' THEN 'empty_or_null'
         WHEN SUBSTR(LTRIM(ici.ips), 1, 1) = '[' THEN 'json_array'
         ELSE 'legacy_unparseable'
    END AS blob_shape,
    COUNT(*) AS rows
FROM inbound_client_ips ici
LEFT JOIN clients c ON c.email = ici.client_email
GROUP BY 1, 2
ORDER BY 1, 2;

-- 3. client_global_traffics: loadGlobalTrafficBindings intentionally LEFT JOINs clients from client_traffics;
-- check both clients and client_traffics before treating a row as unowned.
SELECT
    CASE WHEN c.id IS NOT NULL THEN 'has client'
         WHEN ct.id IS NOT NULL THEN 'recordless client_traffics binding'
         ELSE 'missing client and traffic'
    END AS binding_state,
    CASE WHEN cgt.up > 0 OR cgt.down > 0 THEN 1 ELSE 0 END AS has_bytes,
    COUNT(DISTINCT cgt.master_guid) AS master_guids,
    COUNT(*) AS rows
FROM client_global_traffics cgt
LEFT JOIN clients c ON c.email = cgt.email
LEFT JOIN client_traffics ct ON ct.email = cgt.email
GROUP BY 1, 2
ORDER BY 1, 2;

-- 4. node_client_ips: verify node_guid alignment against nodes.guid / local panelGuid and client ownership.
SELECT
    CASE WHEN c.id IS NULL THEN 'missing normalized client' ELSE 'has client' END AS ownership,
    CASE WHEN EXISTS (SELECT 1 FROM nodes n WHERE n.guid = nci.node_guid) THEN 'registered node'
         WHEN EXISTS (SELECT 1 FROM settings s WHERE s.key = 'panelGuid' AND s.value = nci.node_guid) THEN 'local panel'
         ELSE 'unknown guid'
    END AS origin_state,
    COUNT(*) AS rows
FROM node_client_ips nci
LEFT JOIN clients c ON c.email = nci.email
GROUP BY 1, 2
ORDER BY 1, 2;

-- 5. client_hwids: match normalized SubIDs (note: SQL TRIM only strips spaces; check tabs/CR/LF and sync-orphan retention offline).
SELECT
    CASE WHEN EXISTS (
             SELECT 1 FROM clients c
             WHERE c.sub_id <> '' AND TRIM(c.sub_id) = TRIM(h.sub_id) AND c.sync_orphaned_at = 0
         ) THEN 'owned active or unattached'
         WHEN EXISTS (
             SELECT 1 FROM clients c
             WHERE c.sub_id <> '' AND TRIM(c.sub_id) = TRIM(h.sub_id) AND c.sync_orphaned_at > 0
         ) THEN 'sync orphan retained'
         ELSE 'no normalized clients.sub_id match'
    END AS ownership,
    CASE WHEN h.blocked THEN 1 ELSE 0 END AS blocked,
    COUNT(*) AS rows
FROM client_hwids h
GROUP BY 1, 2
ORDER BY 1, 2;
```

### Interpretation and safe operator remediation guardrails

- **Do not run a blind `NOT EXISTS (clients)` delete:** `keepTraffic=1` intentionally retains `client_traffics`, `client_global_traffics`, `inbound_client_ips`, `node_client_traffics`, and `node_client_ips` without a provenance flag; portable imports can reuse retained traffic; `client_traffics.inbound_id` is a hint that must survive inbound deletion; disabled/offline nodes keep baselines until re-enabled or deleted; sync-orphan retirement intentionally retains HWIDs; and legacy settings-only clients may exist only inside `inbounds.settings`.
- **Legacy settings JSON check:** inspect `inbounds.settings` in a single offline read-only pass on a restored copy (never run per-orphan settings scans on the live writer) and report any unparseable `settings` rows separately rather than assuming absence.
- **Pending work check:** include `node_pending_resets`, `node_pending_client_deletes`, `node_pending_depletions`, `node_pending_replica_retirements`, and active inbound moves when classifying any candidate identity.
- **Operator-approved offline cleanup only:** if positive retirement evidence exists (for example, confirmed permanent deletion or historical email rename with no retention intent), first test on a disposable restored backup, pause panel and node synchronization writers, verify database identity/generation, delete only explicit reviewed primary keys whose expected identity/content and non-ownership still hold in small transactions, log committed counts, and skip any newly owned, refreshed, pending, or ambiguous row. Leave unknown cohorts audit-only and do not run `VACUUM FULL` or `REINDEX` from service jobs.
