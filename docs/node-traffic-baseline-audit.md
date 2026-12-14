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
