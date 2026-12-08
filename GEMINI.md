# GEMINI.md

本仓库（`TEAMO233/3x-ui`，当前版本 `3.12.0-teamo.1`，见 `internal/config/version`）的 AI 代理开发与运维操作手册。更详尽的参考文档：

- `docs/architecture.md`：请求链路、定时任务总表、按症状定位文件索引与分层规则（不确定文件位置时直接查阅，不要盲猜）。
- `CONTRIBUTING.md` / `frontend/CLAUDE.md`：本地环境搭建、前端详细规范与 Storybook 工作流。
- `REVIEW.md`：PR 缺陷分级标准与高风险改动检查清单。

---

## 1. Fork 定位与保留的定制能力

本项目是基于上游 `MHSanaei/3x-ui` 持续同步并整合 Fourgetu 定制基线的中文增强分支。**Go module 路径保持上游 `github.com/mhsanaei/3x-ui/v3`**。

- **冲突原则**：上游实现与分支定制冲突时优先保留上游实现，再在兼容层恢复定制能力（同步记录见 `docs/upstream-v3.10.0-sync.md`）。
- **必须保护的分支定制**：
  - **用户级独立上下行限速**：`internal/userspeed/`、`internal/web/service/client_speed_limit.go`、`model.ClientSpeedLimit`；通过托管 **GOST 3.3.0** 子进程实现端口映射与独立限速。支持本机 VLESS/VMess/Trojan（TCP/WS/gRPC/HTTPUpgrade/XHTTP）及 Shadowsocks（TCP/UDP）；**不覆盖** MASQUE、XDRIVE 或远程入站（远程入站须在承载面板配置）。
  - **增强面板功能**：一键推荐协议模板（含共用订阅 ID）、中转/落地分流向导、多服务器远程部署、入站多客户端二维码（遵循 PQ 密钥长度隐藏规则，MASQUE 隐藏快捷入口）、入站批量删除与孤儿客户端清理、客户端来源筛选与防重名编号。
  - **默认发布源**：自更新与安装脚本默认指向 `TEAMO233/3x-ui`（`internal/web/service/panel/panel.go`，支持环境变量 `XUI_REPO` / `XUI_BRANCH` 覆盖）。

---

## 2. 技术栈与运行时模型

### 后端
- **语言与核心框架**：Go `1.27.4`（`go.mod`）、Gin `v1.12`、GORM `v1.31`、`robfig/cron/v3`（秒级调度，默认挂载 `SkipIfStillRunning` + `Recover`）、`gorilla/websocket`、`nicksnyder/go-i18n/v2`、`mymmrac/telego`（Telegram Bot）、Discord REST/Gateway v10、`modelcontextprotocol/go-sdk`（内置 MCP Server，`/panel/api/mcp`，默认关闭）、`gopsutil/v4`。
- **数据库**：
  - 默认 SQLite（`github.com/mattn/go-sqlite3`，Linux 默认 `/etc/x-ui/x-ui.db`，Windows 默认在可执行文件目录）。**依赖 CGo，必须具备 C 编译器，`CGO_ENABLED=0` 无法编译。**
  - 可选 PostgreSQL（`XUI_DB_TYPE=postgres` + `XUI_DB_DSN`），方言差异集中于 `internal/database/dialect.go`。
- **协议运行形态（区分外部子进程与进程内服务）**：
  - **外部托管子进程**：
    1. `Xray-core`（`internal/xray/process.go`）：核心代理引擎；变更优先经 `internal/xray/hot_diff.go` + gRPC API 热应用，结构性变化才触发防抖重启（`@every 30s` 消费 need-restart 标志）。
    2. `mtg-multi`（`internal/mtproto/`）：MTProto 入站独立多 secret 子进程（非 Go 依赖，由 `DockerInit.sh` / `release.yml` 打包），支持 bearer-token 保护的 `PUT /secrets` 热更新与 `POST /secrets/{name}/reset-quota` 配额重置。
    3. `gost` 3.3.0（`internal/userspeed/`）：用户级独立上下行限速子进程，默认配置位于数据库目录下的 `gost/`（可通过 `XUI_GOST_CONFIG_PATH` 覆写）。
  - **进程内原生 Go 服务**（无外部二进制，通过本地回环 SOCKS5 桥接 Xray-core）：
    1. **AmneziaWG**（`internal/amneziawg/` + `internal/amneziawgnet/`）：`amneziawg-go` + gVisor userspace netstack，支持入站与伪协议 `protocol: "amneziawg"` 出站桥接。
    2. **TUIC v5**（`internal/tuic/`）：基于 `github.com/apernet/quic-go` 的进程内 QUIC 服务器 + `socks_bridge.go` 与本地流量计量。

