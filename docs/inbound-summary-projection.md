# Inbounds summary projection for #7407

Phase 1 ships a compact, read-only response and retains the legacy settings
projection as the authority for displayed membership counts. Legacy rows can
contain blank entries, duplicate entries and non-boolean enable values. The
normalized join records sibling attachments and canonical counters, but its
revision does not certify that it mirrors the displayed settings roster.

The summary reads narrow traffic and identity columns, indexes traffic
directly for classification and avoids building the global overlay index
until a fresh overlay exists. Settings are read in one cancellable query.
Cold projection still reads the stored settings, and both cold and warm
summary requests perform work proportional to the displayed memberships.
A normalized fast path requires a parity check or a durable guarantee that
the normalized projection preserves the displayed roster and its invalidation.

## Reproduce

Run the bearer-authenticated HTTP fixture with a disposable database. It
alternates routes and uses 20 inbounds with five memberships per distinct
client. The scale run logs the decoded and gzip sizes, SQL calls and rows,
request allocations, latency quantiles and representative query plans. Run
the compiled test under a process monitor to capture peak RSS separately.

```sh
go test -c -o /tmp/inbound-summary.test ./internal/web/controller
GOMAXPROCS=2 GOMEMLIMIT=4GiB XUI_SUMMARY_SCALE_TEST=1 \
  /usr/bin/time -v /tmp/inbound-summary.test \
  -test.run '^TestInboundSummaryProjectionScale$' -test.v
```

For PostgreSQL, set `XUI_DB_TYPE=postgres` and `XUI_DB_DSN` to a disposable
database. The fixture isolates each size in a separate schema. The default
test without the scale flag covers the 1,000-membership case.

## Local measurements

WSL2, Go 1.27.4, SQLite 3.54.1 and PostgreSQL 16.15. Each cell compares
the legacy slim route with the summary route. There were seven alternating
requests per route, size and cache state with zero request errors. Cold
samples invalidated the settings projection before each request. Warm
samples primed both routes. SQL rows are the rows reported by GORM. The
allocation delta is process-wide during one HTTP request, including SQL
tracing and gzip. Peak RSS includes both routes, fixtures and all four sizes.

| Engine     | Memberships |     Cold SQL rows |     Warm SQL rows | Cold HTTP p50, ms | Warm HTTP p50, ms |  Warm allocated bytes p50 |
| ---------- | ----------: | ----------------: | ----------------: | ----------------: | ----------------: | ------------------------: |
| SQLite     |       1,000 |     1,444 / 1,444 |     1,426 / 1,424 |     26.74 / 16.26 |      17.31 / 8.21 |     4,401,424 / 2,119,912 |
| SQLite     |      10,000 |   14,044 / 14,044 |   14,026 / 14,024 |   161.92 / 116.96 |     79.15 / 39.39 |   45,578,584 / 21,341,480 |
| SQLite     |      54,000 |   75,644 / 75,644 |   75,626 / 75,624 | 1893.83 / 1463.90 |  1291.27 / 695.49 | 281,976,592 / 132,120,840 |
| SQLite     |     108,000 | 151,244 / 151,244 | 151,226 / 151,224 | 2795.14 / 2412.66 |  1155.21 / 538.77 | 585,324,864 / 286,641,984 |
| PostgreSQL |       1,000 |     1,444 / 1,444 |     1,426 / 1,424 |     23.18 / 15.92 |      15.77 / 8.63 |     4,531,712 / 2,203,216 |
| PostgreSQL |      10,000 |   14,044 / 14,044 |   14,026 / 14,024 |   201.45 / 137.56 |    132.91 / 72.57 |   46,458,848 / 23,207,704 |
| PostgreSQL |      54,000 |   75,644 / 75,644 |   75,626 / 75,624 |   930.56 / 675.93 |   493.46 / 252.78 | 285,358,448 / 137,740,104 |
| PostgreSQL |     108,000 | 151,244 / 151,244 | 151,226 / 151,224 | 1772.62 / 1309.01 |  1113.17 / 547.14 | 603,859,240 / 295,719,592 |

At 54,000 memberships, the decoded response decreased from 17,640,115 to
10,918 bytes on both engines. Warm gzip sizes were 486,024 / 692 bytes on
SQLite and 486,015 / 692 on PostgreSQL. Warm HTTP p95 was 1,638.33 / 905.34 ms
on SQLite and 631.64 / 275.60 ms on PostgreSQL. Recorded peak RSS for the
paired test process was 621,492 KiB on SQLite and 494,108 KiB on PostgreSQL. Seven
samples place both p95 and p99 at the maximum.

At 108,000 memberships, SQLite used the inbound indexes on client traffic
and membership rows, primary-key lookups on clients, and temporary B-trees
for ordering. PostgreSQL used the traffic primary key for the ordered
owner projection. Its sibling plan used a hash join with sequential scans
and returned all 108,000 memberships. These plans match the membership-scale
materialization recorded by the trace.
