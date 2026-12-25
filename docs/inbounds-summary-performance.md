# Inbounds summary benchmark for #7407

Phase 5 adds benchmark and replay fixtures. The Inbounds route defaults to the summary API. The replay fixture can still select the legacy path with `summaryMode={false}`. The authenticated HTTP fixture compares two routes on one build, with `/panel/api/inbounds/list/slim` as the baseline and `/panel/api/inbounds/summary` as the candidate. The browser pairs the legacy and summary modes of the same checkout. It replays API responses in an isolated frontend fixture and can run against a development server or a production-mode build of that fixture.

## Reproduce and capture raw samples

Run from a clean checkout. The HTTP log includes the Git revision and tracked worktree state, Go and database versions, process limits, fixture version, layout, run order, raw sample metrics and errors. The deterministic fixture uses sequential client IDs. The smoke run checks 1,000 shared memberships and an alternate topology with 800 memberships containing disjoint single-inbound clients, a shared remote node and an unsupported Mixed inbound. Each measured response is decoded and checked per inbound after timing. Every paired sample must meet the payload-reduction threshold.

```sh
set -o pipefail
mkdir -p /tmp/summary-replay
GIN_MODE=release GOMAXPROCS=2 GOMEMLIMIT=4GiB XUI_SUMMARY_SCALE_TEST=1 \
  go test ./internal/web/controller -run '^TestAuthenticatedInboundSummaryScale$' -v -count=1 \
  | tee /tmp/summary-replay/http.log
```

Without flags the test exercises both small layouts. Scale mode adds 10k, 54k and 108k shared-membership cases with 31 matched samples per route and three warm-ups per route. Set `XUI_SUMMARY_SAMPLES` and `XUI_SUMMARY_WARMUPS` to increase those counts for tail measurements. Runs alternate which route goes first and report p50, p95 and p99. Report sample sizes alongside percentiles. With 31 samples, nearest-rank p99 remains the maximum.

Use a disposable PostgreSQL database with `XUI_DB_TYPE=postgres` and `XUI_DB_DSN`. The fixture uses a separate schema per case. Set `XUI_SUMMARY_CONTENTION_TEST=1` for the two-reader, sort-write and exact-accounting fixture at 54k. Combine it with scale mode to include 108k. Set `XUI_SUMMARY_PROD_SHAPE_TEST=1` to include the larger inbound-count fixtures modeled on production and compare exact per-inbound counts. Set `XUI_SUMMARY_GIT` if the checkout requires a different Git executable, such as Git for Windows in a Windows-owned worktree accessed from WSL.

Generate the 54k payloads and run the browser probe. JSONL metadata records the build mode, exact revision, tool versions and payload SHA-256. Each sample records the requested routes and metrics. The probe waits for the exact desktop total and active counts and checks the total in mobile's stats modal. It rejects unexpected API requests and checks both modes' VLESS edit action under a delayed Nodes failure. The summary mode also verifies pagination with the returned revision. Heap at readiness is a snapshot. Retained heap requires a separate churn test.

```sh
GIN_MODE=release XUI_SUMMARY_PAYLOAD_DIR=/tmp/summary-replay \
  go test ./internal/web/controller -run '^TestAuthenticatedInboundSummaryScale$' -v -count=1 \
  | tee /tmp/summary-replay/payload-http.log
node frontend/tools/inbounds-summary-browser.mjs /tmp/summary-replay development 5 \
  > /tmp/summary-replay/browser-dev.jsonl
node frontend/tools/inbounds-summary-browser.mjs /tmp/summary-replay production 5 \
  > /tmp/summary-replay/browser-production.jsonl
node --test frontend/tools/inbounds-summary-bench.test.mjs
```

Chrome is the default browser. Set `XUI_SUMMARY_CHROME_CHANNEL` to use another installed Chromium channel. The Node synthetic test is also run in frontend CI. The standalone service probes are available through `BenchmarkSlimInboundList` and `BenchmarkInboundListStats`.

## Pinned smoke run on the rebuilt branch