### 前端（`frontend/`）
- **核心栈**：React 19 + Ant Design 6 + TypeScript 7（strict）+ Vite `8.4.0`（精确锁版本）+ React Router 8 + TanStack Query 5 + React Hook Form 7 + Zod 4 + CodeMirror 6 + uPlot。
- **工具链**：Node `26`（`.nvmrc`）、npm `11+`、`oxlint` + `oxfmt` + `vitest` 5（`unit` / `components`(jsdom) / `storybook`(Playwright Chromium) 三个 project）+ `msw` 3 + Storybook 10。
- **构建与嵌入**：产出 3 个独立 HTML 入口到 `internal/web/dist/`（gitignored），经 `internal/web/web.go` 的 `//go:embed all:dist` 嵌入 Go 二进制：
  - `index.html`：管理面板 SPA（`src/main.tsx`，路由挂载于 `{basePath}/panel`，懒加载页面）
  - `login.html`：登录 + 2FA 独立入口（`src/entries/login.tsx`）
  - `subpage.html`：公开订阅页独立入口（`src/entries/subpage.tsx`）
  - **注意**：历史 Go HTML 模板与 `web/assets/` 已彻底删除，不要在 `internal/web/` 下寻找模板文件。

### 文档站（`docs/`）
- 独立 Next.js 16 + Fumadocs 项目（pnpm 12，独立 CI `.github/workflows/docs-ci.yml`，**不包含在根目录 `make verify` 内**）。
- `docs/lib/xray/` 维护着**第三套**独立的分享链接与安装命令实现，修改链接格式或安装脚本行为时必须同步核对。

---

## 3. 目录结构速查

