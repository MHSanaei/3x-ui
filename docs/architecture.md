# 3x-ui — Architecture & Code Map

> Navigation map for contributors and AI coding agents (referenced from `CLAUDE.md`).
> Goal: jump to the right file in one hop instead of grepping the whole tree.
> Tracks the `main` branch — paths reflect the latest changes, so verify against the live
> tree rather than a pinned release (Go module `github.com/mhsanaei/3x-ui/v3`).
>
> **How to use this file:** read "Mental model" + "Request lifecycle" first, then
> use the **Symptom → File index** to locate work. Respect the **Layering rules**
> when adding code. Verify with the commands in **Build / Test / Lint**.

---

## 1. Mental model (the 30-second version)

3x-ui is a **web control panel for [Xray-core](https://github.com/XTLS/Xray-core)**. The Go
backend is the source of truth: it stores inbounds/clients/settings in a DB, renders an
Xray JSON config from that state, supervises the Xray child process, and exposes a REST +
WebSocket API. A React SPA (built by Vite, embedded into the Go binary) is the UI. A second,
separate HTTP server serves **subscription links** to end users.

The panel supervises **managed child processes**: Xray-core itself and — when MTProto
inbounds exist — a dedicated child proxy binary:

- **`mtg-multi` for MTProto inbounds** (`github.com/mhsanaei/mtg-multi`, a multi-secret fork
  built from source; `internal/mtproto/`): One process per inbound serves every attached
  client's FakeTLS secret through the fork's `[secrets]` section, plus optional per-client
  sponsored-channel ad-tags via `[secret-ad-tags]`. A client or ad-tag edit is hot-applied via
  the fork's management API (`PUT /secrets`, guarded by a per-process bearer token), with a
  process restart as the fallback on older binaries.

In contrast, **AmneziaWG** (`internal/amneziawgnet/`) and **TUIC v5** (`internal/tuic/`) run as
**in-process native Go servers** without external child processes, bridging client traffic into
Xray-core via loopback relays: SOCKS5 for AmneziaWG, Trojan for TUIC, whose clients Xray can add
and remove without closing the others' connections.

Servers and processes, all launched from `main.go`:

| Server / process | Package                           | Purpose                                                            | Default port      |
| ---------------- | --------------------------------- | ------------------------------------------------------------------ | ----------------- |
| **Panel**        | `internal/web`                    | Admin REST/WS API + serves the embedded SPA                        | 2053              |
| **Subscription** | `internal/sub`                    | Public endpoint that hands out client configs (raw / JSON / Clash) | `subPort` setting |
| **Xray-core**    | supervised via `internal/xray`    | The actual proxy engine; a child process, not Go code              | `inbounds[].port` |
| **mtg-multi**    | supervised via `internal/mtproto` | MTProto proxy child process for MTProto inbounds (multi-secret)    | per inbound       |

Two key ideas that explain most of the complexity:

1. **The DB → Xray config pipeline.** Inbounds/clients live in the DB. On every change the
   backend regenerates the Xray config and applies it — preferring a _hot diff_ (live gRPC
   API mutation) over a full process restart. See §5.1.
2. **The Runtime abstraction (multi-node).** A panel can manage remote "nodes" (other 3x-ui
   instances). Every state-changing inbound/client operation is dispatched through a
   `runtime.Runtime` interface that is either **`Local`** (this box's Xray gRPC API) or
   **`Remote`** (HTTPS call to a child node, with `verify`/`skip`/`pin`/`mtls` TLS modes).
   This is the single most important abstraction in the project. See §5.2.

---

## 2. Tech stack

**Backend (Go 1.27):**

- Web framework: **Gin** (`gin-gonic/gin`) + sessions (cookie store), gzip.
- ORM: **GORM** with **SQLite** (default) or **PostgreSQL** (`XUI_DB_TYPE=postgres`).
- Scheduler: **robfig/cron/v3** (seconds-precision) for all background jobs.
- Xray: **xtls/xray-core** vendored as a library; the panel talks to the running core over
  its **gRPC API** and also shells out to manage the process.
- Bots: Telegram bot (**mymmrac/telego**), Discord bot (Discord REST API v10 + **gorilla/websocket** Gateway v10). i18n: **nicksnyder/go-i18n**.
- Misc: gorilla/websocket, gopsutil (system stats), go-qrcode, gotp (2FA TOTP).

**Frontend (`frontend/`):**

- **React 19** + **Ant Design 6** + **Vite 8** + **TypeScript**.
- Data layer: **TanStack Query** (`@tanstack/react-query`) over the native **Fetch API**; **Zod 4** schemas.
- Router: **react-router 8**. Charts: **uPlot** (`frontend/src/components/viz/Sparkline.tsx`). Editor: **CodeMirror 6**.
- **Build output goes to `internal/web/dist/`** (see `vite.config.js` → `outDir`) and is
  embedded into the Go binary with `go:embed`. Three HTML entries: `index.html` (panel SPA),
  `login.html`, `subpage.html`. The Go server serves the SPA; there is no separate frontend
  deployment.

**Important:** the legacy Go-template UI and `web/assets/` are **gone**. All HTML/JS comes
from the embedded Vite `dist/`. Don't look for `.html` templates in `internal/web`.

---

## 3. Request lifecycle (follow the data)

### 3.1 Admin API request (e.g. "add a client")

```
Browser (React, fetch)
  → POST {basePath}/panel/api/...
    → Gin engine (internal/web/web.go: initRouter)
      → middleware chain: SecurityHeaders → MaxBodyBytes (10 MiB; importDB exempt)
                          → [DomainValidator, if webDomain set] → gzip → sessions("3x-ui")
                          → base-path/cache-control context → Localizer
                          → API routes add: ConfigEnvelope (zstd + SHA-256) → CSRF
        → Controller (internal/web/controller/*.go)   // HTTP concerns only: bind, validate, respond
          → Service (internal/web/service/*.go)        // business logic + transactions
            → GORM → DB (internal/database)            // persistence
            → runtime.Runtime dispatch                 // apply to Xray (Local) or node (Remote)
              → Local:  internal/xray (gRPC API or config regen + restart)
              → Remote: internal/web/runtime/remote.go → HTTPS → child node's API
```

The controller layer is thin. **Business logic lives in services.** When something is wrong
with _behavior_, the bug is almost always in a service file, not a controller.

### 3.2 Subscription request (end-user fetching their config)

```
End user → GET {subPath}/{subId}   (separate server, internal/sub)
  → internal/sub/controller.go (routes: raw / JSON / Clash variants, feature-flagged)
    → internal/sub/service.go (~2.5k lines — the link/config builder)
      → reads inbounds+clients+hosts from DB, renders per-protocol share links /
        Clash YAML / JSON (Host rows can override address/SNI/path per inbound)
```

### 3.3 Background work (cron jobs)

Scheduled in `internal/web/web.go` → `startTask()`. Each job is a struct in
`internal/web/job/`. Examples: poll Xray traffic every 5s, check client IP limits every 10s,
node heartbeat every 5s, periodic traffic resets (hourly/daily/weekly/monthly). See §5.4.

---

## 4. Directory map (what lives where)

```
3x-ui/
├── main.go                     # Entry point: CLI (run / migrate / migrate-db / setting / cert),
│                               #   bootstrap, signal handling, restart loop
├── go.mod / go.sum             # Go deps (module path ends in /v3)
│
├── internal/                   # ALL backend Go code (private packages)
│   ├── config/                 # Env-var config: paths, DB kind/DSN, log level, version
│   │                           #   Every XUI_* env var is read here (config.go)
│   ├── database/
│   │   ├── db.go               # InitDB: connect, AutoMigrate, seeders (~1.4k lines). DB hotspot.
│   │   ├── migrate_data.go     # Data migrations (seeders/normalizers beyond AutoMigrate)
│   │   ├── dialect.go          # SQLite vs Postgres SQL differences
│   │   ├── dump_sqlite.go      # DB export/backup
│   │   └── model/              # **ALL GORM models** (model.go ~1.1k lines + siblings:
│   │                           #   node_client_traffic.go, node_client_ip.go,
│   │                           #   client_global_traffic.go). ⭐ Start here for data shape.
│   ├── pia/                    # PIA WireGuard protocol client (auth, signed server list, /addKey)
│   ├── eventbus/               # In-process pub/sub (buffered channel): outbound.down|up,
│   │                           #   xray.crash, node.down|up, cpu.high, memory.high, login.attempt,
│   │                           #   client.traffic.high, sub.leak.detected
│   ├── tunnelmonitor/          # Optional tunnel health probe (XUI_TUNNEL_HEALTH_* env vars):
│   │                           #   HTTP probe (default Cloudflare trace); repeated failures
│   │                           #   trigger an Xray restart hook. Independent of panel settings.
│   ├── xray/                   # Xray-core integration (the proxy engine wrapper)
│   │   ├── process.go          # Spawn/supervise the Xray child process (~750 lines)
│   │   ├── leftover_core.go    # Stop the core a killed panel left running before a new one starts
│   │   ├── api.go              # gRPC client to a running Xray (add/remove user, stats) (~800 lines)
│   │   ├── hot_diff.go         # ⭐ Compute minimal live changes to avoid full restart (~500 lines)
│   │   ├── config.go           # Xray config object model
│   │   ├── inbound.go          # Inbound JSON shaping
│   │   ├── client_traffic.go   # ClientTraffic model (persisted as client_traffics)
│   │   ├── traffic.go          # Traffic type helpers
│   │   ├── log_writer.go       # Pipe Xray stdout/stderr into the panel logger
│   │   └── geodata/            # Browse geosite/geoip .dat: streaming protowire reader,
│   │                           #   cached category index, routing-token parsing (token.go)
│   │
│   ├── web/                    # The panel server
│   │   ├── web.go              # ⭐ Server bootstrap: initRouter (all routes) + startTask (all cron jobs)
│   │   ├── controller/         # HTTP handlers (thin). One file per resource:
│   │   │   ├── inbound.go      #   /panel/api/inbounds
│   │   │   ├── client.go       #   /panel/api/clients (CRUD + bulk + ips + onlines)
│   │   │   ├── group.go        #   client-group endpoints
│   │   │   ├── node.go         #   /panel/api/nodes   (multi-node management)
│   │   │   ├── host.go         #   /panel/api/hosts   (per-inbound subscription host overrides)
│   │   │   ├── server.go       #   /panel/api/server  (status, xray version, certs, logs, DB import/export)
│   │   │   ├── setting.go      #   /panel/api/setting (settings + API tokens)
│   │   │   ├── xray_setting.go #   /panel/api/xray    (raw Xray config editor, WARP/Nord/PIA, geodata)
│   │   │   ├── api.go          #   /panel/api gateway (token auth, envelope + CSRF wiring)
│   │   │   ├── index.go        #   login/logout/csrf/2FA
│   │   │   ├── spa.go          #   SPA fallback for /panel UI routes
│   │   │   └── websocket.go    #   WS upgrade endpoint
│   │   ├── service/            # ⭐⭐ Business logic. This is where most real work happens.
│   │   │   ├── inbound.go              # Inbound CRUD core (~1.4k lines)
│   │   │   ├── inbound_node.go         # ⭐ Node sync for inbounds: reconcile, traffic merge (~1.1k lines)
│   │   │   ├── inbound_traffic.go      # Per-client traffic accounting (~1.1k lines)
│   │   │   ├── inbound_clients.go      # Client-within-inbound operations
│   │   │   ├── inbound_sublink.go      # Inbound-level subscription link helpers
│   │   │   ├── inbound_migration.go    # Inbound schema/format migrations
│   │   │   ├── client_crud.go          # Client create/read/update/delete
│   │   │   ├── client_bulk.go          # Bulk client ops (~1.6k lines)
│   │   │   ├── client_inbound_apply.go # ⭐ Apply client changes to runtime (Local/Remote) (~1.2k lines)
│   │   │   ├── client_groups.go        # Client grouping
│   │   │   ├── client_link.go          # Per-client share-link generation
│   │   │   ├── client_external_link.go # External links attached to clients
│   │   │   ├── client_wireguard.go     # WireGuard client specifics
│   │   │   ├── client_paging.go        # Server-side pagination/sort/filter for client lists
│   │   │   ├── node.go                 # ⭐ NodeService: CRUD, probe, heartbeat, dirty-tracking (~1.1k lines)
│   │   │   ├── node_mtls.go            # Node mTLS certificate management (master side)
│   │   │   ├── node_tree.go            # Node hierarchy / descendants
│   │   │   ├── host.go                 # Host rows (subscription output overrides)
│   │   │   ├── server.go               # ServerService: status, certs, xray install, DB ops (~2.2k lines)
│   │   │   ├── setting.go              # SettingService: all panel settings + defaults (~1.3k lines)
│   │   │   ├── setting_mtls.go         # mTLS settings (node hardening)
│   │   │   ├── traffic_writer.go       # Batched persistence of traffic deltas to the DB
│   │   │   ├── xray.go                 # ⭐ XrayService: config gen + restart/hot-apply (~1.2k lines)
│   │   │   ├── xray_setting.go         # Raw Xray config persistence
│   │   │   ├── geodata.go              # Geo database browsing + routing-token validation
│   │   │   ├── xray_geofile_fetch.go   # Regional geo databases downloaded on first use; config held back meanwhile
│   │   │   ├── xray_metrics.go         # Xray observability metrics
│   │   │   ├── metric_history.go       # Historical system/xray metrics
│   │   │   ├── reality_scan.go         # REALITY target scanner
│   │   │   ├── url_safety.go           # Outbound URL validation (SSRF guards)
│   │   │   ├── outbound_subscription.go# Outbound subscription (e.g. Warp/Nord provider configs)
│   │   │   ├── port_conflict.go        # Detect inbound port collisions
│   │   │   ├── fallback.go             # Xray fallback (SNI/ALPN routing on shared port)
│   │   │   ├── email/                  # Email notification service (SMTP)
│   │   │   ├── integration/            # External providers: warp.go, nord.go, pia.go
│   │   │   ├── outbound/               # Outbound config service
│   │   │   ├── panel/                  # Cross-cutting panel services:
│   │   │   │   ├── panel.go            #   panel-level helpers
│   │   │   │   ├── user.go             #   admin user auth (bcrypt)
│   │   │   │   ├── api_token.go        #   API token CRUD (SHA-256 hashed)
│   │   │   │   └── websocket.go        #   WS hub / push service
│   │   │   ├── discord/                # Discord bot client, Gateway v10, and subscriber
│   │   │   └── tgbot/                  # Telegram bot command handlers
│   │   ├── runtime/            # ⭐⭐ The Local/Remote node abstraction (see §5.2)
│   │   │   ├── runtime.go      #   the Runtime interface (the contract)
│   │   │   ├── local.go        #   Local impl → this box's Xray gRPC API
│   │   │   ├── remote.go       #   Remote impl → HTTPS calls to a child node
│   │   │   ├── tls_client.go   #   per-node HTTP client: verify / skip / pin / mtls
│   │   │   └── manager.go      #   RuntimeFor(nodeID) → picks Local or Remote
│   │   ├── job/               # Cron job structs (one file per job — see §5.4)
│   │   ├── middleware/        # Gin middleware: security.go (headers/HSTS), bodylimit.go,
│   │   │                      #   domainValidator.go, validate.go (CSRF), config_envelope.go
│   │   ├── global/           # Global singletons: web server + sub server handles, restart hook
│   │   ├── network/          # Custom net listeners (e.g. proxy-protocol aware)
│   │   ├── session/          # Session/cookie helpers
│   │   ├── websocket/        # WS hub implementation
│   │   ├── locale/ + translation/  # i18n middleware + 14 locale JSON catalogs
│   │   ├── entity/           # Shared request/response DTOs
│   │   └── dist/             # ⚠️ Vite build output, embedded via go:embed (generated — do not hand-edit)
│   │
│   ├── sub/                   # The subscription server (separate from panel)
│   │   ├── sub.go             #   server bootstrap
│   │   ├── controller.go      #   routes for raw / JSON / Clash subscription formats
│   │   ├── service.go         # ⭐ The link/config builder (~2.5k lines — share-link logic lives here)
│   │   ├── json_service.go    #   JSON subscription format
│   │   ├── clash_service.go   #   Clash/Mihomo YAML format
│   │   ├── clash_external.go  #   external Clash config integration
│   │   ├── external_subscription.go / external_config.go  # external sub import/aggregation
│   │   ├── host_sub.go        #   Host-row overrides applied to subscription output
│   │   ├── endpoint.go        #   subscription endpoint configuration
│   │   ├── vless_route.go     #   VLESS route shaping
│   │   ├── remark_vars.go     #   remark variable expansion
│   │   └── links.go           #   link helpers
│   │
│   ├── mtproto/              # Embedded MTProto (Telegram) proxy: manager.go + per-OS
│   │                         #   process supervision + orphan cleanup
│   ├── logger/              # App logger (op/go-logging + lumberjack rotation)
│   └── util/                # Leaf helpers (no business logic):
│       ├── common/          #   errors, misc
│       ├── crypto/          #   key/cert generation (x25519, ML-KEM/ML-DSA, ECH)
│       ├── link/            #   outbound share-link building primitives
│       ├── wirecodec/ + wireguard/  # WireGuard codec + integration helpers
│       └── random/, json_util/, reflect_util/, sys/, netproxy/, netsafe/, ldap/
│
├── frontend/                 # React SPA (built into internal/web/dist)
│   ├── vite.config.js        # ⭐ Build config: outDir → ../internal/web/dist, dev on :5173
│   │                         #   (strict) proxying to :2053, entries index/login/subpage.html
│   ├── package.json          # scripts: dev / build / preview / lint / typecheck / test / gen
│   └── src/
│       ├── main.tsx / routes.tsx / queryClient.ts   # SPA entry, router, query client
│       ├── entries/          # Extra HTML entry points: login.tsx, subpage.tsx
│       ├── pages/            # ⭐ Route screens. Mirrors the panel's feature areas:
│       │   ├── inbounds/     #   inbound list + the big inbound form (protocols/security/transport)
│       │   ├── clients/      #   client management screens
│       │   ├── nodes/        #   multi-node UI
│       │   ├── hosts/        #   subscription host-override UI
│       │   ├── xray/         #   raw Xray config UI (routing, dns, outbounds, balancers, overrides)
│       │   ├── index/        #   dashboard/home
│       │   └── settings/, groups/, sub/, login/, api-docs/
│       ├── api/              # ⭐ Data layer: http-init, QueryProvider, queryKeys, websocket bridge
│       │   └── queries/      #   TanStack Query hooks (useNodesQuery, useStatusQuery, …)
│       ├── schemas/          # Zod schemas: protocols, forms, api, primitives
│       ├── generated/        # ⚠️ GENERATED from Go (see §5.5): schemas.ts, types.ts, zod.ts, examples.ts
│       ├── components/       # Reusable UI (clients/ form/ geodata/ ui/ viz/ feedback/ utility/)
│       ├── lib/              # Frontend domain logic (xray/ inbounds/ clients/)
│       ├── hooks/, models/, layouts/, i18n/, utils/, styles/
│       └── test/             # Vitest + golden fixtures (config-generation snapshot tests)
│
├── tools/openapigen/         # ⭐ Go program that emits frontend/src/generated/* from Go types (§5.5)
├── docs/                     # Markdown docs (this file, custom-subscription-templates.md, …)
├── media/                    # README images
│
├── Dockerfile / docker-compose.yml / DockerEntrypoint.sh / DockerInit.sh   # Container build/run
├── install.sh / update.sh / x-ui.sh                        # VPS install + management CLI
├── x-ui.service.*  / x-ui.rc                               # systemd units (debian/rhel/arch) + rc script
├── windows_files/                                          # Windows service support
└── .github/workflows/        # CI: ci.yml, docker.yml, release.yml,
                              #     mutation.yml, cleanup_caches.yml, claude-pr-review.yml,
                              #     claude-issue-analyst.yml
```

---

## 5. Cross-cutting subsystems (the parts that span many files)

### 5.1 DB → Xray config pipeline (config generation & application)

The panel never edits Xray's running config directly from controllers. The flow is:

1. A service mutates DB state (inbound/client/setting).
2. `XrayService` (`service/xray.go`) builds a fresh `xray.Config` from DB state
   (`GetXrayConfig`).
3. It tries a **hot apply** (`tryHotApply` → `xray/hot_diff.go`): diff old vs new config and
   push only the deltas over the Xray gRPC API (add/remove inbound, add/remove user) — **no
   process restart**, so live connections survive.
4. If the diff isn't hot-applicable (structural change), it falls back to a **full restart**
   of the Xray process (`xray/process.go`).

Restart is debounced via an atomic "need restart" flag (`SetToNeedRestart` /
`IsNeedRestartAndSetFalse`), consumed by a `@every 30s` cron task registered in `startTask()`
— any number of mutations inside the window causes at most one restart.

**Key files:** `service/xray.go` (orchestration), `xray/hot_diff.go` (the diff algorithm),
`xray/process.go` (process lifecycle), `xray/api.go` (gRPC calls), `xray/config.go` (config model).

Inbound-list statistics read only UUID, email and subscription ID from `clients`, joined
through `client_inbounds` in batches of up to 400 distinct inbound IDs. Full client records
remain the source for Xray and subscriptions. Missing shared-client traffic is fetched by
email, including rows owned by an inbound outside the requested list; enrichment preserves
the stored traffic, lifecycle and last-online fields.

### 5.2 Runtime abstraction — Local vs Remote (multi-node) ⭐ most important

A "node" (`model.Node`) is another 3x-ui instance this panel controls. Every state-changing
inbound/client operation goes through the `runtime.Runtime` interface so the _same service
code_ works whether the target is the local Xray or a remote node.

- **Interface:** `internal/web/runtime/runtime.go` — `Name`, `AddInbound`, `DelInbound`,
  `UpdateInbound`, `AddUser`, `RemoveUser`, `UpdateUser`, `DeleteUser`, `AddClient`,
  `RestartXray`, `ResetClientTraffic`, `ResetInboundTraffic`.
- **`Local`** (`local.go`): calls this box's Xray gRPC API directly.
- **`Remote`** (`remote.go`): serializes the operation and sends it over HTTPS to the child
  node's API.
- **TLS modes** (`tls_client.go`, per-node `TlsVerifyMode`):
  `verify` (system CAs, default) / `skip` (no validation) / `pin` (leaf cert SHA-256 must
  match `PinnedCertSha256`) / `mtls` (master presents a client certificate; node cert checked
  against system roots; API token optional). Master-side cert management:
  `service/node_mtls.go` + `service/setting_mtls.go`.
- **Dispatch:** `manager.go` → `Manager.RuntimeFor(nodeID *int)`; `nil` nodeID → `Local`,
  otherwise a cached/lazy-loaded `Remote`. `InvalidateNode(id)` drops a cached remote client.

Bearer tokens use the narrowest scope that matches the caller's duties:

| Scope        | Access                                                                                     |
| ------------ | ------------------------------------------------------------------------------------------ |
| `monitor`    | Read-only status, version, and metric endpoints.                                           |
| `node-sync`  | Node configuration, inbound/client synchronization, traffic, and Xray.                     |
| `node-admin` | All `node-sync` access plus panel update/restart and `POST /panel/api/xray/masterRouting`. |
| `admin`      | Every panel API endpoint; intended for fully trusted automation.                           |

`node-admin` remains a node synchronization identity when inbound rules are applied. This
preserves the node-specific validation path while keeping software-update authority separate
from ordinary `node-sync` credentials. On an mTLS connection, only a valid `node-admin` bearer
elevates the request; other bearer scopes retain the historical mTLS `node-sync` behavior.
Existing tokens retain their stored scope, and legacy tokens without one continue to migrate to
`admin`.

**Shared routing rules.** A master keeps one rule list (`nodeRoutingRules` setting) and a
per-node choice (`nodes.shared_routing`). `job/node_routing_sync.go`, dispatched from the node
traffic sync job, pushes the enabled rules through `Remote.PushRoutingRules` until the hash a node
answers (`nodes.routing_hash`) equals the wanted one, retries a refusal every minute, verifies an
in-sync node every five minutes, and pushes an empty list to a deselected node that still holds
rules. The node (`service/master_routing.go`) accepts a list only when every target tag resolves
locally and its own core accepts the rules, stores it per master GUID in `master_routings`, and
`buildXrayConfig` merges it right after the stats rule and before the template's own rules,
leaving out any rule whose outbound or balancer no longer exists on the node.

**Node identity & attribution (the hard part).** Inbounds carry a `NodeID` _and_ an
`OriginNodeGuid`. Because inbounds can be pushed across hops, the panel attributes traffic and
online clients back to the originating panel using **stable GUIDs** rather than local IDs.
Relevant logic: `service/inbound_node.go` (`ReconcileNode`, `SetRemoteTraffic`, GUID merge,
`synthNodeGuid`, `panelGuid`) and `service/node.go` (`effectiveNodeGuid`, heartbeat, dirty
tracking). Node "dirty" flags drive an **anti-entropy reconciliation** so an offline node's
inbound edits converge once it reconnects.

**Several masters on one node.** A full push carries a master's whole inbound, but a master that was
away holds an old copy of what another one changed since. So the master keeps a base per inbound
(`node_inbound_bases`: a digest per part and per client of what the node last had), and names in the
push the parts and clients that differ from it (`runtime/inbound_base.go`). The node takes those and
keeps its own version of the rest (`service/inbound_roster_merge.go`). A push without names, from an
older master or without a base that holds (never delivered, node restored, moved), claims everything.

**Which inbound of the node is which.** `node_inbound_links` keeps the id a node has for each copy. A node
of this release tells when its database went back to a backup (`model.ConfigMark`), so until then the id alone
decides, whatever else changed there (`id_holds`). For an older one, or after a restore, the id needs the tag,
the listener or a shared client credential to go with it (`service/node_inbound_link.go`).

**One client, several servers.** A client of this panel is one record with one name, one set of values and one
deadline, however many servers it runs on. If a node reports another version of it, the master takes that over
at once when the client runs only there. Otherwise every other server has to report the same version first;
until then the base of the inbound holds the master's own entry, so no push names the client. A server that
says otherwise settles it: after a pause the node gets the master's version back. The pause starts shorter the
later the client was changed here and doubles each time, so two masters that disagree do not push in turn
(`service/node_client_versions.go`; names: `node_client_rename.go`). Passwords are kept per inbound instead.

**Clients switched off on the node.** A node reports a client as off for two reasons, and the master has to
treat them differently. A cut-off by the limits is lifted when the master's own limits allow the client. A
switch by the node's admin is an edit: the node stamps it (`client_traffics.switched_at` / `switched_off`,
also in the snapshot), and the master takes it over when the client runs only there, else it leaves the client
off on that node. What the master knows of these switches is in `node_client_switches`; its pushes name them,
and the node switches a client on again only for a push that knows of its last switch
(`service/node_client_switches.go`, `service/node_client_holds.go`).

**Passwords of a client.** Each inbound has its own (`client_inbounds.password`), since a Shadowsocks 2022 key
fits one cipher only; `ListForInbound` puts it in the client it returns. `clients.password` is what the next
inbound is offered and is never served by itself. An edit that leaves the password alone leaves every inbound
its own, a push names the one of its inbound (`service/client_link.go`).

**Where to look for node bugs:**

- Operation not reaching a node → `runtime/remote.go` + `runtime/manager.go`.
- Wrong traffic/online attribution across hops → `service/inbound_node.go` (GUID merge paths).
- Node shown offline / stale status → `job/node_heartbeat_job.go` + `service/node.go` (`Probe`, `UpdateHeartbeat`).
- Edits to an offline node not applying on reconnect → dirty/reconcile logic in `service/inbound_node.go` + `service/node.go` (`MarkNodeDirty`/`ClearNodeDirty`/`NodeSyncState`).
- TLS/mTLS handshake failures → `runtime/tls_client.go`, `service/node_mtls.go`, `service/node.go` (`FetchCertFingerprint`).

### 5.3 Traffic accounting

Per-client and per-inbound up/down counters originate from Xray's stats API and are persisted
to the DB. The Xray traffic job polls the core; node traffic is pulled from child nodes and
merged with GUID-based baselines to avoid double counting after resets.

**Key files:** `service/inbound_traffic.go`, `service/traffic_writer.go`,
`job/xray_traffic_job.go`, `job/node_traffic_sync_job.go`, `service/inbound_node.go`
(`SetRemoteTraffic` / `upsertNodeBaseline`), models `xray.ClientTraffic`,
`model.NodeClientTraffic`, `model.ClientGlobalTraffic` (cross-master totals).
A client reset is queued per hosting node in `model.NodePendingReset` (`service/node_reset_queue.go`)
and replayed by the node sync until the node accepts it.

Client mutations reserve node dispatch turns when their local transactions commit. The writer and
inbound mutex are released before dispatch waits. Conflicting inbounds are ordered, independent
inbounds can use any of four live slots on a node, and full deletion and reconciliation use an
exclusive node turn. Each live push waits up to four seconds for its turn and then receives up to
four seconds for the whole RPC batch. A saturated delta is left dirty for reconciliation. Full
deletions are stored in the transactional node outbox and retried until the direct peer confirms
deletion or absence. HTTP requests can also include validation, writer waits and multiple waves of
inbound work. A direct acknowledgment can report downstream work pending alongside these results.

Node traffic polls run independently within the shared worker limit. The publisher sums the latest
valid speed sample from every eligible node. Display samples expire after two five-second windows
and leave the cumulative counter baseline available for the next poll.
Periodic resets: `job/periodic_traffic_reset_job.go` (keyed off `Inbound.TrafficReset`). A node runs the schedule of
an inbound in the time zone of the panel that manages it (`Inbound.TrafficResetZone`, `service/traffic_reset_zone.go`),
so both begin a period at the same moment and a cap is spent once in each; the zone counts for the clients of that
inbound with a period of their own too. The job keeps the time of its last run (setting `trafficResetsRunAt`) and
resets what began since, so a period that began while the panel was down is made up at its next start.

A client can also have a cap per node (`model.ClientNodeLimit`, `service/client_node_limits.go`). Both merges of a
report, the full one and the usage-only one around a push, add what they credit to the client to it. Once it is used up, pushes to that node carry the client switched off
(`withNodeLimits`) while it stays on here: a client left out of a push would be deleted there, and then here. What a
node reports is never rewritten, so a client that it runs against its cap is noticed and pushed off again. Every reset
and renewal passes `archiveClosedWindowsTx`, which starts the caps anew.

Cross-panel totals are stored per master GUID and hosted email, separately from local
`client_traffics`. Directional counter changes, including lower values and resets, persist
on the next push. Identical totals refresh only when the persisted timestamp is at least
one hour old; pushes still send the same batches. Display and quota reads retain the
inclusive 24-hour persisted-row freshness window. Full-list snapshots remain local-only,
while slim/detail reads and downstream forwarding retain their global overlays.

The heartbeat coarsens liveness, not counter propagation: an idle master can expire up to
one hour earlier relative to its final unchanged push. Active hourly refresh leaves roughly
23 hours of missed-push margin. No cache, external service or configurable interval is added.

#### Remote client depletion cutoffs

When the effective depletion-restart setting is enabled, the master records remote
cutoffs in the same transaction that disables depleted clients. The normal
configuration path delivers the credential change. A capable receiver validates
its panel GUID and the current Xray configuration before acknowledging that
inactive clients can no longer use their established sessions. A lost response
remains retryable. A metadata edit does not retire a pending cutoff for the same
disabled client.

Legacy receivers use a whole-core restart after the configuration is reconciled.
The master records the attempt before
dispatch, reschedules failures known to precede request delivery and HTTP 401 or
403 rejections, and retains an unresolved record if it cannot confirm the result. It does not replay
an ambiguous restart. Upgrade the same receiver so the master can verify cutoff
via the GUID-bound API. On a legacy receiver, verify disabled credentials and use
an explicit operator restart if cutoff is urgent. That manual restart does not
acknowledge the master's record. A token rotation requires GUID-bound recovery
when the original legacy token binding can no longer be verified.

### 5.4 Background jobs (cron)

All registered in `web.go` → `startTask()`. Each is a struct with a `Run()` method in `internal/web/job/`:

| Schedule            | Job                                                        | Purpose / condition                                                                                   |
| ------------------- | ---------------------------------------------------------- | ----------------------------------------------------------------------------------------------------- |
| `@every 1s`         | `check_xray_running_job`                                   | Restart Xray if it died (2 consecutive down checks)                                                   |
| `@every 30s`        | (inline func in `startTask`)                               | Debounced Xray restart — consumes the "need restart" flag (§5.1)                                      |
| `@every 2s`         | (inline func in `startTask`)                               | Advance one step of a queued inbound move between hosts                                               |
| `@every 5s`         | `xray_traffic_job`                                         | Pull traffic stats from Xray (5s start delay)                                                         |
| `@every 5s`         | `node_heartbeat_job`                                       | Probe child nodes (online/offline)                                                                    |
| `@every 5s`         | `node_traffic_sync_job`                                    | Pull + merge node traffic; push reconciliation                                                        |
| `@every 10s`        | `check_client_ip_job`                                      | Record client IPs (30-min window) and enforce per-client IP limits                                    |
| `@every 10s`        | `mtproto_job`                                              | Reconcile `mtg` sidecars against enabled MTProto inbounds                                             |
| `@every 10s`        | `amneziawg_job`                                            | Reconcile embedded AmneziaWG interfaces against enabled local inbounds                                |
| `@every 10s`        | `tuic_job`                                                 | Reconcile the in-process TUIC servers against enabled local TUIC inbounds                             |
| `@every 5m`         | `outbound_subscription_job`                                | Refresh outbound provider configs                                                                     |
| `@every 5m`         | `reap_sync_orphans_job`                                    | Repair legacy activation expiries, then reap sync orphans and unowned history                         |
| `@every 5m`         | `remote_routing_job`                                       | Refresh the remote Happ and Clash/Mihomo routing URLs, off the request path                           |
| `@every 5m`         | `postgres_clients_bloat_job`                               | Weekly (with startup jitter) read-only bloat diagnostics of the panel's `clients` table; SQLite no-op |
| `@every 10m`        | `clear_logs_job` (`PruneXrayLogsJob`)                      | Truncate Xray access/error logs once either exceeds 64 MiB                                            |
| `@every 10m`        | `reality_watch_job`                                        | Check the target of every watched REALITY inbound and replace a dead one                              |
| `0 */15 * * * *`    | `periodic_traffic_reset_job`, (inline func in `startTask`) | Every reset whose period began since the last run (also at start); give the nodes this panel's zone   |
| `@hourly`           | `warp_ip_job`                                              | WARP IP rotation                                                                                      |
| `@daily`            | `clear_logs_job`                                           | IP-limit and Xray access/error log cleanup                                                            |
| default `@every 1m` | `ldap_sync_job`                                            | Only if LDAP enabled; schedule configurable                                                           |
| default `@daily`    | `stats_notify_job`                                         | Only if TG bot enabled; schedule configurable                                                         |
| default `@daily`    | `discord_notify_job`                                       | Only if Discord bot enabled; schedule configurable                                                    |
| default `@daily`    | `wechat_notify_job`                                        | Only if WeChat notifications are enabled; schedule configurable                                       |
| `@every 2m`         | `check_hash_storage`                                       | Only if TG bot enabled; expires bot callback hashes                                                   |
| `@every 1m`         | `check_cpu_usage`                                          | Only if a CPU alarm is configured (TG, Discord, or email); publishes `cpu.high`                       |
| `@every 1m`         | `check_memory_usage`                                       | Only if a memory alarm is configured (TG, Discord, or email); publishes `memory.high`                 |
| `@every 1m`         | `client_traffic_alert_job`                                 | Idle unless a notifier selected the event; publishes `client.traffic.high`                            |
| `@every 1m`         | `sub_leak_alert_job`                                       | Idle unless the switch is on and a notifier selected the event; publishes `sub.leak.detected`         |
| configurable        | `free_os_memory`                                           | Only if `sys.MemoryReleaseIntervalMinutes() > 0`; returns heap to OS                                  |

To change _when_ something runs, edit `startTask()`. To change _what_ it does, edit the job file.

The optional automatic `public.clients` compaction runner is not an in-panel cron
job. It ships as the one-shot `x-ui pg-maint` CLI mode plus a fixed one-minute
systemd timer (`deploy/postgres-maintenance/`), explicitly installed by
`scripts/install-postgres-maintenance.sh`; see the PostgreSQL reference for its
protected state directory, advisory locks and recovery protocol.

### 5.5 Type generation (Go → TypeScript) ⚠️ don't hand-edit generated files

The Go backend is the schema source of truth. `tools/openapigen` (a Go program, with a
`StructAllow` allowlist of exported types) emits
`frontend/src/generated/{schemas,types,zod,examples}.ts`. The frontend build runs this first:

- `npm run gen:zod` → `go run ./tools/openapigen` (regenerate from Go)
- `npm run gen:api` → builds the OpenAPI doc (`scripts/build-openapi.mjs`, driven by the
  hand-maintained endpoint registry `src/pages/api-docs/endpoints.ts`)
- `npm run build` runs `gen:api` then `vite build`.

**Implication:** if you change a Go model/DTO that crosses the API boundary, regenerate the
frontend types (`cd frontend && npm run gen`) instead of editing `src/generated/` by hand.

### 5.6 Share-link / subscription generation

Two distinct code paths produce client configs:

- **Per-client links in the panel** (the "copy link" / QR in the UI): `service/client_link.go`
  - `util/link/outbound.go`.
- **Subscription endpoint** (what a client app polls): `internal/sub/service.go` (raw links),
  `internal/sub/json_service.go` (JSON), `internal/sub/clash_service.go` (Clash YAML).
  **`Host` rows** (`model.Host`, edited under /panel/api/hosts) override address/SNI/path/
  security per inbound in subscription output — applied in `sub/host_sub.go`.

Both paths must agree per protocol. A malformed link for a specific protocol/transport combo
(e.g. XHTTP + Reality) is usually a field-lookup mismatch in **`internal/sub/service.go`** (and
its tests `service_test.go` / golden fixtures), or in `util/link/outbound.go`. The frontend
also has protocol schemas under `frontend/src/schemas/protocols/` and `frontend/src/lib/xray/`.

### 5.7 Event bus (in-process pub/sub)

`internal/eventbus/` is a minimal buffered-channel pub/sub. Producers call a non-blocking
`Publish(Event)`; all subscribers receive every event. Event types: `outbound.down|up`,
`xray.crash`, `node.down|up`, `cpu.high`, `memory.high`, `login.attempt`,
`client.traffic.high`, `sub.leak.detected`, with structured payloads (OutboundHealthData,
NodeHealthData, LoginEventData, SystemMetricData, ClientTrafficData, SubLeakData). Producers
include the CPU/memory jobs, the client traffic and subscription sharing alert jobs, node
heartbeat, and login handling; consumers include the
Telegram bot, the Discord bot (`service/discord/`), and the email notifier (`service/email/`). Use it for cross-cutting
notifications instead of importing notification services into producers.
Notifiers register with `SubscribeAlerts`, which paces the down/up events of a flapping node or
outbound (`health_pace.go`): one of each kind a minute, and the state that lasts is always told.

### 5.8 Tunnel health monitor

`internal/tunnelmonitor/` is an optional watchdog configured **only via env vars**
(`XUI_TUNNEL_HEALTH_*`, read in `internal/config/`), deliberately independent of panel
settings so it can be enabled from a systemd `EnvironmentFile` even when the panel is
unreachable. It periodically probes an HTTP URL (default: Cloudflare trace endpoint) through
the tunnel; after N successive failures (default 3) it fires a recovery callback wired to an
Xray restart.

---

## 6. Data model cheat-sheet

GORM models in `internal/database/model/` (main file `model.go` + siblings); all registered
for AutoMigrate in `internal/database/db.go`.

| Model                           | Table role                                | Notable fields                                                                                                                                                     |
| ------------------------------- | ----------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `User`                          | Admin login                               | bcrypt password, `LoginEpoch` (invalidates sessions)                                                                                                               |
| `Inbound`                       | An Xray inbound                           | `Tag` (unique), `Port`, `Protocol`, `Settings`/`StreamSettings`/`Sniffing` (JSON), `Enable`, `TrafficReset`, `NodeID`, **`OriginNodeGuid`**, `ClientStats` (assoc) |
| `Client`                        | In-memory client view                     | UUID/email/flow/limits (parsed from inbound JSON; not persisted)                                                                                                   |
| `ClientRecord`                  | Persisted client (`clients`)              | `Email` (unique), `SubID`, `UUID`, `TotalGB`, `ExpiryTime`, `LimitIP`, `Group`, `Reset`                                                                            |
| `ClientGroup` / `ClientInbound` | Grouping + client↔inbound join            | many-to-many wiring, `FlowOverride`, `Password`                                                                                                                    |
| `ClientExternalLink`            | Extra links attached to a client          | `Kind`, `Value`, `Remark`, `SortIndex`                                                                                                                             |
| `Host`                          | Subscription host overrides (per inbound) | `Address`, `Port`, `Sni`, `Path`, `Security`, `Fingerprint`, `SortOrder`, visibility/exclusion flags                                                               |
| `Node`                          | A managed child panel                     | `Guid`, `Address`, `Status`, `TlsVerifyMode`, `PinnedCertSha256`, `ConfigDirty`, version/heartbeat/metric fields                                                   |
| `NodeClientTraffic`             | Per-node client traffic baseline          | cross-node merge (anti-double-count)                                                                                                                               |
| `ClientNodeLimit`               | A client's traffic cap on one node        | `ClientId`, `NodeId`, `Total`, `Up`, `Down`; used up, the client is off on that node only                                                                          |
| `NodePendingReset`              | Client resets a node has not confirmed    | `NodeId`, `Email`, `QueuedAt`; replayed by the node sync, freezes that client's node verdict until delivered                                                       |
| `NodeInboundBase`               | What a node last had of an inbound        | `InboundId`, `NodeId`, `Fields`/`Clients` (digests), `Source`; a full push names what differs from it, and the node keeps its own version of all else              |
| `NodeClientIp`                  | Per-node client IP attribution            | `NodeGuid`, `Email`, `Ips`                                                                                                                                         |
| `ClientGlobalTraffic`           | Cross-master usage totals                 | `MasterGuid`, `Email`, `Up`, `Down`                                                                                                                                |
| `xray.ClientTraffic`            | Per-client counters (`client_traffics`)   | `Email`, `Up`, `Down`, `Total`, `ExpiryTime`, `LastOnline`                                                                                                         |
| `InboundClientIps`              | IP set per client email                   | drives IP-limit enforcement                                                                                                                                        |
| `OutboundTraffics`              | Outbound counters                         | per outbound tag                                                                                                                                                   |
| `OutboundSubscription`          | External provider subs                    | Warp/Nord style                                                                                                                                                    |
| `Setting`                       | Key/value panel settings                  | everything configurable                                                                                                                                            |
| `ApiToken`                      | REST API tokens                           | SHA-256 hash (plaintext shown once)                                                                                                                                |
| `InboundFallback`               | Fallback routing on a shared port         | SNI/ALPN/path → dest                                                                                                                                               |
| `HistoryOfSeeders`              | Seeder bookkeeping                        | prevents re-running one-off migrations                                                                                                                             |

---

## 7. Symptom → File index (start here when debugging)

| Symptom / task                                                                    | Primary file(s)                                                              | Then check                                                                                          |
| --------------------------------------------------------------------------------- | ---------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| Add/modify an **API endpoint**                                                    | `controller/<resource>.go` (route registration at top of each file)          | corresponding `service/*.go`, `frontend/src/pages/api-docs/endpoints.ts`                            |
| **Inbound** create/update/delete behavior                                         | `service/inbound.go`, `service/inbound_clients.go`                           | `runtime/*`, `service/xray.go`                                                                      |
| **Client** CRUD / limits / expiry                                                 | `service/client_crud.go`, `service/client_inbound_apply.go`                  | model `ClientRecord`, `service/inbound_traffic.go`                                                  |
| **Bulk** client operations slow/wrong                                             | `service/client_bulk.go`                                                     | `service/client_paging.go`                                                                          |
| Xray **won't apply** a config change                                              | `service/xray.go` (`RestartXray`, `tryHotApply`)                             | `xray/hot_diff.go`, `xray/process.go`                                                               |
| Xray **restarts when it shouldn't** (kills connections)                           | `xray/hot_diff.go` (diff not classified as hot)                              | `service/xray.go`                                                                                   |
| **Traffic** counts wrong / reset behavior                                         | `service/inbound_traffic.go`, `job/xray_traffic_job.go`                      | `service/traffic_writer.go`, `job/periodic_traffic_reset_job.go`                                    |
| **Node** operation not propagating                                                | `runtime/remote.go`, `runtime/manager.go`                                    | `service/inbound_node.go`                                                                           |
| **Multi-hop / cross-node attribution** (traffic or online clients on wrong panel) | `service/inbound_node.go` (GUID merge, `synthNodeGuid`, `effectiveNodeGuid`) | `service/node.go`, model `OriginNodeGuid`/`Node.Guid`                                               |
| Node stuck **offline / stale**                                                    | `job/node_heartbeat_job.go`, `service/node.go` (`Probe`, `UpdateHeartbeat`)  | `runtime/tls_client.go` (TLS verify)                                                                |
| Node **TLS / mTLS** auth failures                                                 | `runtime/tls_client.go`, `service/node_mtls.go`, `service/setting_mtls.go`   | `service/node.go` (`FetchCertFingerprint`)                                                          |
| Offline node edits **not reconciling** on reconnect                               | `service/inbound_node.go` (`ReconcileNode`, dirty flags)                     | `service/node.go` (`MarkNodeDirty`/`NodeSyncState`)                                                 |
| **Share link / QR** malformed (per protocol)                                      | `service/client_link.go`, `util/link/outbound.go`                            | `frontend/src/lib/xray/`, `frontend/src/schemas/protocols/`                                         |
| **Subscription** output wrong (raw/JSON/Clash)                                    | `internal/sub/service.go`                                                    | `sub/json_service.go`, `sub/clash_service.go`, sub golden tests                                     |
| Subscription **host overrides** not applied                                       | `service/host.go`, `sub/host_sub.go`                                         | model `Host`, `frontend/src/pages/hosts/`                                                           |
| **External subscription** import/aggregation                                      | `sub/external_subscription.go`, `sub/external_config.go`                     | `sub/clash_external.go`                                                                             |
| **Settings** not saving / defaults                                                | `service/setting.go`, `controller/setting.go`                                | model `Setting`                                                                                     |
| **Login / 2FA / sessions / CSRF**                                                 | `controller/index.go`, `service/panel/user.go`, `middleware/`                | `session/`                                                                                          |
| **API tokens**                                                                    | `service/panel/api_token.go`, `controller/setting.go`                        | model `ApiToken`                                                                                    |
| **Port conflict** on inbound add                                                  | `service/port_conflict.go`                                                   | `controller/inbound.go`                                                                             |
| **Fallbacks** (shared 443, SNI routing)                                           | `service/fallback.go`, `controller/inbound.go`                               | model `InboundFallback`                                                                             |
| **Geo category browser** empty / won't open                                       | `xray/geodata/` (`Store`, `reader.go`), `service/geodata.go`                 | `controller/xray_setting.go` (`/panel/api/xray/geodata/*`), asset dir = `config.GetBinFolderPath()` |
| **`geosite:`/`geoip:` token** reported unknown in a routing rule                  | `xray/geodata/token.go`, `service/geodata.go` (`Validate`)                   | `frontend/src/lib/xray/geoTokens.ts`, `frontend/src/components/geodata/`                            |
| A **regional geo database** never arrives, or the config waits for it             | `service/xray_geofile_fetch.go` (`awaitGeofiles`, `missingGeofiles`)         | `service/server.go` (`installGeofiles`), `service/master_routing.go` (`Accept`)                     |
| **Telegram bot** commands                                                         | `service/tgbot/`                                                             | `job/stats_notify_job.go`                                                                           |
| **Discord bot** commands & reports                                                | `service/discord/`                                                           | `job/discord_notify_job.go`                                                                         |
| **Email notifications**                                                           | `service/email/`                                                             | `internal/eventbus/` (consumers)                                                                    |
| **CPU / memory alerts** not firing                                                | `job/check_cpu_usage.go`, `job/check_memory_usage.go`                        | `internal/eventbus/`, notifier settings in `service/setting.go`                                     |
| Xray auto-restart on **dead tunnel**                                              | `internal/tunnelmonitor/`                                                    | `XUI_TUNNEL_HEALTH_*` in `internal/config/`                                                         |
| **WARP / Nord / PIA** outbound integration                                        | `service/integration/warp.go` / `nord.go` / `pia.go`                         | `internal/pia/`, `frontend/src/pages/xray/overrides/`                                               |
| **MTProto** proxy issues                                                          | `internal/mtproto/manager.go`, `mtproto/process*.go`                         | `job/mtproto_job.go`                                                                                |
| **DB migration** / new column                                                     | `internal/database/db.go` (AutoMigrate list), `migrate_data.go`              | `model/model.go`                                                                                    |
| **Cron schedule** changes                                                         | `web.go` → `startTask()`                                                     | the specific `job/*.go`                                                                             |
| **CORS / security headers / HTTPS**                                               | `middleware/`, `web.go` (`initRouter`, TLS setup)                            | `config/` (env)                                                                                     |
| **Env vars / paths / DB type**                                                    | `internal/config/config.go`                                                  | `.env.example`                                                                                      |
| **Frontend route / screen**                                                       | `frontend/src/pages/<area>/`, `frontend/src/routes.tsx`                      | `frontend/src/api/queries/`                                                                         |
| **Frontend ↔ backend type mismatch**                                              | regenerate: `cd frontend && npm run gen` (`tools/openapigen`)                | `frontend/src/generated/`                                                                           |
| **System status / CPU / metrics**                                                 | `service/server.go`, `service/xray_metrics.go`, `service/metric_history.go`  | `controller/server.go`, gopsutil                                                                    |

---

## 8. Layering rules (where new code belongs)

1. **Controllers are thin.** Only: bind/validate input, call one service, shape the HTTP
   response. No DB queries, no Xray calls, no business rules in `controller/`.
2. **Services own the logic and transactions.** All business rules, DB access, and decisions
   about applying changes live in `service/`. If you're tempted to query GORM from a
   controller, move it to a service.
3. **Never touch Xray's running state from a controller or job directly.** Go through
   `XrayService` / the `runtime.Runtime` interface so local vs node dispatch stays correct.
4. **Any state-changing inbound/client op must dispatch through `runtime.Runtime`**, not
   straight to `xray/api.go` — otherwise node deployments silently break.
5. **`internal/util/*` is leaf-only** (no imports of `service`/`controller`/`database`). Keep
   helpers pure.
6. **Don't hand-edit generated files:** `frontend/src/generated/*` and `internal/web/dist/*`.
   Regenerate instead.
7. **Models are the contract.** Changing a model field that crosses the API boundary means:
   update `model.go` → handle migration in `db.go`/`migrate_data.go` → regenerate frontend types.
8. **Two servers, two concerns.** Admin features go in `internal/web`; anything an _end user_
   fetches goes in `internal/sub`. Don't blur them.
9. **Cross-cutting notifications go through `internal/eventbus/`** — publish an event instead
   of importing the Telegram/Discord/email services into producers.

### Inbound move reservations (#7237)

`internal/database/inboundmove` stores coordinator jobs and participant receipts in SQLite and PostgreSQL. Jobs bind a UUID to one logical inbound, its source and destination, and a snapshot digest. The generated job ID is the epoch. Participant receipts track a panel-local resource and the newest epoch seen for that coordinator and inbound. Reservations survive restarts, and releasing them retains the receipts for idempotent retries. The rows contain digests and identifiers only. They are included in database migration alongside panel state.

The coordinator records a dispatch before calling a participant. Expiry lets a worker inspect the same step for authenticated evidence. A worker may send a new command only after claiming an undispatched step. Checkpoint writes run on the traffic writer, and participant calls run outside the write transaction. Ownership finalization uses the recorded destination verification and updates the central inbound atomically with its checkpoint.

A destination takes a moved inbound under the same rules as a pushed one. The preview and the stage and validate steps refuse a protocol nodes do not host, and anything that belongs to the server the inbound ran on (`ErrHostBoundSetting`).

Node polling records move state before fetching the snapshot and checks it again before merging. This prevents a delayed poll from adopting a staged copy after the reservation changes. The coordinator reads the inbound, client associations, shared memberships, dependent references, central counters and node/email baselines in one database snapshot. That internal capture includes credentials and must stay out of progress responses and logs.

The participant transport negotiates panel identity over verified HTTPS and binds requests to an enrolled node token or verified client certificate. An administrator uses the Inbounds move dialog to preview the change, reserve it and start the worker. Compatible nodes can be explicitly enrolled using the configured node-admin credential. Reservation and step status bind the GUID, generations, epoch, resource and digest. Recovery status lets the enrolled credential inspect its high-water mark and latest receipt without authorizing a runtime mutation.

The participant compares its stored inbound configuration and current client memberships with the coordinator's preview digest. It repeats that comparison before source quiescence and cleanup. The coordinator stages and validates the disabled destination before quiescing the source. It preserves previously recorded usage on the master and leaves both Xray processes running. Removing the source listener closes its connections from Xray-core 26.12.22 on; under an older core an established TCP connection can continue. Usage during the cutover may be skipped. After cleanup, the operator can review the new assignment, adjust destination settings and enable the inbound manually. Inbounds backed by MTProto, TUIC or AmneziaWG and inbounds with managed fallback relationships fail preflight.

A lost reply can be reconciled from the same authenticated participant's durable step receipt. Explicit recovery can retry the exact bound request when the peer has no receipt or verify and finish a pending runtime intent. Changed process or database generations pause in-flight moves. Explicit Recover or Safe Abort can rebind the exact operation after authenticated coordinator and participant receipts, high-water marks, and current inbound state agree. Missing acknowledged receipts and conflicting ownership leave reservations in place. Before resuming with a staged destination, compare its transferable configuration and complete client membership with the digest recorded in the preview. Idle enrollment can be refreshed by an administrator with the same credential. The panel's restore endpoints require backups to preserve completed move history and wait for active moves to be resolved. SQLite checks the uploaded image before replacement. PostgreSQL archive restores validate history inside the restore transaction. Replacing a database outside these restore endpoints requires operator reconciliation with the other panel.

An unstarted reservation from before a panel restart can be cancelled after verifying that its ledger is empty on the coordinator and participants. Create a fresh preview before starting again. During partial reservation, the coordinator requires durable terminal replies even from peers whose reserve reply was missing. A peer with no reservation records a terminal receipt without deleting data, so a delayed Reserve cannot revive the move.

For a disabled move that failed before source quiescence, the administrator can safely cancel. The coordinator persists the abort direction before sending requests, releases the disabled destination first (deleting only its bound staged inbound after proving its listener absent), then releases the source without changing it. Each release has an exact durable receipt; retrying cancellation after a lost acknowledgement resumes the same abort. The central fence stays until both acknowledgements commit. Once quiescence is uncertain, cancellation is refused; explicit recovery may reverify the bound disabled destination, revalidate the local master source, commit the missing disable and remove only its listener.

Recovery and safe cancellation both ask the participants, so neither ends a move whose other server is gone. The administrator can give up on a paused move instead (`abandon`). The coordinator settles it alone: the inbound stays with the host on record, which is the source before ownership finalization and the destination after it, and since a destination is always left disabled no step can leave two hosts serving it. In the same transaction the job drops its fence and records which node still has to release its reservation and which copy it has to delete, as a pending inbound deletion. `releaseAbandonedMoves` sends the release at the start of the node's next reconcile. The participant accepts it from the credential that made the reservation, at any step and after a restart of either panel. When the coordinator is the one that is gone, the participant's own Inbounds page lists the reservation after two minutes (`GET /move/held`) and the administrator releases it there; the inbound stays as it is, and a coordinator that returns is refused every further step.

---

## 9. Build / Test / Lint (verify your changes)

The canonical gate is the **Makefile** (mirrors CI): `make verify`. Also: `make gen`
(regenerate Zod/OpenAPI), `make lint` (Go + frontend), `make test` (Go `-shuffle=on` +
frontend), `make race`, `make build`. Run `make help` for everything. Raw commands:

**Backend (Go):**

```bash
go build ./...                      # compile everything
go test ./...                       # run all Go tests (many *_test.go alongside sources)
go test ./internal/web/service/...  # focused: service-layer tests
go test ./internal/xray/...         # hot-diff / process / api tests
go test ./internal/sub/...          # subscription + golden link tests
go vet ./...                        # static checks
golangci-lint run                   # full lint (gofumpt + goimports formatting)
go run main.go                      # run the panel locally (serves embedded dist if built)
```

**Frontend (`cd frontend`, Node 26 — see `.nvmrc`):**

```bash
npm install
npm run dev          # Vite dev server on :5173; proxies API to Go backend on :2053 (run `go run main.go` too)
npm run typecheck    # tsc --noEmit
npm run lint         # oxlint src
npm run test         # vitest (incl. golden config-generation snapshots)
npm run gen          # regenerate src/generated/* from Go (gen:zod + gen:api)
npm run build        # gen:api + vite build → outputs to internal/web/dist (then rebuild Go binary to embed)
```

**Full local loop:** `cd frontend && npm run build` (refresh embedded `dist/`) → back to repo
root → `go build ./...` / `go run main.go`.

**Docker:** `docker compose up -d` (uses `Dockerfile` + `DockerEntrypoint.sh`).

**CI** (`.github/workflows/`): `ci.yml` (build/test/lint),
`mutation.yml` (mutation testing), `docker.yml` + `release.yml`
(multi-arch image + release builds), `cleanup_caches.yml`, `claude-pr-review.yml` (PR review
only - it changes no code), `claude-issue-analyst.yml` (issue triage). A maintainer re-runs
them with a comment starting `@claude review` on a PR or `@claude analyze` on an issue.

---

## 10. Gotchas & conventions

- **Module path is `.../v3`.** Internal imports use `github.com/mhsanaei/3x-ui/v3/internal/...`.
- **SQLite vs Postgres.** Default is SQLite at `{XUI_DB_FOLDER}/x-ui.db`. Postgres via
  `XUI_DB_TYPE=postgres` + `XUI_DB_DSN`. Some SQL paths are dialect-aware (`database/dialect.go`);
  test both when touching raw queries (there are `*_scale_postgres_test.go` suites).
- **`Inbound.Settings` / `StreamSettings` / `Sniffing` are raw JSON strings**, not structured
  columns. Parsing/validation happens in services and the `xray` package, not in GORM.
- **Hot-reload is the default; full restart is the fallback.** Changes that look config-only
  but cause a restart usually mean the diff in `xray/hot_diff.go` didn't recognize them as hot.
- **Node TLS:** remote calls honor `TlsVerifyMode` (`verify`/`skip`/`pin`/`mtls`). "Works on
  skip, fails on verify/pin/mtls" → cert/fingerprint handling in `service/node.go`
  (`FetchCertFingerprint`), `service/node_mtls.go`, and `runtime/tls_client.go`.
- **Restart is signal-driven.** `main.go` traps SIGHUP to restart panel+sub servers; the
  in-process restart hook (`global.SetRestartHook`) funnels into the same path.
- **i18n:** backend catalogs in `internal/web/translation/` (14 locales, shared with the
  frontend); frontend wiring in `frontend/src/i18n/`. Persian (`fa_IR`) is a first-class
  locale (Jalali calendar via `persian-calendar-suite`).
- **Tests live next to code** (`foo.go` ↔ `foo_test.go`), plus golden snapshots in
  `frontend/src/test/golden/fixtures/` for config generation — update fixtures intentionally,
  not blindly, when output changes.

## AmneziaWG outbound pseudo-protocol

The template stores `protocol: "amneziawg"` rows verbatim; Xray-core has no
such proxy. At config generation (`GetXrayConfig` and the outbound latency
probe's batch config) each row is swapped by `amneziawgnet.BuildSocksBridge`
into a loopback socks outbound pointed at the panel's egress server (port
`EgressBasePort`), authenticating with the row's tag as username. Sibling keys
(`mux`, `sendThrough`, `targetStrategy`, `streamSettings.sockopt`) survive the
swap. The embedded amneziawg-go client device lives in the panel process; an
unbridgeable entry (unreadable settings, empty/non-string tag) fails config
generation instead of skipping, because a skipped entry leaves
`protocol: "amneziawg"` behind -- which makes Xray refuse the whole config.

Traffic flow: Xray socks client -> egress SOCKS5 server (tag = username) ->
per-tag device netstack -> amneziawg-go tunnel. Domain targets are resolved by
a DNS exchange through that same netstack (`resolveTunnelVia`, default server
`DefaultTunnelDNSServer`), so names never leak to the panel host's resolver and
answers are valid at the tunnel's location; results cache for 60s. UDP flows
key sessions on the resolved address:port. Peer endpoints may be hostnames:
`resolvingBind.ParseEndpoint` resolves once at configure time (kernel
`wg setconf` semantics); a hostname whose DNS dies later needs a template
re-save or job restart to re-resolve.

`randomTrailers` defaults to false wherever the panel does not control the
peer (outbound form/schema): a receiver without 3.1 trailers silently drops
oversized packets from a sender with it enabled.