The [raw SQLite HTTP log](benchmarks/inbounds-summary/sqlite-http.txt) pins the harness at `51eb0c63c11c6498cb259785638358bef3ecd933` on base `563bf224`. Three samples per route and cache state, with two warm-ups per route, passed per-inbound parity at 54k and 108k on SQLite 3.54.1. At 54k, decoded responses were 17,640,115 and 11,458 bytes for legacy and summary. At 108k, they were 35,325,115 and 11,458 bytes. Background activity on the host was uncontrolled. Use this run for reproducibility and payload comparisons.

The [raw PostgreSQL smoke log](benchmarks/inbounds-summary/postgres-http-smoke.txt) pins the harness at `dc8fbfebe09096536d7092228a93f81413583211`. Both default layouts passed on disposable PostgreSQL 16.15: 1,000 shared memberships and 800 mixed memberships, with per-inbound parity and a payload reduction check in each cache state. The PostgreSQL CI job runs these two cases in a separate step alongside the existing summary and badge regressions.

The [raw Chrome replay](benchmarks/inbounds-summary/chrome-production.jsonl) pins the production-mode fixture at `a9a4daad72f2b3acf97ec96b91a1b4e964d01e18`. Both desktop and mobile checks passed with one measured navigation per variant. The desktop parity pass also covered the edit action, delayed Nodes failure and revision-aware badge continuation. Payload digests are in the metadata record. Both modes reached count readiness before the delayed Hosts response in both scenarios. These single-navigation latency and heap snapshots describe readiness. Retained heap and production timing remain rollout checks.

## Production rollout gates

Keep #7426 and #7427 open for normalized SQL aggregation and representative production acceptance. The current checks cover response shape and payload reduction. Production qualification still requires matched builds against pinned baseline and candidate revisions, sustained 54k/108k master/receiver churn and mutations, SQL plans and rows processed, process RSS and retained browser heap, a live authenticated browser trace, real import/reload, and old-peer E2E. The fixture's production bundle uses replayed APIs.

## Historical results from the earlier phase-5 branch

These aggregates were recorded in `357eb23d620bb8ce30fe60c5209f0446014d48c7` and updated in `9ee399dfd4f0e1de5c4c3fa5204c4560d2dc46e3`. The exact benchmarked checkout SHAs and historical raw samples were not recorded with those results. The earlier browser script used a permissive API fallback and measured the first visible row. Treat the old browser numbers and seven-sample tails as descriptive. Do not combine these measurements with the pinned runs from the rebuilt harness.

### Authenticated HTTP measurements

Measured on an i7-1185G7 laptop with WSL2, Go 1.27.4, bundled SQLite 3.54.1, and
PostgreSQL 16.15. The Go process used two logical processors and a 4 GiB soft
heap limit. The database processes and host were not cgroup-constrained.

Each fixture had 20 inbounds and 5 memberships per distinct client. The 1,000,
10,000, 54,000, and 108,000 cases each ran seven alternating samples for each
route and cache state with zero request errors. Cold runs invalidated the slim
settings projection before every request. Warm runs primed both routes.
The fixture checks exact membership counts, disabled-inbound zero, unknown
online coverage, and the absence of member projections in summary responses.

| Engine     | Memberships | Decoded bytes, legacy / summary | Gzip bytes, legacy / summary |
| ---------- | ----------: | ------------------------------: | ---------------------------: |
| SQLite     |      54,000 |             17,640,115 / 11,458 |                486,074 / 708 |
| PostgreSQL |      54,000 |             17,640,115 / 11,458 |                486,027 / 711 |
| SQLite     |     108,000 |             35,325,115 / 11,458 |                954,621 / 708 |
| PostgreSQL |     108,000 |             35,325,115 / 11,458 |                954,581 / 711 |

| Engine     | Memberships | Cache | Legacy HTTP p50 / p95 / p99, ms | Summary HTTP p50 / p95 / p99, ms |
| ---------- | ----------: | ----- | ------------------------------: | -------------------------------: |
| SQLite     |      54,000 | Cold  |     1047.67 / 1261.93 / 1261.93 |         712.32 / 795.22 / 795.22 |
| SQLite     |      54,000 | Warm  |        559.77 / 648.15 / 648.15 |         284.14 / 313.32 / 313.32 |
| PostgreSQL |      54,000 | Cold  |     1092.87 / 1234.09 / 1234.09 |       842.49 / 1018.87 / 1018.87 |
| PostgreSQL |      54,000 | Warm  |        689.84 / 834.81 / 834.81 |         364.54 / 377.89 / 377.89 |
| SQLite     |     108,000 | Cold  |     2000.03 / 2782.26 / 2782.26 |      1471.86 / 2182.54 / 2182.54 |
| SQLite     |     108,000 | Warm  |     1183.81 / 1429.39 / 1429.39 |         586.41 / 690.63 / 690.63 |
| PostgreSQL |     108,000 | Cold  |     2496.99 / 2586.56 / 2586.56 |      1908.68 / 2157.79 / 2157.79 |
| PostgreSQL |     108,000 | Warm  |     1437.87 / 1622.90 / 1622.90 |       671.49 / 1022.03 / 1022.03 |