```text
3x-ui/
├── main.go                       # 入口、SIGHUP 重启循环与 CLI（run / migrate / migrate-db / encrypt-tokens / setting / cert）
├── Makefile                      # 本地与 CI 统一任务入口（make help / make verify）
├── .golangci.yml                 # golangci-lint v2 配置（gofumpt + goimports）
├── internal/
│   ├── config/                   # 全部 XUI_* 环境变量解析、路径与内嵌 version/name
│   ├── crypto/nodetoken/         # 节点 bearer token 加密编解码与密钥加载
│   ├── database/                 # db.go（InitDB/AutoMigrate/手写迁移）、migrate_data.go、dialect.go、dump_sqlite.go
│   │   ├── model/                # 全部 GORM 模型（model.go 及节点/全局流量等辅助模型）
│   │   └── dbtest/               # 测试用模板库 dbtest.InitDB（复用已迁移 SQLite，快 ~7x）
│   ├── eventbus/                 # 进程内缓冲 pub/sub（outbound/node 健康、xray.crash、cpu/memory.high、login.attempt）
│   ├── xray/                     # Xray 子进程监管、配置生成、gRPC API、hot_diff.go、dnsconf/、geodata/
│   ├── mtproto/                  # mtg-multi 子进程管理与流量采集
│   ├── amneziawg/                # AmneziaWG 3.1 混淆参数生成/校验与端口转发解析
│   ├── amneziawgnet/             # 嵌入式 amneziawg-go + gVisor netstack 运行时与 SOCKS5 桥接
│   ├── tuic/                     # 进程内原生 Go TUIC v5 服务器与 SOCKS5 桥接
│   ├── userspeed/                # GOST 3.3.0 用户级限速进程监管
│   ├── pia/                      # PIA WireGuard 协议客户端
│   ├── tunnelmonitor/            # 仅靠 XUI_TUNNEL_HEALTH_* 环境变量驱动的隧道探活与自愈重启
│   ├── sub/                      # 独立公开订阅服务（raw / JSON / Clash YAML、Host 覆写、外部订阅聚合）
│   ├── web/                      # 管理面板 HTTP/WS 服务（内嵌 dist/ 与 translation/）
│   │   ├── web.go                # 路由装配（initRouter）与定时任务注册（startTask）
│   │   ├── controller/           # 薄 HTTP 处理器（绑定/校验/响应）
│   │   ├── service/              # 核心业务逻辑与事务（含 tgbot/、discord/、email/、outbound/、panel/、integration/）
│   │   ├── runtime/              # ⭐ Local（本机 gRPC）与 Remote（mTLS/pin/verify/skip HTTPS）统一分发接口
│   │   ├── job/                  # 后台定时任务（流量采集、IP 限流、节点心跳/同步、协议对账、重置与清理）
│   │   ├── middleware/           # 安全头、请求体限制、域名校验、CSRF、zstd+SHA-256 配置信封
│   │   ├── mcp/                  # 内置 MCP Server（/panel/api/mcp，受 API token 作用域控制，默认关闭）
│   │   ├── locale/ + translation/# i18n 加载器与 14 个共享语言 JSON（前后端共用）
│   │   ├── entity/ / session/ / network/ / global/ / websocket/
│   │   └── dist/                 # ⚠️ Vite 构建产物（gitignored，禁止手改）
│   ├── nodee2e/                  # 真实双进程 Master + Node 同步端到端测试
│   ├── testpg/                   # PostgreSQL 测试隔离辅助
│   ├── logger/                   # op/go-logging + lumberjack 日志轮转
│   └── util/                     # 纯叶子工具包（link/、crypto/、sys/、ldap/、netsafe/、wireguard/ 等）
├── frontend/
│   ├── vite.config.js            # 3 入口构建到 ../internal/web/dist；dev :5173 代理到 Go :2053
│   ├── vitest.config.ts          # unit / components / storybook 三套测试配置
│   ├── .oxlintrc.json / .oxfmtrc.json / tools/oxlint/input-number-guard.mjs
│   ├── scripts/build-openapi.mjs # 组装 frontend/public/openapi.json
│   └── src/
│       ├── main.tsx / routes.tsx / entries/ / layouts/
│       ├── pages/                # 路由页面（index, inbounds, clients, groups, nodes, hosts, settings, xray, api-docs, sponsors, login, sub）
│       ├── api/                  # fetch + CSRF（http-init.ts）、TanStack Query（queryKeys.ts, queries/）、websocketBridge.ts
│       ├── schemas/              # Zod 单一事实源（协议、表单、API）
│       ├── generated/            # ⚠️ openapigen 自动生成（schemas/types/zod/examples，禁止手改）
│       ├── components/           # 跨页复用组件（含 form/rhf/ React Hook Form 封装与 .stories.tsx）
│       ├── lib/xray/             # 前端纯函数域逻辑（链接生成、协议默认项、表单⇄线格式适配、AWG 混淆）
│       └── test/                 # Vitest 用例、golden 快照与 i18n-dead-keys.test.ts
├── tools/openapigen/             # Go 代码生成器：扫描 Go struct（StructAllow）生成 frontend/src/generated/*
├── docs/                         # Fumadocs 文档站 + docs/public/openapi.json + docs/lib/xray/
└── install.sh / update.sh / x-ui.sh / Dockerfile / Dockerfile.release / x-ui.service.*
```

---

## 4. 不可破坏的架构与流程约束

1. **根因修复，不做掩盖症状的补丁**
   - 变更规模取决于正确修复所需，而非追求最少行数；但不附带无关重构或投机扩展点（重构单独提交）。
