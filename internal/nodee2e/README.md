# Production-shaped mixed Create benchmark

On a disposable Linux host, build the main and candidate panel binaries and use the same pinned Xray binary for both. Set `XUI_NODE_E2E_PRE_UPGRADE_BINARY`, `XUI_NODE_E2E_BINARY`, `XUI_NODE_E2E_XRAY_BINARY`, and `XUI_NODE_E2E_POSTGRES_DSN`. Use PostgreSQL 18 and a role that can create and drop fixture databases.

Set `XUI_NODE_E2E_RECEIVER_CGROUP_ROOT` to a delegated cgroup v2 directory with writable `receiver-1`, `receiver-2`, and `receiver-3` child groups. Configure a finite `cpu.max` and `memory.max` in each child. The second receiver owns ten inbounds and can be given a lower CPU quota to model the slow peer. The harness starts each receiver in its assigned group before it launches Xray and reuses the same limits across both revisions.

```sh
go test -tags node_load_bench ./internal/nodee2e -run '^TestPairedProductionMixedCreate$' -count=1 -timeout 90m -v
```

The harness runs main/candidate and candidate/main pairs. Each fixture has 23 VLESS inbounds distributed 11+1+10+1, with 106,076 memberships and about 89 MB of initial settings. It reports CRUD request percentiles for cold and warm phases, with and without a blocked receiver delete. Four workers target the same inbounds while each panel forwards 12 live VLESS payloads on a fixed schedule. Each phase checks intermediate durable memberships and live credentials, final deletion, and cumulative traffic in the master and per-receiver baselines. The blocked phase also checks that the tombstone survives a master restart and clears after the receiver is unblocked.