At 54,000 memberships, warm p95 time to first byte fell from 572.21 to
313.20 ms on SQLite and from 739.74 to 377.81 ms on PostgreSQL. SQL calls
rose from 38 to 40, including the two quota-warning setting reads. The
summary still materializes membership-scale inputs server-side. Seven samples
put both p95 and p99 at the maximum and cannot establish production tail latency.

### Browser replay with delayed Hosts

Chrome replayed the recorded 54,000-membership bodies against both frontends
served by local Vite development servers. Hosts was delayed by 5 seconds, the
mobile fixture applied RTL explicitly, and each variant had a warm-up followed
by three alternating measured navigations. These are UI readiness measurements
with replayed API bodies and an injected delay.

| Scenario                        | First visible rows p50, legacy / summary | Initial API calls, legacy / summary | Summary rows before Hosts |
| ------------------------------- | ---------------------------------------: | ----------------------------------: | ------------------------: |
| Desktop, English, dark          |                        7.826 s / 3.035 s |                              11 / 7 |                    3 of 3 |
| Mobile, Persian RTL, ultra-dark |                        7.859 s / 2.584 s |                              11 / 7 |                    3 of 3 |

Legacy rows became visible after Hosts in all six measured navigations. The
candidate made no client identity or legacy list requests before its first
rows. Chromium reported median long-task counts of 12 / 6 on desktop and
11 / 5 on mobile for legacy / summary, respectively.

### Foreground and accounting contention

The warmed 54,000-membership fixture offered two concurrent authenticated
readers per batch while an administrator changed an inbound's subscription
sort index and the normal local writer accounted for one client. It ran seven
alternating batches per route with the Go process pinned to two logical CPUs.
Both engines ended at exactly 1,332 uploaded and 6,943 downloaded bytes for the
accounted client, matching all 14 committed increments.

| Engine     | Operation           | Legacy p50 / p95 / p99, ms | Summary p50 / p95 / p99, ms |
| ---------- | ------------------- | -------------------------: | --------------------------: |
| SQLite     | Foreground mutation |   181.26 / 223.32 / 223.32 |    174.17 / 205.02 / 205.02 |
| SQLite     | Local accounting    |   156.52 / 166.35 / 166.35 |    135.48 / 155.60 / 155.60 |
| PostgreSQL | Foreground mutation |    40.67 / 102.14 / 102.14 |       40.65 / 86.84 / 86.84 |
| PostgreSQL | Local accounting    |   117.71 / 236.44 / 236.44 |     65.98 / 167.24 / 167.24 |

An initial unpinned run overlapped browser development-server startup and
showed SQLite foreground p95 of 377.47 / 799.97 ms. That increase did not recur
in the warmed, CPU-pinned run. Both runs exercised the normal local traffic
writer with exact accounting. A sustained master/receiver load, SQL execution
plans and row counts, and long-duration process RSS remain separate acceptance
checks.

The service benchmark smoke cases ran one measured iteration at 1,000
clients. The shared stats fixture allocated 2,298,752 / 2,416,104 bytes per
operation for legacy / summary, with 39,992 / 22,989 allocations. The
warm slim-settings fixture encoded 140,777 / 1,121 response bytes and took
8.29 / 10.73 ms. These single-iteration probes check the benchmark paths.

Focused SQLite and PostgreSQL service/controller tests, targeted Go race
checks, frontend type checking, browser replay, and the PostgreSQL node
accounting regressions passed. The integrated panel and pinned Xray also
passed the two-panel restart test and the new-master/new-node snapshot
compatibility case. The three older-binary cases were skipped because the
baseline binary was unavailable.