2. **严格分层与 `runtime.Runtime` 分发铁律**
   - `controller/` 禁止直接查 GORM 或调 Xray，只做入参绑定、校验与调 `service/`。
   - **任何变更入站/客户端状态的操作必须经 `runtime.Runtime`（`internal/web/runtime/`）分发**，严禁从 controller、cron job 或 service 直接调用 `internal/xray/api.go`——直调会让单机测试通过，但静默破坏所有多节点部署。
   - 新增 `runtime.Remote` 方法时，必须在 `internal/web/node_contract_test.go` 补充契约用例（否则 `make test-go` 失败），多轮同步行为需在 `internal/nodee2e/node_sync_test.go` 覆盖。
   - 跨模块通知统一发布到 `internal/eventbus/`，不要在业务/任务层直接引入 `tgbot`/`discord`/`email`。
   - `internal/util/*` 不得反向依赖 `service`/`controller`/`database`。
3. **新增或修改 API 路由的 4 步闭环**
   - Step 1：在 `internal/web/controller/` 注册路由后，同步维护 `frontend/src/pages/api-docs/endpoints.ts`（覆盖 `/panel/api/*` 及 `routes_contract_test.go` 声明的会话/WS 路由；`TestRouteRegistryContract` 双向校验漏记与过期项）。
   - Step 2：新增跨 API 边界的 Go struct 必须加入 `tools/openapigen/main.go` 的 `StructAllow` 白名单，并通过 struct tag `example:"..."` 提供示例（不要手写示例）。
   - Step 3：执行 `make gen` 刷新 `frontend/src/generated/*` 与 `frontend/public/openapi.json`。
   - Step 4（`make docs-openapi-check` 校验 OpenAPI 一致性，MDX 需手动刷新）：将 `frontend/public/openapi.json` 复制到 `docs/public/openapi.json`，并运行 `cd docs && pnpm gen:api` 更新 `docs/content/docs/en/reference/api/`。
4. **数据库模型变更与双库兼容**
   - 修改 `internal/database/model/` 必须在 `internal/database/db.go`（必要时含 `internal/database/migrate_data.go`）编写兼容存量数据的迁移。
   - **没有独立迁移文件，也没有 down-migration**：升级必须保留存量运维数据、容忍旧行零值/旧 JSON 形态，且在 SQLite 与 PostgreSQL 上行为一致。
   - `Inbound.Settings` / `StreamSettings` / `Sniffing` 为原始 JSON 字符串列，校验与结构演化在 service 及 `internal/xray/` 中处理。
5. **i18n 双向强一致**
   - 翻译词条统一存放在 `internal/web/translation/` 下的全部 **14 个 JSON**（Go 与前端共享），插值使用单花括号 `{var}`（非 `{{var}}`）。
   - 新增英文 key 必须**同一提交**写入全部 14 个 locale 文件并在 Go 或 `frontend/src` 中被引用；`frontend/src/test/i18n-dead-keys.test.ts` 对缺键与死键双向报错。
   - 涉及波斯语（`fa-IR`）/ 阿拉伯语（`ar-EG`）文本时，将代码标识符独立成行以保证 RTL 可读性。
6. **多端协议与线格式同步**
   - 分享链接/订阅存在三套独立实现：Go（`internal/util/link/` + `internal/sub/`）、前端（`frontend/src/lib/xray/`）、文档站（`docs/lib/xray/`）。
   - AmneziaWG 3.1 混淆参数存在 Go（`internal/amneziawg/params.go`）与 TS（`frontend/src/lib/xray/amneziawg-obfuscation.ts`）两套实现。
   - 修改任何发往 Xray/mihomo/sing-box/mtg-multi/GOST 的线格式或链接参数时，必须跨实现核对并检查下游客户端兼容性。
7. **禁止手改生成文件**
   - 禁止直接编辑 `frontend/src/generated/*`、`internal/web/dist/*`、`frontend/public/openapi.json`、`docs/public/openapi.json`。

---

## 5. 代码风格与规范

### 通用规则
- **注释硬上限（Go / TS / TSX，Linter 不检查，必须自觉遵守）**：单个注释块**最多 2 行**。优先用清晰命名表达含义，注释仅记录名字无法表达的 *why*（不变量、Issue 号、非显而易见的约束）。豁免：`//go:build`、`//go:generate`、`//nolint:` 等编译/工具指令与 HTML 注释。
- **提交信息**：Conventional Commits — `type(area): short imperative summary`（常用 type：`fix`、`feat`、`chore`、`refactor`、`perf`、`docs`、`style`），正文说明改动动机。

### Go 规范
- 必须通过 `make lint-go`（`.golangci.yml` v2）：格式化采用 `gofumpt` + `goimports`（本地包分组前缀 `github.com/mhsanaei/3x-ui`）；额外启用 `bodyclose`、`errorlint`、`noctx`、`misspell`、`rowserrcheck`、`sqlclosecheck`、`unconvert`、`usestdlibvars`；已豁免 `staticcheck` 的 `ST1005`（保留用户可见错误文案首字母大写）。
- 仅使用标准库 `testing`（**禁止引入 `testify`**），采用表驱动 + `t.Run` + `t.Helper()`。

### 前端规范（`frontend/`）
- **UI 组件库**：仅使用 **Ant Design 6**，**禁止引入 Tailwind 或 shadcn**（仅 `docs/` 站使用 Tailwind）。
- **组件与类型**：仅写函数组件 + Hooks（禁止类组件）；路径别名 `@/*` 指向 `src/*`；TypeScript 启用 `strict`、`verbatimModuleSyntax`、`noUnusedLocals`、`noUnusedParameters`。
- **Lint & Format**：
  - `oxlint` 强制错误项：`typescript/no-explicit-any`、`typescript/ban-ts-comment`、`react-hooks/rules-of-hooks`、`react-hooks/exhaustive-deps` 等。
  - `oxfmt` 规则：分号 `true`、单引号 `true`、尾随逗号 `all`、行宽 `100`、2 空格缩进。
  - **自定义规则 `input-number/no-synthetic-clear`**（`frontend/tools/oxlint/input-number-guard.mjs`）：在 `src/pages/settings/**/*.tsx` 与 `src/pages/xray/**/*.tsx`（排除 `*Modal.tsx`）中，清空 `InputNumber` 时严禁用 `v ?? N` / `Number(v) || N` 写入合成值，必须使用 `@/utils/onNumber` 的 `onNumber()` 包装 `onChange`。
- **状态与表单**：
  - 服务端数据走 TanStack Query（`src/api/queryKeys.ts` + `src/api/queries/`，mutation 后精准失效，WebSocket 经 `src/api/websocketBridge.ts` 灌入缓存）；HTTP 请求经 `HttpUtil`（`src/utils/index.ts`，底层初始化在 `src/api/http-init.ts`）。
  - 表单状态统一用 React Hook Form（`useZodForm` + `FormField` + `rhfZodValidate`，位于 `@/components/form/rhf`，外层包 `FormProvider`），AntD `<Form>` 仅作布局容器；复杂共享编辑器（FinalMask / Sniffing / Sockopt）以 `value`/`onChange` 适配器形式经 `Controller` 接入。
  - Zod（`src/schemas/`）是 Xray 配置模型的唯一事实源，一律 `z.infer` 推导类型，生产 schema 不使用 `.loose()`。
- **新增面板页面**：
  1. 在 `frontend/src/pages/<kebab-name>/<PascalName>.tsx` 创建页面组件；
  2. 在 `frontend/src/routes.tsx` 的 `/panel` 子路由中 `lazy()` 注册；
  3. 需要菜单入口时更新 `frontend/src/layouts/AppSidebar.tsx`。
- **Storybook**：`frontend/src/components/` 下新增或修改复用组件时，同步维护同目录 `<Component>.stories.tsx`（带 `tags: ['autodocs']`，通过 `argTypes` / `parameters.docs` 描述属性，不写 JSDoc）。
- **Vite 锁版本**：`frontend/package.json` 中 `vite` 锁定精确版本号（无 `^`），升级需同时验证 `npm run dev` 与 `npm run build`。

---

## 6. 测试原则与验证命令

### TDD 与有效测试要求
- 遵循 **红 → 绿 → 重构**：修 Bug 先写复现测试并确认它因该 Bug 失败；新功能先写首个行为测试再实现。若测试后补，必须回退代码验证其确实会变红。
- **严禁假测试**：不测纯 getter/常量/重命名/简单 map 查询；不复述实现公式；不 mock 被测单元本身；不写 `err != nil` / `len > 0` / `toBeDefined()` / `not.toThrow()` 这类弱断言；**严禁为让红测变绿而盲目 `npx vitest run -u` 刷快照**。
- **Go 测试性能技巧**：需要临时 SQLite 时优先用 `dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))`（复用已迁移模板并自动注册清理，比每次跑 `database.InitDB` 快约 7 倍）；仅在测试重开已有 DB 文件或手工构造旧库迁移时直调 `database.InitDB`。

### 常见本地开发踩坑
- **裸跑 `go build`/`go test` 报错 `pattern all:dist: no matching files found`**：新克隆仓库没有 `internal/web/dist/`，先执行 `make dist-stub`（所有 `make` Go 目标已自带该依赖）。
- **Node 版本不对**：必须 Node 26（`.nvmrc`）；`make gen` 直接导入 `.ts` 文件依赖其原生类型剥离，Node 22 会报 `ERR_UNKNOWN_FILE_EXTENSION`。
- **Playwright 浏览器缺失**：`cd frontend && npm test` 包含无头 Chromium Storybook 测试，首次需运行 `cd frontend && npx playwright install --with-deps chromium`。
- **`XUI_DEBUG=true` 调试白屏 404**：调试模式下 HTML 来自编译时冻结的 `embed.FS`，但 JS/CSS 从磁盘读取。每次 `cd frontend && npm run build` 改变了 asset hash 后，**必须重启 `go run .`**。日常 UI 迭代建议先启动 `go run .`（`:2053`），再在 `frontend/` 执行 `npm run dev`（`:5173` HMR 代理）。
- **`go test ./...` 绿了不代表全链路跑完**：Postgres、Xray gRPC E2E、Master+Node E2E、Scale 测试在未设置对应环境变量（`XUI_DB_TYPE`/`XUI_DB_DSN`、`XRAY_E2E_BINARY`、`XUI_NODE_E2E_BINARY`、`XUI_SCALE_TEST`）时会 `t.Skip`。

### 常用命令速查

```bash
# 完整本地 PR 门禁（等同主要 CI 检查：gen-check + lint + format-check + typecheck + test + build + build-storybook + docs-openapi-check）
make verify

# 单独步骤
make dist-stub       # 初始化空的 internal/web/dist/.gitkeep 供 go:embed 编译
make gen             # Go -> frontend/src/generated/* + frontend/public/openapi.json
make lint            # golangci-lint + oxlint
make format-check    # oxfmt --check
make typecheck       # tsc --noEmit
make test-go         # go test -shuffle=on -count=1（排除 frontend/node_modules）
make test-fe         # cd frontend && npm test（unit + components + storybook）
make build           # 前端构建到 internal/web/dist + go build ./...

# CI 额外高成本门禁（改动 DB/并发/节点同步/解析器时务必加跑）
make race            # go test -race -shuffle=on -count=1 -timeout 25m
make node-e2e        # 编译真实二进制并运行双进程 Master+Node 同步 E2E
make vulncheck       # govulncheck ./...
go test -run '^$' -fuzz 'FuzzParseLink$' -fuzztime=30s ./internal/util/link/
go test -run '^$' -fuzz 'FuzzDecodeCertPin$' -fuzztime=30s ./internal/web/runtime/

# 文档站（修改 API 或 docs/** 时）
cp frontend/public/openapi.json docs/public/openapi.json
cd docs && pnpm gen:api && pnpm typecheck && pnpm test
```
