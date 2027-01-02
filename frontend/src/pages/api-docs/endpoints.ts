export type HttpMethod = 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE' | 'HEAD';
export type ParamLocation =
  | 'path'
  | 'query'
  | 'header'
  | 'body'
  | 'body (form)'
  | 'body (json)'
  | 'body (multipart)';
export type ParamType =
  | 'string'
  | 'integer'
  | 'integer[]'
  | 'string[]'
  | 'number'
  | 'boolean'
  | 'object'
  | 'object[]'
  | 'array'
  | 'file';

export interface EndpointParam {
  name: string;
  in: ParamLocation;
  type: ParamType;
  desc?: string;
  optional?: boolean;
  defaultValue?: string | number | boolean;
  minLength?: number;
  pattern?: string;
  enum?: readonly (string | number | boolean)[];
}

export interface Endpoint {
  method: HttpMethod;
  path: string;
  summary: string;
  description?: string;
  deprecated?: boolean;
  params?: EndpointParam[];
  body?: string;
  response?: string;
  errorResponse?: string;
  errorStatus?: number;
  requestSchema?: Record<string, unknown>;
  bodyRequiredOneOf?: string[];
  responseSchema?: string;
  responseSchemaNullable?: boolean;
  responseSchemaArray?: boolean;
  responseSchemaArrayNullable?: boolean;
  responseObjectSchema?: Record<string, unknown>;
  responses?: Record<string, Record<string, unknown>>;
  security?: readonly Record<string, readonly string[]>[];
}

export interface SubscriptionHeader {
  name: string;
  desc: string;
}

export interface Section {
  id: string;
  title: string;
  description?: string;
  subHeader?: SubscriptionHeader[];
  endpoints: Endpoint[];
}

const clientNodeApplyResponse = {
  responseSchema: 'ClientNodeApplyResponse',
  responseSchemaNullable: true,
} satisfies Partial<Endpoint>;

const clientNodeApplyDescription =
  '\n\nFor node-backed inbounds, `obj.nodeResults` reports each affected node. `applied` means the direct peer acknowledged the change with no reported downstream work, `pending` means a locally saved change still needs reconciliation, and `failed` means a local inbound write failed. For several inbounds on one node, the least complete result is reported. `obj.nodePending` is true when any local change still needs reconciliation. The outer `success` continues to report local save success. `obj` is null when no node result is available.';

const bulkClientNodeApplyDescription =
  'For node-backed changes, the result can include obj.nodeResults and obj.nodePending alongside the bulk counts and per-email results. A direct acknowledgment with downstream work pending still allows the batch to continue.';

// /inbounds/update replaces the whole row, so it takes the same payload as /add.
const inboundBody =
  '{\n  "enable": true,\n  "remark": "VLESS-443",\n  "listen": "",\n  "port": 443,\n  "protocol": "vless",\n  "expiryTime": 0,\n  "total": 0,\n  "settings": {\n    "clients": [{ "id": "...", "email": "user1" }],\n    "decryption": "none"\n  },\n  "streamSettings": {\n    "network": "tcp",\n    "security": "reality",\n    "realitySettings": { "show": false, "dest": "..." }\n  },\n  "sniffing": {\n    "enabled": true,\n    "destOverride": ["http", "tls"]\n  }\n}';

const outboundSubscriptionBodyParams: EndpointParam[] = [
  {
    name: 'remark',
    in: 'body (form)',
    type: 'string',
    desc: 'Optional display label.',
    optional: true,
  },
  {
    name: 'url',
    in: 'body (form)',
    type: 'string',
    desc: 'Subscription URL (required). Must be a public http(s) address; private/internal targets are blocked unless allowPrivate is true.',
  },
  {
    name: 'tagPrefix',
    in: 'body (form)',
    type: 'string',
    desc: 'Prefix for generated outbound tags. Defaults to the lowest free "sub<N>-" prefix.',
    optional: true,
  },
  {
    name: 'userAgent',
    in: 'body (form)',
    type: 'string',
    desc: 'Custom User-Agent sent when fetching this subscription. Defaults to "3x-ui-outbound-sub/1.0".',
    optional: true,
    defaultValue: '3x-ui-outbound-sub/1.0',
  },
  {
    name: 'updateInterval',
    in: 'body (form)',
    type: 'integer',
    desc: 'Seconds between auto-refreshes. Default 600.',
    optional: true,
    defaultValue: 600,
  },
  {
    name: 'enabled',
    in: 'body (form)',
    type: 'boolean',
    desc: 'Whether the subscription is active. Default true.',
    optional: true,
    defaultValue: true,
  },
  {
    name: 'allowPrivate',
    in: 'body (form)',
    type: 'boolean',
    desc: 'Allow the URL, and the servers the subscription lists, to be at a private/internal/loopback address. Default false.',
    optional: true,
    defaultValue: false,
  },
  {
    name: 'allowInsecure',
    in: 'body (form)',
    type: 'boolean',
    desc: "Skip TLS certificate verification when fetching the subscription's URL. Default false.",
    optional: true,
    defaultValue: false,
  },
  {
    name: 'prepend',
    in: 'body (form)',
    type: 'boolean',
    desc: "Place this subscription's outbounds before the manual template outbounds. Default false.",
    optional: true,
    defaultValue: false,
  },
];

const subBalancerBodyParams: EndpointParam[] = [
  {
    name: 'remark',
    in: 'body (form)',
    type: 'string',
    desc: 'Display label, used as the config remarks (required).',
  },
  {
    name: 'strategy',
    in: 'body (form)',
    type: 'string',
    desc: 'Balancer strategy: "leastLoad", "leastPing", "roundRobin" or "random". Default "random".',
    optional: true,
    defaultValue: 'random',
  },
  {
    name: 'inboundIds',
    in: 'body (form)',
    type: 'integer[]',
    desc: 'Repeated form keys selecting the member inbounds (required, at least one).',
  },
  {
    name: 'memberWeights',
    in: 'body (form)',
    type: 'object',
    desc: 'leastLoad only: JSON object mapping inbound id to a static weight > 0, e.g. {"3":0.2}. Lower weight = picked more often; absent ids weigh 1. Rejected for other strategies; entries for unselected inbounds are dropped.',
    optional: true,
  },
  {
    name: 'observatory',
    in: 'body (form)',
    type: 'object',
    desc: 'leastPing/leastLoad only: JSON object overriding the panel-wide probe for this balancer, e.g. {"destination":"https://www.google.com/generate_204","interval":"1m","sampling":3}. Omitted or empty members keep the panel value; rejected for other strategies.',
    optional: true,
  },
  {
    name: 'sortOrder',
    in: 'body (form)',
    type: 'integer',
    desc: '1-based position in the subscription list. Default 1.',
    optional: true,
    defaultValue: 1,
  },
  {
    name: 'enabled',
    in: 'body (form)',
    type: 'boolean',
    desc: 'Whether the balancer is emitted. Default true on create; unchanged when omitted on update.',
    optional: true,
  },
];

const subscriptionHeadResponses = {
  '200': { description: 'Subscription is available. Headers match GET; no response body.' },
  '404': { description: 'No enabled client matches the subscription ID.' },
  '500': { description: 'Subscription generation failed.' },
};

const hwidStatusErrorResponses = {
  '404': { description: 'No enabled client matches the subscription ID. Empty body.' },
  '500': { description: 'Database lookup failed. Empty body.' },
};

export const sections: readonly Section[] = [
  {
    id: 'authentication',
    title: 'Authentication',
    description:
      'Two authentication modes are supported. UI sessions use a cookie set by the login endpoint. Programmatic clients (bots, scripts, remote panels) authenticate with a Bearer token taken from Settings → Security → API Token. Both work for every endpoint under /panel/api/*.',
    endpoints: [
      {
        method: 'POST',
        path: '/login',
        summary:
          'Authenticate with username + password and receive a session cookie. Required before any cookie-based API call.',
        params: [
          { name: 'username', in: 'body', type: 'string', desc: 'Panel admin username.' },
          { name: 'password', in: 'body', type: 'string', desc: 'Panel admin password.' },
          {
            name: 'twoFactorCode',
            in: 'body',
            type: 'string',
            desc: 'OTP code when 2FA is enabled. Omit otherwise.',
            optional: true,
          },
        ],
        body: '{\n  "username": "admin",\n  "password": "admin",\n  "twoFactorCode": "123456"\n}',
        response: '{\n  "success": true,\n  "msg": "Logged in successfully"\n}',
        errorResponse: '{\n  "success": false,\n  "msg": "Wrong username or password"\n}',
      },
      {
        method: 'POST',
        path: '/logout',
        summary:
          'End this session: every copy of its cookie stops working, other logins stay signed in. If that cannot be recorded, the answer is a failure and the session goes on. Requires the CSRF header for browser sessions.',
        response: '{\n  "success": true\n}',
        errorResponse: '{\n  "success": false,\n  "msg": "Something went wrong"\n}',
      },
      {
        method: 'GET',
        path: '/csrf-token',
        summary:
          'Mint a CSRF token for the current session. The SPA replays it in the X-CSRF-Token header on unsafe requests. Bearer-token callers can skip this — the middleware short-circuits CSRF for authenticated API requests.',
        response: '{\n  "success": true,\n  "obj": "csrf-token-string"\n}',
        security: [],
      },
      {
        method: 'GET',
        path: '/sponsors',
        summary:
          'Public. Active paid sponsor placements read from the project sponsors.json (cached for 1h); entries outside their from/until window are dropped. Logos are proxied by the panel at /sponsors/logo/{name}. Used by the login page and panel sponsor slots.',
        responseSchema: 'SponsorList',
        security: [],
      },
      {
        method: 'POST',
        path: '/getTwoFactorEnable',
        summary:
          'Returns whether 2FA is enabled on the panel — used by the login page to decide whether to show the OTP field.',
        response: '{\n  "success": true,\n  "obj": false\n}',
      },
    ],
  },

  {
    id: 'inbounds',
    title: 'Inbounds',
    description:
      'Manage inbound configurations and their clients. All endpoints live under /panel/api/inbounds and require a logged-in session or Bearer token. Link-generating endpoints honour forwarded headers only when the request comes from a configured trusted proxy.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/inbounds/list',
        summary:
          'List every inbound owned by the authenticated user, including each inbound’s clientStats traffic counters. settings, streamSettings, and sniffing are returned as nested JSON objects (no escaped strings); legacy callers that send them back as JSON-encoded strings are still accepted on write.',
        responseSchema: 'Inbound',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/:id/preview',
        summary:
          'Check a disabled inbound move and return the endpoints, client count and confirmation digest.',
        requestSchema: {
          type: 'object',
          required: ['destinationId'],
          properties: { destinationId: { type: 'integer', minimum: 0 } },
        },
        responseSchema: 'InboundMovePreview',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/:id/reserve',
        summary:
          'Reserve an inbound using the confirmed preview digest. Destination ID zero selects the master.',
        requestSchema: {
          type: 'object',
          required: ['destinationId', 'snapshotDigest'],
          properties: {
            destinationId: { type: 'integer', minimum: 0 },
            snapshotDigest: { type: 'string' },
          },
        },
        responseSchema: 'InboundMoveStatus',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/move/:id/status',
        summary: 'Read the latest move of an inbound owned by the signed-in user.',
        responseSchema: 'InboundMoveStatus',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/move/held',
        summary:
          'List the inbounds of this panel that a move of another panel has kept from being changed for more than two minutes. inboundId is 0 while the move has not sent the inbound yet.',
        responseSchema: 'HeldInbound',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/operation/:operation/start',
        summary: 'Queue a reserved move. The resulting inbound remains disabled.',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/operation/:operation/cancel',
        summary: 'Cancel a reservation or safely abort before source quiescence.',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/operation/:operation/recover',
        summary:
          'Check the bound participant evidence and resume a move when the uncertain step is verified.',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/operation/:operation/abandon',
        summary:
          'Give up on a paused move without asking its nodes, for one that is gone. The inbound stays on the host this panel has for it and a node that comes back drops the copy it should not have. For a move of another panel, listed by /move/held, it frees the inbound of this panel as it is.',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/move/enroll/:id',
        summary:
          'Use the configured node-admin credential to enroll this panel as a move coordinator on the selected node.',
      },
      {
        method: 'GET',
        path: '/panel/api/inboundMovePeer/identity',
        summary:
          'Internal node protocol. Read the participant ID, incarnation, and protocol version.',
      },
      {
        method: 'POST',
        path: '/panel/api/inboundMovePeer/enroll',
        summary: 'Internal node protocol. Enroll a coordinator using a node-admin credential.',
      },
      {
        method: 'POST',
        path: '/panel/api/inboundMovePeer/preflight',
        summary:
          'Internal node protocol. Check that the authenticated participant can stage or release the inbound.',
      },
      {
        method: 'POST',
        path: '/panel/api/inboundMovePeer/reserve',
        summary: 'Internal node protocol. Bind a move to an exact local resource.',
      },
      {
        method: 'POST',
        path: '/panel/api/inboundMovePeer/apply',
        summary: 'Internal node protocol. Apply one bound disabled move step and return evidence.',
      },
      {
        method: 'POST',
        path: '/panel/api/inboundMovePeer/status',
        summary: 'Internal node protocol. Read the receipt of an authenticated operation.',
      },
      {
        method: 'POST',
        path: '/panel/api/inboundMovePeer/recoveryStatus',
        summary: 'Internal node protocol. Read authenticated epoch and recovery evidence.',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/trafficSnapshot',
        summary:
          'Internal node sync v1: complete raw local counters and online state on every poll, or one revision-bound inbound structure part.',
        description:
          'Supports two mutually exclusive query modes using admin, node-admin or node-sync authorization:\n\n' +
          '1. **Snapshot mode** (`revision`, `structureRevision`, `omitLastOnline`, `structureMode`): returns `NodeTrafficSnapshotV1`. Omit `revision` when no catalog is cached; a matching `structureRevision` permits omitting unchanged `structure`; `structureMode=parts-v1` returns a refs-only manifest (`structure.inbounds: null`, `structure.inboundRefs: [...]`) for nonempty peers.\n' +
          '2. **Structure part mode** (`structurePart` + `partToken`, mutually exclusive with snapshot parameters): returns one stored `Inbound` (`NodeSnapshotInboundPart`: `up`/`down` zeroed, `clientStats: null`, never carrying nonempty stats), sets `Cache-Control: no-store`, and echoes `X-3x-Snapshot-Part-Token`. Returns `400` on malformed or mixed parameters and `409` with `code: "SNAPSHOT_PART_STALE"` when the inbound changed, was deleted, or the peer restarted.',
        params: [
          {
            name: 'revision',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Snapshot mode: opaque revision of the last validated complete catalog. Omit when no catalog is cached.',
          },
          {
            name: 'structureRevision',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Snapshot mode: structure cache token returned by a compatible peer. Send 0 to request the token with a full catalog.',
          },
          {
            name: 'omitLastOnline',
            in: 'query',
            type: 'string',
            optional: true,
            enum: ['1'],
            desc: 'Snapshot mode: set to 1 to omit the duplicate top-level lastOnlineMap.',
          },
          {
            name: 'structureMode',
            in: 'query',
            type: 'string',
            optional: true,
            enum: ['parts-v1'],
            desc: 'Snapshot mode: set to parts-v1 on capable peers to receive inboundRefs instead of inline inbound settings.',
          },
          {
            name: 'structurePart',
            in: 'query',
            type: 'integer',
            optional: true,
            desc: 'Part mode (mutually exclusive with snapshot params): positive inbound ID from structure.inboundRefs. Requires partToken.',
          },
          {
            name: 'partToken',
            in: 'query',
            type: 'string',
            optional: true,
            pattern: '^[0-9a-f]{64}$',
            desc: 'Part mode (mutually exclusive with snapshot params): 64-char lowercase hex token issued in structure.inboundRefs for structurePart.',
          },
        ],
        responses: {
          '200': {
            description:
              'Snapshot envelope (`NodeTrafficSnapshotV1`) in snapshot mode, or single stored inbound (`NodeSnapshotInboundPart`, `clientStats: null`, no nonempty stats) in part mode.',
            headers: {
              'Cache-Control': {
                description: 'Set to `no-store` on structure part responses.',
                schema: { type: 'string' },
              },
              'X-3x-Snapshot-Part-Token': {
                description: 'Echoes the validated `partToken` on structure part responses.',
                schema: { type: 'string' },
              },
            },
            content: {
              'application/json': {
                schema: {
                  type: 'object',
                  properties: {
                    success: { type: 'boolean' },
                    msg: { type: 'string' },
                    obj: {
                      oneOf: [
                        { $ref: '#/components/schemas/NodeTrafficSnapshotV1' },
                        { $ref: '#/components/schemas/NodeSnapshotInboundPart' },
                      ],
                    },
                  },
                },
                example: {
                  success: true,
                  msg: '',
                  obj: {
                    version: 1,
                    revision: '0000000000000000000000000000000000000000000000000000000000000001',
                    structure: { inbounds: [], attachments: [] },
                    inboundTraffic: [],
                    clients: [],
                    onlineEmails: [],
                    onlineTree: {},
                    activeInboundTree: {},
                    lastOnlineMap: {},
                  },
                },
              },
            },
          },
          '400': {
            description:
              'Invalid structureMode, malformed structurePart/partToken, or mixed snapshot and part parameters.',
            content: {
              'application/json': {
                schema: {
                  type: 'object',
                  properties: {
                    success: { type: 'boolean', example: false },
                    msg: { type: 'string' },
                  },
                },
              },
            },
          },
          '409': {
            description: 'Requested structurePart token is stale (`code: "SNAPSHOT_PART_STALE"`).',
            content: {
              'application/json': {
                schema: {
                  type: 'object',
                  properties: {
                    success: { type: 'boolean', example: false },
                    code: { type: 'string', example: 'SNAPSHOT_PART_STALE' },
                    msg: { type: 'string' },
                  },
                },
              },
            },
          },
        },
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/list/slim',
        summary:
          'Same shape as /list but with settings.clients[] stripped down to {email, enable, comment} and ClientStats not enriched with UUID/SubId. Use this for list pages; fetch /get/:id when you need the full per-client payload (uuid, password, flow, ...).',
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "id": 1,\n      "remark": "VLESS-443",\n      "settings": {\n        "clients": [\n          { "email": "alice", "enable": true }\n        ],\n        "decryption": "none"\n      },\n      "clientStats": []\n    }\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/summary',
        summary:
          'List inbound counters and compact client counts for the authenticated panel user.',
        description:
          'Returns no per-client data. Protocols outside the client badge projection, such as Mixed/SOCKS, do not have meaningful client counts. A null online count indicates unavailable or partial coverage. A node-attributed count is based on a legacy node-wide report. observedAt and optional nextRefreshAt are Unix milliseconds and describe the client expiry thresholds for this observation. Admin and node-admin tokens and panel sessions can access this endpoint.',
        responseSchema: 'InboundSummaryRow',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/catalog',
        summary:
          'List inbound metadata for the authenticated user. Returns id, tag, remark, listen, protocol, and port for remote ID lookup and reconciliation.',
        description:
          'Available to panel sessions, admin, node-admin, and node-sync tokens. The catalog queries only metadata columns. An empty catalog is returned as an empty array.',
        responseSchema: 'RemoteInboundOption',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/options',
        summary:
          'Lightweight picker projection of the authenticated user’s inbounds. Returns id, remark, tag, protocol, port, a server-computed tlsFlowCapable flag (true for VLESS on TCP with tls or reality, or on XHTTP with VLESS encryption / vlessenc enabled), and ssMethod (the Shadowsocks cipher, empty for non-Shadowsocks inbounds — used by the client UI to generate a valid Shadowsocks 2022 PSK). Use this for dropdowns and attach pickers — it skips settings, streamSettings, and clientStats so the payload stays small even on panels with thousands of clients.',
        responseSchema: 'InboundOption',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/amneziawgKernelReadiness',
        responseSchema: 'Readiness',
        summary:
          'Whether this host can run an AmneziaWG inbound on the kernel module. Returns ready, host blocker codes (root/tools/module/nft), and the command that fixes them. Saving an inbound also checks its features and rejects IPv6, port forwarding, routeThroughXray, or a pinned listen address that the kernel backend cannot honor.',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/allLinks',
        responseObjectSchema: { type: 'array', nullable: true, items: { type: 'string' } },
        summary:
          'Return every protocol URL (vless://, vmess://, trojan://, ss://, hysteria://, mtproto) across all inbounds and all of their clients. Links are rendered through the subscription engine, so the configured remark template (name-only display part) is applied per client — the same output the client info/QR pages use. Protocols without a URL form (socks, http, mixed, wireguard, dokodemo, tunnel) contribute nothing. Used by the panel’s "Export all inbound links" action.',
        params: [
          {
            name: 'inboundId',
            in: 'query',
            type: 'integer',
            optional: true,
            desc: 'Only this inbound of the authenticated user. Used by the per-inbound "Export links" action.',
          },
        ],
        response:
          '{\n  "success": true,\n  "obj": [\n    "vless://uuid@host:443?security=reality&...#Germany-alice",\n    "vmess://eyJ2IjoyLC..."\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/get/:id',
        summary: 'Fetch a single inbound by numeric ID.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/:id/info',
        summary:
          'Load inbound information and the first compatible client or a page of up to 50 tunnel peers.',
        description:
          'Uses the authenticated panel user’s inbound. WireGuard reads the current clients array or the legacy peers array. AmneziaWG reads clients. Peer pages preserve stored order and return the total peer count and absolute offset. peerEndpoints lists, by email, the hosts that the host rules of a client or its group choose for a tunnel peer: an empty list closes the inbound to that peer, and a peer without an entry uses the hosts of the inbound.',
        params: [
          { name: 'id', in: 'path', type: 'integer', desc: 'Inbound ID.' },
          { name: 'page', in: 'query', type: 'integer', optional: true, defaultValue: 1 },
        ],
        responseSchema: 'InboundInfoPage',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/:id/clients',
        summary: 'Page through an owned inbound’s client badge.',
        description:
          'Returns email and comment only, in stored membership order for protocols with client badges. Protocols outside that projection, such as Mixed/SOCKS, return available: false with empty items for every category, including all. Online without coverage also returns available: false. A measured empty page has available: true.\n\n' +
          'Traffic categories match the summary. For each case-insensitive membership email, the inbound’s own traffic row takes precedence over a linked sibling row, with the highest ID winning ties. Fresh global traffic applies to that row’s exact stored email.\n\n' +
          'Start on page 1 and send its revision with later pages. If the ordered matching identities change or the requested page is past the end, the response is marked stale and has no items. Restart from page 1 without a revision. Requests that omit the revision read the current page independently. Comments are read live.',
        params: [
          { name: 'id', in: 'path', type: 'integer', desc: 'Inbound ID.' },
          {
            name: 'category',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'all, active, disabled, depleted, expiring, or online.',
          },
          { name: 'page', in: 'query', type: 'integer', optional: true, defaultValue: 1 },
          {
            name: 'pageSize',
            in: 'query',
            type: 'integer',
            optional: true,
            defaultValue: 50,
            desc: 'Maximum 100.',
          },
          {
            name: 'revision',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Opaque revision from page 1 of the same inbound, category, and page size.',
          },
        ],
        responseSchema: 'InboundBadgePage',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/:id/mixedLinks',
        summary: 'List the proxy links of an owned Mixed inbound.',
        description:
          'Returns SOCKS5, SOCKS5h, HTTP, Telegram and host:port:username:password copies. Each endpoint is an address the inbound’s share links advertise: its enabled Hosts, or its own resolved address when it has none. Hosts that are all excluded from raw links leave no endpoint. Links carry one entry per usable account, numbered by its position in settings.accounts, or a single anonymous entry with account 0 for noauth. Credentials are percent-encoded on their own; plain is empty when the host or a credential contains a colon. Behind TLS only http is set, as an https:// link, and an endpoint behind REALITY has no links. The response holds the passwords and is sent with Cache-Control: no-store.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Inbound ID.' }],
        responseSchema: 'MixedProxyLinks',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/:id/peerExport',
        summary: 'Stream the source pages for a WireGuard or AmneziaWG peer export.',
        description:
          'Returns newline-delimited InboundInfoPage objects from one stored snapshot. Each contains at most 50 peers. Export consumers must check offsets and the total before publishing a completed download.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Inbound ID.' }],
        responses: {
          '200': {
            description: 'Ordered peer pages from one inbound snapshot.',
            content: { 'application/x-ndjson': { schema: { type: 'string' } } },
          },
          '400': { description: 'Invalid inbound or no tunnel peers available for export.' },
        },
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/add',
        summary:
          'Create a new inbound. Send the full inbound payload (protocol, port, settings, streamSettings, sniffing, remark, expiryTime, total, enable). settings, streamSettings, and sniffing may be sent as nested JSON objects (preferred) or as JSON-encoded strings (legacy). VLESS empty fallback arrays are normalized away; nonempty fallbacks cannot be combined with active server decryption.',
        body: inboundBody,
        errorResponse: '{\n  "success": false,\n  "msg": "Port 443 is already in use"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/del/:id',
        summary: 'Delete an inbound by ID. Also removes its associated client stats rows.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/bulkDel',
        summary:
          'Delete many inbounds in one call. Processes the list sequentially; failures are reported per id and the rest still proceed. Restarts xray at most once.',
        body: '{\n  "ids": [1, 2, 3]\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "deleted": 2,\n    "skipped": [\n      { "id": 3, "reason": "..." }\n    ]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/update/:id',
        summary:
          'Replace an inbound’s configuration. Body shape mirrors /add, but the inbound keeps its stored client list and enable flag: settings.clients and enable in the body are ignored. Manage clients through the /panel/api/clients endpoints and toggle the inbound with /setEnable. Set clearFallbacks=true to delete this inbound’s managed fallback rows atomically when the new configuration cannot host fallbacks (Security none, non-TCP transport, or active VLESS decryption). Raw settings.fallbacks are still validated; master-push requests ignore the flag.',
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' },
          {
            name: 'clearFallbacks',
            in: 'query',
            type: 'boolean',
            optional: true,
            desc: 'Explicit destructive opt-in. Deletes only this inbound’s managed fallback rows, in the same transaction as the update, when the target configuration cannot host fallbacks. Absent or false keeps legacy behavior; node-sync pushes ignore it.',
          },
        ],
        body: inboundBody,
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/checkTag',
        summary:
          'Advisory preview for the inbound editor: checks whether the proposed ID (tag) looks usable on this panel (up to 128 UTF-8 bytes) and counts local routing rules and loopback outbounds currently referencing the current inbound ID (does not check remote node tags or guarantee rewrites). Writes nothing and does not replace normal save validation.',
        body: '{\n  "inboundId": 1,\n  "newTag": "in-8443-tcp"\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "unchanged": false,\n    "valid": true,\n    "reason": "",\n    "routingRefs": 2,\n    "loopbackRefs": 1\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/setEnable/:id',
        summary:
          'Toggle only the enable flag without serialising the whole settings JSON. Recommended for UI switches on large inbounds.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        body: '{\n  "enable": false\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/:id/guardedRemark',
        summary: 'Reconcile the remark of an independent inbound during a pending node delete.',
        description:
          'Internal master-to-node operation. The receiver checks the expected tag, local ownership and stored client memberships before saving the remark. An ambiguous scope or matching pending client returns HTTP 200 with success:false and obj.deleteFenceBlocked:true. The operation leaves client attachments and the running core intact.',
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Inbound ID on the receiver.' },
          {
            name: 'X-3x-Master-Push',
            in: 'header',
            type: 'string',
            enum: ['1'],
            desc: 'Required on a master push.',
          },
          {
            name: 'tag',
            in: 'body (form)',
            type: 'string',
            desc: 'Expected receiver inbound tag.',
          },
          {
            name: 'remark',
            in: 'body (form)',
            type: 'string',
            desc: 'Desired remark. Omit or pass an empty string to clear it.',
            optional: true,
          },
          {
            name: 'deleteFenceEmail',
            in: 'body (form)',
            type: 'string[]',
            desc: 'Pending client emails on this receiver. Send one to 64 repeated form values.',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/:id/subSortIndex',
        summary:
          'Set only the subscription sort order. Reads the stored inbound, so a reorder cannot carry a stale client list over a concurrent edit.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        body: '{\n  "subSortIndex": 2\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/:id/resetTraffic',
        summary:
          'Zero out upload + download counters for a single inbound. Does not touch per-client counters.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/:id/delAllClients',
        summary:
          'Remove every client attached to a single inbound while keeping the inbound itself. Collects emails from settings.clients[] and feeds them into the optimized bulk-delete path (runtime user removal + traffic-row cleanup + SyncInbound). Destructive and cannot be undone.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        response: '{\n  "success": true,\n  "obj": {\n    "deleted": 12\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/resetAllTraffics',
        summary:
          'Reset upload + download counters on every inbound. Destructive — accounting history is lost.',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/import',
        summary:
          'Bulk-import an inbound from a JSON blob (e.g. one exported via the UI). The body uses form encoding with a single "data" field. VLESS fallback validation is identical to /add.',
        description:
          'An inbound of a node is made on the node here that has the same server (originNodeGuid), whatever its id is on the exporting panel, or on this panel when there is none.',
        params: [
          {
            name: 'data',
            in: 'body (form)',
            type: 'string',
            desc: 'JSON-encoded inbound payload.',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/pushClientTraffics',
        summary:
          "Receive a master panel's aggregated per-client usage, keyed by the master's GUID. Stored in a side table used only for the UI display overlay and local quota enforcement — never folded into the local counters that masters poll, so delta accounting stays intact. Called panel-to-panel by the node traffic sync job.",
        params: [
          {
            name: 'masterGuid',
            in: 'body (json)',
            type: 'string',
            desc: 'Stable GUID of the pushing master panel.',
          },
          {
            name: 'traffics',
            in: 'body (json)',
            type: 'object[]',
            desc: 'Client traffic rows; only email/up/down are read, and resetCount with judgesByEpoch.',
          },
          {
            name: 'judgesByEpoch',
            in: 'body (json)',
            type: 'boolean',
            desc: 'The master tells a renewal the node made itself by counterEpoch. Only then does the node take over a higher resetCount of a prepaid plan.',
          },
        ],
        body: '{\n  "masterGuid": "9f6c2d-…",\n  "traffics": [\n    { "email": "alice", "up": 1048576, "down": 2097152, "resetCount": 2 }\n  ],\n  "judgesByEpoch": true\n}',
        response: '{\n  "success": true\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/inbounds/:id/fallbacks',
        summary:
          "List the fallback rules attached to a master VLESS/Trojan TCP-TLS inbound. Each rule links one child inbound (the dest) to optional SNI/ALPN/path/dest/xver match criteria. When dest is empty the child inbound's listen+port is used.",
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Master inbound ID.' }],
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "id": 1,\n      "masterId": 10,\n      "childId": 11,\n      "name": "",\n      "alpn": "",\n      "path": "/vlws",\n      "dest": "",\n      "xver": 2,\n      "sortOrder": 0\n    }\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/inbounds/:id/fallbacks',
        summary:
          'Replace the entire fallback list for a master inbound. Body is JSON. Nonempty lists require TCP with TLS/REALITY and no active VLESS server decryption. An empty list can remove rules even from an incompatible inbound. Triggers an Xray restart.',
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Master inbound ID.' },
          {
            name: 'fallbacks',
            in: 'body (json)',
            type: 'object[]',
            desc: 'Array of {childId, name, alpn, path, dest, xver, sortOrder} entries. Leave dest empty to auto-resolve from the child inbound\'s listen+port, which needs a child on the same server; set it (e.g. "8443", "127.0.0.1:8443", "/dev/shm/x.sock") to override.',
          },
        ],
        body: '{\n  "fallbacks": [\n    { "childId": 11, "path": "/vlws", "xver": 2 },\n    { "childId": 12, "alpn": "h2", "dest": "8443" }\n  ]\n}',
        response: '{\n  "success": true,\n  "msg": "Inbound updated"\n}',
      },
    ],
  },

  {
    id: 'server',
    title: 'Server',
    description:
      'System status, log retrieval, certificate generators, Xray binary management, and backup/restore. All under /panel/api/server.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/openapi.json',
        summary:
          'Serve this API description as an OpenAPI 3 document — the same file that powers the API Docs page. Requires a session or Bearer token like the rest of /panel/api. Useful for generating clients or importing into API tooling.',
      },
      {
        method: 'GET',
        path: '/panel/api/server/status',
        summary:
          'Real-time machine snapshot: CPU, memory, swap, disk, network IO, load averages, open connections, Xray state. Cached and refreshed every 2 seconds in the background.',
        responseSchema: 'Status',
      },
      {
        method: 'GET',
        path: '/panel/api/server/fail2banStatus',
        summary:
          'Reports whether per-client IP limits can be enforced on this host. The panel uses it to gate the "IP Limit" field, since enforcement depends on Fail2ban being installed.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "enabled": true,\n    "installed": true,\n    "usable": true,\n    "windows": false\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/networkInterfaces',
        summary:
          'List network interface names and resolve the primary default-route interface in this panel network namespace. Requires an admin session or admin API token. No addresses or hardware identifiers are returned.',
        responseSchema: 'NetworkInterfacesResponse',
      },
      {
        method: 'GET',
        path: '/panel/api/server/cpuHistory/:bucket',
        summary:
          'Legacy: aggregated CPU history. Use /history/cpu/:bucket instead — same data with a uniform {t, v} shape.',
        params: [
          {
            name: 'bucket',
            in: 'path',
            type: 'number',
            desc: 'Bucket size in seconds. Allowed: 2, 5, 30, 60, 180, 360, 720, 1440, 2880, 10080.',
          },
        ],
      },
      {
        method: 'GET',
        path: '/panel/api/server/history/:metric/:bucket',
        summary:
          'Aggregated time-series for one system metric. Returns up to 60 {t, v} samples; supported bucket sizes cover windows from 2 minutes up to 7 days.',
        params: [
          {
            name: 'metric',
            in: 'path',
            type: 'string',
            desc: 'cpu | mem | swap | netUp | netDown | pktUp | pktDown | diskRead | diskWrite | diskUsage | tcpCount | udpCount | online | load1 | load5 | load15.',
          },
          {
            name: 'bucket',
            in: 'path',
            type: 'number',
            desc: 'Bucket size in seconds. Allowed: 2, 5, 30, 60, 180, 360, 720, 1440, 2880, 10080.',
          },
        ],
        response:
          '{\n  "success": true,\n  "obj": [\n    { "t": 1700000000, "v": 12.5 },\n    { "t": 1700000002, "v": 13.1 }\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/overviewHistory/:bucket',
        summary:
          'Aggregated history for all overview charts in one response: up to 60 {t, v} samples for each of cpu, mem, swap, diskUsage, netUp, netDown, tcpCount and udpCount.',
        params: [
          {
            name: 'bucket',
            in: 'path',
            type: 'number',
            desc: 'Bucket size in seconds. Allowed: 2, 5, 30, 60, 180, 360, 720, 1440, 2880, 10080.',
          },
        ],
      },
      {
        method: 'GET',
        path: '/panel/api/server/xrayMetricsState',
        summary:
          'Xray runtime metrics state — whether the xray config has a `metrics` block, which expvar keys are flowing, and the current snapshot values for each. Returns an empty state when metrics are not configured.',
      },
      {
        method: 'GET',
        path: '/panel/api/server/xrayMetricsHistory/:metric/:bucket',
        summary:
          'Aggregated history for one Xray runtime metric. Returns up to 60 {t, v} samples for bucket windows up to 7 days.',
        params: [
          {
            name: 'metric',
            in: 'path',
            type: 'string',
            desc: 'xrAlloc | xrSys | xrHeapObjects | xrNumGC | xrPauseNs.',
          },
          {
            name: 'bucket',
            in: 'path',
            type: 'number',
            desc: 'Bucket size in seconds. Allowed: 2, 5, 30, 60, 180, 360, 720, 1440, 2880, 10080.',
          },
        ],
      },
      {
        method: 'GET',
        path: '/panel/api/server/xrayObservatory',
        summary:
          'Latest snapshot from the Xray observatory — per-outbound latency, health status, and last-probe time. Only populated when the Xray config has an observatory configured.',
      },
      {
        method: 'GET',
        path: '/panel/api/server/xrayObservatoryHistory/:tag/:bucket',
        summary:
          'Time-series of observatory probe results for one outbound tag. Same {t, v} shape as the other history endpoints.',
        params: [
          {
            name: 'tag',
            in: 'path',
            type: 'string',
            desc: 'Outbound tag from the observatory config.',
          },
          {
            name: 'bucket',
            in: 'path',
            type: 'number',
            desc: 'Bucket size in seconds. Allowed: 2, 5, 30, 60, 180, 360, 720, 1440, 2880, 10080.',
          },
        ],
      },
      {
        method: 'GET',
        path: '/panel/api/server/getXrayVersion',
        summary: 'List Xray binary versions available for install on this host.',
        response: '{\n  "success": true,\n  "obj": ["v25.10.31", "v25.9.15", "v25.8.1"]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getPanelUpdateInfo',
        summary:
          'Check whether a newer 3x-ui release is available on GitHub. Optional query parameter channel ("stable" or "dev") requests release metadata for that specific track without changing this panel’s own setting.',
        params: [
          {
            name: 'channel',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Optional channel selector: "stable" or "dev". Omit to use this panel’s configured channel.',
          },
        ],
      },
      {
        method: 'GET',
        path: '/panel/api/server/getUpdateStatus',
        summary:
          'Report the outcome of the most recently launched panel self-update (see POST updatePanel). Compare the returned runId against the one updatePanel returned to tell this run apart from a stale result.',
        responseSchema: 'PanelUpdateStatus',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getConfigJson',
        summary: 'Return the assembled Xray config that\u2019s currently running on this host.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "log": { "loglevel": "warning" },\n    "inbounds": [...],\n    "outbounds": [...],\n    "routing": { "rules": [...] }\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getDb',
        summary:
          'Stream a full database backup as an attachment: the SQLite .db file on SQLite panels, or a pg_dump custom-format archive (.dump) on PostgreSQL panels. Use as a manual backup.',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getMigration',
        summary:
          'Stream a cross-engine migration file as an attachment: a .dump (SQL text) on SQLite, or a .db SQLite database built from the live data on PostgreSQL.',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getNewUUID',
        summary: 'Generate a fresh UUID v4. Convenience helper for client IDs.',
        responseSchema: 'NewUUIDResponse',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getWebCertFiles',
        summary:
          'Return this panel\'s own web TLS certificate and key file paths. The central panel calls it on a node (via the node API token) so "Set Cert from Panel" fills a node-assigned inbound with paths that exist on the node.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "webCertFile": "/root/cert/example.com/fullchain.pem",\n    "webKeyFile": "/root/cert/example.com/privkey.pem"\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/descendants',
        summary:
          'Read-only summaries (guid, parentGuid, name, address, status, versions) of the nodes this panel manages. A parent panel calls it on a node (via the node API token) to surface transitive sub-nodes in a chained topology. Counts are computed by the parent, not returned here.',
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "guid": "c3d4-...",\n      "parentGuid": "a1b2-...",\n      "name": "Node3",\n      "address": "10.0.0.3",\n      "status": "online"\n    }\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getNewX25519Cert',
        summary: 'Generate a new X25519 keypair for Reality.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "privateKey": "uN9qLfV3zH8w...",\n    "publicKey": "5v8xPqR2sM7k..."\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getNewmldsa65',
        summary: 'Generate a new ML-DSA-65 keypair. Returns {seed, verify}.',
        responseSchema: 'MLDSA65Response',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getNewmlkem768',
        summary: 'Generate a new ML-KEM-768 keypair. Returns {seed, client}.',
        responseSchema: 'MLKEM768Response',
      },
      {
        method: 'GET',
        path: '/panel/api/server/getNewVlessEnc',
        summary:
          'Generate VLESS encryption auth options. Returns an auths array each with id, label, encryption, and decryption fields.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "auths": [\n      { "id": 0, "label": "Auth #0", "encryption": "aes-256-gcm", "decryption": "" }\n    ]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/stopXrayService',
        summary: 'Stop the Xray binary. All proxies go offline immediately.',
        errorResponse: '{\n  "success": false,\n  "msg": "Xray is not running"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/restartXrayService',
        summary:
          'Reload Xray with the current config. Typically required after structural inbound or routing changes.',
        errorResponse: '{\n  "success": false,\n  "msg": "Xray config is invalid: ..."\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/dropDepletedSessions',
        summary: 'Verify session cutoff for depleted clients on the enrolled receiver.',
        description:
          'Available to panel sessions and admin, node-admin and node-sync tokens. The receiver GUID and every email are required. A success acknowledges cutoff for the requested inactive clients. If credentials are still active, retry after reconciliation. Older receivers do not provide this endpoint.',
        requestSchema: {
          type: 'object',
          required: ['guid', 'emails'],
          properties: {
            guid: { type: 'string', minLength: 1 },
            emails: { type: 'array', minItems: 1, items: { type: 'string', minLength: 1 } },
          },
        },
        body: JSON.stringify({ guid: 'receiver-panel-guid', emails: ['depleted@example.test'] }),
      },
      {
        method: 'POST',
        path: '/panel/api/server/installXray/:version',
        summary:
          'Download and install the specified Xray version. Pass "latest" for the newest release.',
        params: [
          {
            name: 'version',
            in: 'path',
            type: 'string',
            desc: 'Xray tag (e.g. v25.10.31) or "latest".',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/server/updatePanel',
        summary:
          'Self-update the panel to the latest version. The server restarts on success. Bearer-token callers need admin or node-admin scope.',
        params: [
          {
            name: 'dev',
            in: 'body (form)',
            type: 'boolean',
            desc: "Override this run's channel. Omit to use the panel's configured channel.",
            optional: true,
          },
        ],
        response: '{\n  "success": true,\n  "obj": {\n    "runId": "1735689600123456789"\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/setUpdateChannel',
        summary:
          'Toggle the panel update channel between stable and the rolling per-commit dev release. Only effective on dev builds.',
        params: [
          {
            name: 'dev',
            in: 'body (form)',
            type: 'boolean',
            desc: 'true = dev channel, false = stable.',
          },
        ],
        body: 'dev=true',
      },
      {
        method: 'POST',
        path: '/panel/api/server/updateGeofile',
        summary:
          'Refresh the default GeoIP / GeoSite data files. Use the /:fileName variant to update one file.',
      },
      {
        method: 'POST',
        path: '/panel/api/server/updateGeofile/:fileName',
        summary: 'Refresh a single Geo file by filename (e.g. geoip.dat, geosite.dat).',
        params: [
          {
            name: 'fileName',
            in: 'path',
            type: 'string',
            desc: 'Filename of the data file to refresh.',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/server/logs/:count',
        summary: 'Return the last N lines of the panel\u2019s own log.',
        params: [
          { name: 'count', in: 'path', type: 'number', desc: 'Number of trailing log lines.' },
          {
            name: 'level',
            in: 'body (form)',
            type: 'string',
            desc: 'Minimum log level filter.',
            optional: true,
          },
          {
            name: 'syslog',
            in: 'body (form)',
            type: 'boolean',
            desc: 'Read system logs instead of the panel log.',
            optional: true,
          },
        ],
        body: 'level=info&syslog=false',
        responseObjectSchema: { type: 'array', nullable: true, items: { type: 'string' } },
        response:
          '{\n  "success": true,\n  "obj": [\n    "2025/01/01 12:00:00 [INFO] Server started",\n    "2025/01/01 12:00:01 [INFO] Xray is running"\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/xraylogs/:count',
        summary: 'Return the last N lines of the Xray process log.',
        params: [
          { name: 'count', in: 'path', type: 'number', desc: 'Number of trailing log lines.' },
          {
            name: 'filter',
            in: 'body (form)',
            type: 'string',
            desc: 'Keyword filter — only lines containing this string.',
            optional: true,
          },
          {
            name: 'showDirect',
            in: 'body (form)',
            type: 'string',
            desc: '"true" to include direct (freedom) traffic lines.',
            optional: true,
          },
          {
            name: 'showBlocked',
            in: 'body (form)',
            type: 'string',
            desc: '"true" to include blocked (blackhole) traffic lines.',
            optional: true,
          },
          {
            name: 'showProxy',
            in: 'body (form)',
            type: 'string',
            desc: '"true" to include proxy traffic lines.',
            optional: true,
          },
        ],
        body: 'filter=error&showDirect=false&showBlocked=true&showProxy=true',
        responseSchema: 'LogEntry',
        responseSchemaArray: true,
        responseSchemaArrayNullable: true,
      },
      {
        method: 'POST',
        path: '/panel/api/server/amneziawglogs/:count',
        summary:
          'Return live AmneziaWG peer activity (handshake, endpoint, transfer) plus the panel’s own AmneziaWG event lines.',
        params: [
          {
            name: 'count',
            in: 'path',
            type: 'number',
            desc: 'Maximum peer rows and event lines to return.',
          },
          {
            name: 'filter',
            in: 'body (form)',
            type: 'string',
            desc: 'Keyword filter — only rows/lines containing this string.',
            optional: true,
          },
        ],
        body: 'filter=awg1',
        responseSchema: 'AmneziaWGLogs',
      },
      {
        method: 'POST',
        path: '/panel/api/server/importDB',
        summary:
          'Restore the panel DB from an uploaded backup (multipart form, field name "db"). SQLite panels accept a SQLite database (.db) or a SQLite migration dump (.dump); PostgreSQL panels accept a pg_dump archive (.dump), a SQLite database (.db), or a SQLite migration dump. The panel restarts after restore. Destructive.',
        params: [
          {
            name: 'db',
            in: 'body (multipart)',
            type: 'file',
            desc: 'Database backup or migration file to upload.',
          },
          {
            name: 'keepHostSettings',
            in: 'body (multipart)',
            type: 'boolean',
            desc: "Keep this machine's addresses, certificates, node identity, and network traffic interface selection. Default true.",
            optional: true,
            defaultValue: true,
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/server/getNewEchCert',
        summary:
          'Generate a new ECH (Encrypted Client Hello) keypair and config list for the given SNI.',
        params: [
          {
            name: 'sni',
            in: 'body (form)',
            type: 'string',
            desc: 'Server Name Indication to generate the ECH config for.',
          },
        ],
        body: 'sni=example.com',
        response:
          '{\n  "success": true,\n  "obj": {\n    "echKeySet": "...",\n    "echServerKeys": [...],\n    "echConfigList": "..."\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/getCertHash',
        summary:
          'Compute the hex SHA-256 of a certificate (DER) for pinning (pinnedPeerCertSha256). Provide either a server file path or inline PEM/DER content.',
        bodyRequiredOneOf: ['certFile', 'certContent'],
        params: [
          {
            name: 'certFile',
            in: 'body (form)',
            type: 'string',
            desc: 'Path to a certificate file on the server. Takes precedence over certContent.',
            optional: true,
            pattern: '.*\\S.*',
          },
          {
            name: 'certContent',
            in: 'body (form)',
            type: 'string',
            desc: 'Inline PEM (or DER) certificate content, used when certFile is empty.',
            optional: true,
            pattern: '.*\\S.*',
          },
        ],
        body: 'certFile=/root/cert.crt',
        response: '{\n  "success": true,\n  "obj": [\n    "e8e2d3..."\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/getRemoteCertHash',
        summary:
          'Run `xray tls ping` against a remote server and return its live leaf-certificate SHA-256 hash(es) for pinning (pinnedPeerCertSha256).',
        params: [
          {
            name: 'server',
            in: 'body (form)',
            type: 'string',
            desc: 'Remote server to dial as host or host:port (default port 443), e.g. cloudflare-dns.com.',
          },
          {
            name: 'sni',
            in: 'body (form)',
            type: 'string',
            optional: true,
            desc: 'SNI the handshake sends (an outbound serverName), so a server that picks its certificate by SNI returns the one clients will pin. Defaults to the server host.',
          },
          {
            name: 'allowPrivate',
            in: 'body (form)',
            type: 'boolean',
            optional: true,
            desc: 'Ping a private/internal/loopback server (LAN, Docker service name). Default false (SSRF guard blocks it and the error response sets obj.privateTarget=true).',
          },
        ],
        body: 'server=cloudflare-dns.com',
        response: '{\n  "success": true,\n  "obj": [\n    "e8e2d3..."\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/server/scanRealityTarget',
        summary:
          'Run a live TLS 1.3 probe against a candidate REALITY target and return a feasibility verdict (TLS 1.3 + h2 + X25519 + trusted certificate) plus the certificate SAN DNS names. A target on a private/loopback address is reported with privateTarget=true and probed only when allowPrivate is set.',
        params: [
          {
            name: 'target',
            in: 'body (form)',
            type: 'string',
            desc: 'Candidate target as host or host:port (default port 443), e.g. www.cloudflare.com:443.',
          },
          {
            name: 'sni',
            in: 'body (form)',
            type: 'string',
            optional: true,
            desc: 'SNI the handshake sends and the certificate is verified against (the inbound serverNames). Defaults to the target host, which a fronting proxy answers with its default certificate.',
          },
          {
            name: 'xver',
            in: 'body (form)',
            type: 'number',
            optional: true,
            desc: 'PROXY protocol version the target expects (matches the inbound xver). 0 = none.',
          },
          {
            name: 'allowPrivate',
            in: 'body (form)',
            type: 'boolean',
            optional: true,
            desc: 'Probe a private/internal/loopback target (LAN, Docker service name). Default false (SSRF guard blocks it and the response sets privateTarget=true).',
          },
        ],
        body: 'target=www.cloudflare.com:443',
        responseSchema: 'RealityScanResult',
      },
      {
        method: 'POST',
        path: '/panel/api/server/scanRealityTargets',
        summary:
          'Probe/discover REALITY targets and return each verdict ranked by feasibility then latency. Each comma-separated token may be a domain (validated with SNI), a bare IP, or a CIDR range (discovered without SNI by reading the certificate domain). When empty, the realityScanCandidates setting is probed (the built-in seed list if that setting is empty).',
        params: [
          {
            name: 'targets',
            in: 'body (form)',
            type: 'string',
            optional: true,
            desc: 'Optional comma-separated tokens: domain[:port], IP[:port], or CIDR (e.g. 104.16.0.0/24). When omitted, the realityScanCandidates setting is probed (the built-in seed list if that setting is empty).',
          },
        ],
        body: 'targets=104.16.0.0/24,www.apple.com:443',
        responseSchema: 'RealityScanResult',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/server/clientIps',
        summary:
          'Fetch the fully aggregated inbound_client_ips database table. Used by nodes to sync recently active IPs across the cluster.',
        responseSchema: 'InboundClientIps',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/server/clientIps',
        summary:
          'Submit a list of recently active IP timestamps. The panel merges them with the existing database to maintain a unified global IP-limit view.',
        requestSchema: {
          type: 'array',
          items: {
            type: 'object',
            properties: {
              clientEmail: { type: 'string' },
              ips: {
                type: 'array',
                nullable: true,
                items: {
                  type: 'object',
                  properties: { ip: { type: 'string' }, timestamp: { type: 'integer' } },
                  required: ['ip', 'timestamp'],
                },
              },
            },
            required: ['clientEmail', 'ips'],
          },
        },
      },
    ],
  },

  {
    id: 'clients',
    title: 'Clients',
    description:
      'Manage clients as first-class entities that can be attached to one or more inbounds. A single client row drives the settings.clients entry in every inbound it belongs to. Endpoints live under /panel/api/clients.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/clients/list',
        summary:
          'List every client with its attached inbound IDs and traffic record. The reverse field, if set, is returned as a nested JSON object (legacy JSON-encoded-string form is still accepted on write).',
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "id": 1,\n      "email": "alice@example.com",\n      "subId": "abcd1234",\n      "uuid": "...",\n      "totalGB": 53687091200,\n      "expiryTime": 1735689600000,\n      "enable": true,\n      "reverse": null,\n      "inboundIds": [3, 5],\n      "traffic": { "up": 1024, "down": 4096, "enable": true }\n    }\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/attachCandidates',
        summary:
          'List up to 100 clients for the inbound attachment picker. Counts distinguish filtered rows and all eligible clients. A freeze request returns only the eligible count, maximum ID and a scope token covering the eligible IDs that match the given search and group for the chosen source and targets.',
        params: [
          {
            name: 'sourceId',
            in: 'query',
            type: 'number',
            desc: 'Restrict candidates to clients on this inbound.',
            optional: true,
          },
          {
            name: 'inboundIds',
            in: 'query',
            type: 'string',
            desc: 'Comma-separated target IDs. Required for freeze and if no source ID is specified.',
            optional: true,
          },
          {
            name: 'page',
            in: 'query',
            type: 'number',
            desc: '1-indexed page, defaults to 1.',
            optional: true,
          },
          {
            name: 'search',
            in: 'query',
            type: 'string',
            desc: 'Match email or comment, and also group when there is no source.',
            optional: true,
          },
          {
            name: 'group',
            in: 'query',
            type: 'string',
            desc: 'Filter by exact group when there is no source.',
            optional: true,
          },
          {
            name: 'freeze',
            in: 'query',
            type: 'boolean',
            desc: 'Freeze the eligible IDs matching search and group, independently of page.',
            optional: true,
          },
          {
            name: 'scopeSearch',
            in: 'query',
            type: 'string',
            desc: 'Search a frozen selection was taken under; rows outside it report inScope false.',
            optional: true,
          },
          {
            name: 'scopeGroup',
            in: 'query',
            type: 'string',
            desc: 'Group a frozen selection was taken under; rows outside it report inScope false.',
            optional: true,
          },
        ],
        responseSchema: 'AttachCandidatePage',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/userSuggestions',
        summary: 'Return up to 50 client emails for the routing rule user picker.',
        params: [
          {
            name: 'search',
            in: 'query',
            type: 'string',
            desc: 'Optional case-insensitive substring. Percent and underscore are literal.',
            optional: true,
          },
        ],
        responseSchema: 'ClientEmailSuggestions',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/list/paged',
        summary:
          'Filter, sort, and paginate clients on the server. Each item is a slim row (no uuid/password/auth/flow/security/reverse/tgId) so the clients page can ship 25-ish rows in a few KB instead of the full table. The response also includes a summary computed across the full DB row set so dashboard counters stay stable as the user paginates or filters: the *Count fields are exact, while the email arrays beside them stop at 200 entries so the payload does not grow with the panel. Page size capped at 200; fetch /get/:email to obtain the full per-client payload for an edit/info modal. As in /list, `id` is the row number of the client, not its UUID. The routes that write a client ignore a numeric `id`, so an edited row can be sent back to POST /panel/api/clients/update/:email.',
        params: [
          {
            name: 'page',
            in: 'query',
            type: 'number',
            desc: '1-indexed page number. Defaults to 1.',
            optional: true,
            defaultValue: 1,
          },
          {
            name: 'pageSize',
            in: 'query',
            type: 'number',
            desc: 'Rows per page. Defaults to 25, capped at 200.',
            optional: true,
            defaultValue: 25,
          },
          {
            name: 'search',
            in: 'query',
            type: 'string',
            desc: 'Case-insensitive substring match on email, subId, comment, UUID, password, auth or Telegram ID.',
            optional: true,
          },
          {
            name: 'filter',
            in: 'query',
            type: 'string',
            desc: 'CSV status buckets: online, active, deactive, depleted or expiring. Values are ORed.',
            optional: true,
          },
          {
            name: 'protocol',
            in: 'query',
            type: 'string',
            desc: 'CSV inbound protocols: vmess, vless, trojan, shadowsocks, wireguard, hysteria, http, mixed, tunnel, tun, mtproto or amneziawg. Values are ORed.',
            optional: true,
          },
          {
            name: 'inbound',
            in: 'query',
            type: 'string',
            desc: 'CSV positive inbound IDs. Values are ORed; invalid or non-positive IDs are ignored.',
            optional: true,
          },
          {
            name: 'sort',
            in: 'query',
            type: 'string',
            desc: 'Sort key. An omitted or unknown value falls back to client ID ascending.',
            optional: true,
            enum: [
              'enable',
              'email',
              'inboundIds',
              'traffic',
              'remaining',
              'expiryTime',
              'createdAt',
              'updatedAt',
              'lastOnline',
            ],
          },
          {
            name: 'order',
            in: 'query',
            type: 'string',
            desc: 'Sort direction. Only descend selects descending order; otherwise ascending.',
            optional: true,
            enum: ['ascend', 'descend'],
          },
          {
            name: 'expiryFrom',
            in: 'query',
            type: 'number',
            desc: 'Inclusive minimum expiry time in Unix milliseconds. Zero or negative means unset.',
            optional: true,
          },
          {
            name: 'expiryTo',
            in: 'query',
            type: 'number',
            desc: 'Inclusive maximum expiry time in Unix milliseconds. Zero or negative means unbounded.',
            optional: true,
          },
          {
            name: 'usageFrom',
            in: 'query',
            type: 'number',
            desc: 'Inclusive minimum combined upload and download usage in bytes. Zero means unset.',
            optional: true,
          },
          {
            name: 'usageTo',
            in: 'query',
            type: 'number',
            desc: 'Inclusive maximum combined upload and download usage in bytes. Zero means unbounded.',
            optional: true,
          },
          {
            name: 'autoRenew',
            in: 'query',
            type: 'string',
            desc: 'on selects clients with an interval or calendar-day reset; off selects clients without either.',
            optional: true,
            enum: ['on', 'off'],
          },
          {
            name: 'hasTgId',
            in: 'query',
            type: 'string',
            desc: 'yes selects clients with a non-zero Telegram ID; no selects clients without one.',
            optional: true,
            enum: ['yes', 'no'],
          },
          {
            name: 'hasComment',
            in: 'query',
            type: 'string',
            desc: 'yes selects clients with a non-blank comment; no selects clients without one.',
            optional: true,
            enum: ['yes', 'no'],
          },
          {
            name: 'group',
            in: 'query',
            type: 'string',
            desc: 'CSV group names, matched case-insensitively after trimming. Values are ORed. Put a name that has a comma in double quotes.',
            optional: true,
          },
        ],
        responseSchema: 'ClientPageResponse',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/get/:email',
        summary:
          'Fetch one client by email, including the inbound IDs and external config IDs it is attached to.',
        description:
          "tunnelEndpoints lists, per WireGuard, AmneziaWG or TUIC inbound ID, the hosts the client's configs use, after its own and its group's host rules. An empty list means no host is open to the client there; an inbound without hosts has no entry. tunnelPeers holds, per such inbound ID, the keys, preshared key and keepalive of its own WireGuard or AmneziaWG peer, or its own TUIC password; the client record mirrors only one of them.",
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email (unique identifier).' },
        ],
        response:
          '{\n  "success": true,\n  "obj": {\n    "client": { "id": 1, "email": "alice@example.com", ... },\n    "inboundIds": [3, 5],\n    "externalLinks": [\n      { "id": 11, "kind": "link", "value": "vless://...", "remark": "DE", "enable": true, "expiryTime": 0 },\n      { "id": 12, "kind": "subscription", "value": "https://provider.example/sub/abc", "remark": "Provider", "enable": false, "expiryTime": 1767225600000, "namePrefix": "[zjh] ", "lastFetchAt": 1767220000000, "lastFetchError": "" }\n    ],\n    "tunnelPeers": { "5": { "privateKey": "...", "publicKey": "...", "keepAlive": 25 } },\n    "tunnelEndpoints": { "5": [{ "dest": "cdn.example.com", "port": 51820, "remark": "CDN" }] }\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/get',
        summary:
          'Fetch one client by email, including the inbound IDs and external config IDs it is attached to.',
        description:
          'Query-parameter alias for the path endpoint. Use email=. or email=.. to manage legacy reserved names without URL dot-segment normalization.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email (unique identifier).' },
          {
            name: 'deleteBinding',
            in: 'query',
            type: 'string',
            desc: 'Internal node push. Resolve the record ID for the expected client identity.',
            optional: true,
          },
        ],
        response:
          '{\n  "success": true,\n  "obj": {\n    "client": { "id": 1, "email": "alice@example.com", ... },\n    "inboundIds": [3, 5],\n    "externalLinks": [\n      { "id": 11, "kind": "link", "value": "vless://...", "remark": "DE", "enable": true, "expiryTime": 0 },\n      { "id": 12, "kind": "subscription", "value": "https://provider.example/sub/abc", "remark": "Provider", "enable": false, "expiryTime": 1767225600000, "namePrefix": "[zjh] ", "lastFetchAt": 1767220000000, "lastFetchError": "" }\n    ],\n    "tunnelPeers": { "5": { "privateKey": "...", "publicKey": "...", "keepAlive": 25 } },\n    "tunnelEndpoints": { "5": [{ "dest": "cdn.example.com", "port": 51820, "remark": "CDN" }] }\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/get/subId/:subId',
        summary: 'Fetch clients by subscription ID.',
        description:
          'Matches the exact subscription ID and orders results by client ID. Returns an array of the same payloads as GET /clients/get/:email, without tunnelEndpoints, since multiple clients can share a subscription ID. Includes disabled, expired and unattached clients. An unknown ID returns HTTP 200 with success:false, obj:null and a record-not-found message, matching the email lookup. Requires an admin token or a panel login session.',
        params: [
          {
            name: 'subId',
            in: 'path',
            type: 'string',
            desc: 'Exact subscription ID (URL-encoded).',
          },
        ],
        responseObjectSchema: {
          type: 'array',
          nullable: true,
          items: {
            type: 'object',
            properties: {
              client: { $ref: '#/components/schemas/ClientRecord' },
              inboundIds: { type: 'array', items: { type: 'integer' } },
              externalLinks: { type: 'array', items: { type: 'object' } },
              usedTraffic: { type: 'integer', format: 'int64' },
              tunnelAllowedIPs: { type: 'object', additionalProperties: { type: 'string' } },
              tunnelPeers: {
                type: 'object',
                additionalProperties: {
                  type: 'object',
                  properties: {
                    privateKey: { type: 'string' },
                    publicKey: { type: 'string' },
                    preSharedKey: { type: 'string' },
                    keepAlive: { oneOf: [{ type: 'integer' }, { type: 'string' }] },
                    password: { type: 'string' },
                  },
                },
              },
            },
          },
        },
      },
      {
        method: 'GET',
        path: '/panel/api/clients/get/tgId/:tgId',
        summary:
          'Fetch clients by Telegram user ID. Returns an array since multiple clients can share the same Telegram ID.',
        params: [
          { name: 'tgId', in: 'path', type: 'integer', desc: 'Telegram user ID (numeric).' },
        ],
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "client": { "id": 1, "email": "alice@example.com", ... },\n      "inboundIds": [3, 5],\n      "externalLinks": [],\n      "usedTraffic": 1048576\n    }\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/subLinks/lookup',
        summary: 'Look up current subscription identities for selected client emails.',
        description:
          'Accepts up to 1,000 emails in a 1 MiB JSON body. Returns only id, email and subId for matching clients. Missing emails are omitted and repeated emails return a single row. Match each row against the original client ID before using its subscription ID.',
        requestSchema: {
          type: 'object',
          required: ['emails'],
          properties: {
            emails: { type: 'array', minItems: 1, maxItems: 1000, items: { type: 'string' } },
          },
        },
        body: JSON.stringify({ emails: ['alice@example.com', 'bob@example.com'] }, null, 2),
        responseSchema: 'ClientSubLinkIdentity',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/add',
        summary:
          'Create a new client and attach it to one or more inbounds in a single call. Body is JSON. Per-protocol secrets are generated server-side when omitted, so callers can send only the universal fields.',
        description:
          'Client email must not be exactly `.` or `..`. Existing reserved-name clients can be read, renamed to a valid name, or deleted using the query-parameter /get, /update and /del aliases. Fields the server fills in when they are omitted — a valid value sent by the caller is never overwritten. Re-adding an email that already exists, with its stored `subId`, is a re-add of the same client: the stored `id`, `password`, `auth` and `secret` are reused instead of minting new ones, and every other field that the body omits keeps its stored value. A limit or other shared field that the body does send (`enable`, `totalGB`, `expiryTime`, `limitIp`, `comment`, the renewal fields, …) is saved on the inbounds the client is already on first, as POST /panel/api/clients/update/{email} does, and then used for the new ones, so the client stays the same on all of them. When that first save fails, the client is not added to any further inbound.\n\n- **VLESS / VMess** — `id`, a fresh UUID\n- **Trojan** — `password`\n- **Shadowsocks** — `password`. On a `2022-blake3-*` inbound a supplied password that does not base64-decode to the key length of the cipher (16 or 32 bytes) is replaced by a generated key and the call still succeeds, so read the client back if you did not let the server pick. Legacy ciphers keep any non-empty password\n- **Hysteria** — `auth`\n- **mtproto** — `secret`, a FakeTLS secret derived from the fronting domain of the inbound, or from `www.cloudflare.com` when it has none\n- **WireGuard** — `privateKey` and `publicKey` when both are blank, or `publicKey` alone when only a `privateKey` was sent, plus `allowedIPs`: one free `/32` taken from the /24 the existing peers of that inbound already sit in, or from `10.0.0.0/24` when it has none\n\nAccepted on the same body but never generated: `preSharedKey` and `keepAlive` (WireGuard), `adTag` (mtproto).\n\nWireGuard is the only one of these that can fail. Allocation widens the search to the containing /16 before giving up with `inbound <id>: wireguard: no free address available in <scope>`, and an `allowedIPs` supplied by the caller is validated instead of allocated: `inbound <id>: wireguard: allowedIPs entry <entry> overlaps <address> used by another client` when its range overlaps an address or prefix a different client of that same inbound holds, or `... used by a client on <inbound>` when the holder sits on another WireGuard or AmneziaWG inbound. Ranges are compared, not strings, so `10.0.0.9/24` collides with `10.0.0.5/32`; a `/0` entry collides with every address of its family another client holds, and only a `0.0.0.0/0` or `::/0` default route that is already stored (legacy peers) keeps nobody out. Allocation likewise skips every address inside a prefix another client holds. The same validation runs on POST /panel/api/clients/{email}/attach, where a client that already carries an address brings it along.\n\nAn `inboundIds` entry that names no existing inbound rejects the whole call before anything is written. Past that, the inbounds are applied concurrently and independently: one that fails no longer stops the others, so a `success:false` response can still have created the client on the rest. Every error names the inbound it came from (`inbound 7: <message>`), and several failures are reported together, one per line. `limitHwid` is applied only when every inbound succeeded, so re-run the call after fixing the failure.' +
          clientNodeApplyDescription,
        params: [
          {
            name: 'client',
            in: 'body (json)',
            type: 'object',
            desc: 'Client fields: email, subId, id (uuid), password, auth, flow, totalGB, expiryTime, limitIp, limitHwid, tgId (numeric Telegram user ID, 0 = none), comment, enable. Protocol-specific: secret and adTag (mtproto), privateKey, publicKey, preSharedKey, allowedIPs and keepAlive (WireGuard).',
          },
          {
            name: 'inboundIds',
            in: 'body (json)',
            type: 'integer[]',
            desc: 'Inbound IDs to attach the client to. At least one required.',
          },
        ],
        body: '{\n  "client": {\n    "email": "alice@example.com",\n    "totalGB": 53687091200,\n    "expiryTime": 1735689600000,\n    "tgId": 0,\n    "limitIp": 0,\n    "limitHwid": 0,\n    "enable": true\n  },\n  "inboundIds": [3, 5]\n}',
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/renewalPreview',
        summary: 'Preview client auto-renewal dates without saving or resetting anything.',
        description:
          'Uses the same calendar and catch-up calculation as auto-renew in the panel timezone. resetWeekday is 1 (Monday) to 7 (Sunday), 0 disables weekly mode; it cannot be combined with positive reset or resetDay. Existing resetDay takes precedence over reset. With expiryTime=0, calendar modes suggest a first cutoff but do not activate renewal. Negative expiryTime waits for first-use activation. resetMax and resetCount simulate the existing per-period allowance limit; the preview is informational and does not reserve an allowance or guarantee node availability.',
        params: [
          {
            name: 'expiryTime',
            in: 'body (json)',
            type: 'integer',
            desc: 'Current cutoff in Unix milliseconds; 0 unlimited, negative first-use duration.',
          },
          {
            name: 'reset',
            in: 'body (json)',
            type: 'integer',
            desc: 'Fixed interval in days; 0 disabled.',
          },
          {
            name: 'resetDay',
            in: 'body (json)',
            type: 'integer',
            desc: 'Monthly calendar day 1-31; 0 disabled.',
          },
          {
            name: 'resetWeekday',
            in: 'body (json)',
            type: 'integer',
            desc: 'Weekly calendar day 1-7 (Monday-Sunday); 0 disabled.',
          },
          {
            name: 'resetMax',
            in: 'body (json)',
            type: 'integer',
            desc: 'Maximum renewals; 0 unlimited.',
          },
          {
            name: 'resetCount',
            in: 'body (json)',
            type: 'integer',
            desc: 'Renewals already consumed; defaults to 0.',
          },
        ],
        responseSchema: 'ClientRenewalPreview',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/update/:email',
        summary:
          'Update an existing client by email. Changes propagate to every attached inbound. Body is the JSON client payload: omitted fields keep their current values, and an explicit zero, empty or null value clears a field, except as noted below.',
        description:
          'An omitted `flow` leaves every attached inbound on its own flow. Send `"reverse": null` to remove the reverse tag. Credentials (`id`, `password`, `auth`, `secret`, `subId`) and WireGuard/AmneziaWG `allowedIPs` are never cleared: an empty value keeps the stored one. An empty `preSharedKey` removes the WireGuard/AmneziaWG preshared key. On a client with several WireGuard/AmneziaWG inbounds, `privateKey`, `publicKey`, `preSharedKey` and `keepAlive` reach every one of them only when they differ from the stored client, so sending a client back unchanged leaves each peer its own values; to give one of them a value the stored client already has, name it in `inboundIds`. Set the address of one of them with `allowedIPsByInbound` (`{"7": ["10.0.0.5/32"]}`); a new `allowedIPs` alone is refused there. An edit with a new `email`, with a changed `privateKey`, `publicKey`, `preSharedKey` or `keepAlive`, or with `inboundIds` that leave out some inbounds of the client, is checked on all its inbounds first and refused before anything is written when one of them cannot take it. Otherwise the inbounds are applied concurrently and independently: one that fails no longer stops the others. Every inbound error names the inbound it came from (`inbound 7: <message>`), and several failures are reported together, one per line. So a `success:false` response can still have applied the edit to the remaining inbounds. The client record is written after the inbounds, so a failure there is reported without an `inbound <id>:` prefix and leaves the inbound edits in place.' +
          clientNodeApplyDescription,
        params: [
          {
            name: 'email',
            in: 'path',
            type: 'string',
            desc: 'Current client email (unique identifier).',
          },
          {
            name: 'inboundIds',
            in: 'query',
            type: 'string',
            desc: 'Comma-separated ids of the inbounds to change what a client has separately on each: `flow`, `password`, `privateKey`, `publicKey`, `preSharedKey`, `allowedIPs`, `keepAlive`, `wgDeviceLimit` and `forwardedPorts`. The inbounds left out keep their own. Everything else (`email`, `enable`, `id`, quota, expiry and so on) is one value for the client and always reaches every inbound. Refused when the client is on none of the ids. The named inbounds take `privateKey`, `publicKey`, `preSharedKey`, `keepAlive` and `forwardedPorts` as sent, also when the value equals the stored client. `0` stands for the client itself, for one about to leave the inbounds that are not named: the ids can then name none of its inbounds, and a value that equals the stored client counts as unchanged.',
            optional: true,
          },
        ],
        body: '{\n  "email": "alice@example.com",\n  "totalGB": 107374182400,\n  "expiryTime": 1767225600000,\n  "limitHwid": 2,\n  "tgId": 123456789,\n  "enable": true\n}',
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/update',
        summary:
          'Update an existing client by email. Changes propagate to every attached inbound. Body is the JSON client payload: omitted fields keep their current values, and an explicit zero, empty or null value clears a field, except as noted below.',
        description:
          'Query-parameter alias for the path endpoint. Use email=. or email=.. to manage legacy reserved names without URL dot-segment normalization. An omitted `flow` leaves every attached inbound on its own flow. Send `"reverse": null` to remove the reverse tag. Credentials (`id`, `password`, `auth`, `secret`, `subId`) and WireGuard/AmneziaWG `allowedIPs` are never cleared: an empty value keeps the stored one. An edit with a new `email`, or with a changed `privateKey`, `publicKey`, `preSharedKey` or `keepAlive`, is checked on all its inbounds first and refused before anything is written when one of them cannot take it. Otherwise the inbounds are applied concurrently and independently: one that fails no longer stops the others. Every inbound error names the inbound it came from (`inbound 7: <message>`), and several failures are reported together, one per line. So a `success:false` response can still have applied the edit to the remaining inbounds. The client record is written after the inbounds, so a failure there is reported without an `inbound <id>:` prefix and leaves the inbound edits in place.' +
          clientNodeApplyDescription,
        params: [
          {
            name: 'email',
            in: 'query',
            type: 'string',
            desc: 'Current client email (unique identifier).',
          },
        ],
        body: '{\n  "email": "alice@example.com",\n  "totalGB": 107374182400,\n  "expiryTime": 1767225600000,\n  "limitHwid": 2,\n  "tgId": 123456789,\n  "enable": true\n}',
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/del/:email',
        summary:
          'Delete a client by email. Removes it from every attached inbound and drops its traffic record unless keepTraffic=1 is passed.',
        description:
          'The inbounds are applied concurrently and independently: one that fails no longer stops the others. Every inbound error names the inbound it came from (`inbound 7: <message>`), and several failures are reported together, one per line. So a `success:false` response can still have removed the client from the remaining inbounds; the client record is kept in that case, so re-running the call retries exactly the leftovers. The record and traffic rows are dropped after the inbounds, so a failure there is reported without an `inbound <id>:` prefix and leaves the client already removed from every inbound.' +
          clientNodeApplyDescription +
          ' Node sync requests with deleteOutcome=1 and the X-3x-Master-Push header receive an explicit deleteOutcome. Applied and verified_absent acknowledge convergence. Pending keeps the operation queued while runtime or downstream cleanup remains unverified.',
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email (unique identifier).' },
          {
            name: 'deleteOutcome',
            in: 'query',
            type: 'integer',
            desc: 'Internal node sync. Pass 1 to request runtime convergence status.',
            optional: true,
          },
          {
            name: 'keepTraffic',
            in: 'query',
            type: 'integer',
            desc: 'Pass 1 to retain the xray_client_traffic row after deletion.',
            optional: true,
          },
        ],
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/del',
        summary:
          'Delete a client by email. Removes it from every attached inbound and drops its traffic record unless keepTraffic=1 is passed.',
        description:
          'Query-parameter alias for the path endpoint. Use email=. or email=.. to manage legacy reserved names without URL dot-segment normalization. The inbounds are applied concurrently and independently: one that fails no longer stops the others. Every inbound error names the inbound it came from (`inbound 7: <message>`), and several failures are reported together, one per line. So a `success:false` response can still have removed the client from the remaining inbounds; the client record is kept in that case, so re-running the call retries exactly the leftovers. The record and traffic rows are dropped after the inbounds, so a failure there is reported without an `inbound <id>:` prefix and leaves the client already removed from every inbound.' +
          clientNodeApplyDescription +
          ' The node sync deleteOutcome option works the same as on the path endpoint.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email (unique identifier).' },
          {
            name: 'deleteOutcome',
            in: 'query',
            type: 'integer',
            desc: 'Internal node sync. Pass 1 to request runtime convergence status.',
            optional: true,
          },
          {
            name: 'keepTraffic',
            in: 'query',
            type: 'integer',
            desc: 'Pass 1 to retain the xray_client_traffic row after deletion.',
            optional: true,
          },
        ],
        ...clientNodeApplyResponse,
      },
      {
        method: 'DELETE',
        path: '/panel/api/clients/del',
        summary:
          'Apply a client delete against the receiver record previously identified by a node push.',
        description:
          'Requires the authenticated node push header and the binding returned by GET /clients/get. Replays retain the original record ID. Record ID zero requests absence verification only.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email.' },
          {
            name: 'identity',
            in: 'query',
            type: 'string',
            desc: 'Expected client identity digest.',
          },
          {
            name: 'recordId',
            in: 'query',
            type: 'integer',
            desc: 'The previously bound node record ID.',
          },
        ],
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/retireReplica',
        summary:
          'Conditionally retire an unattached master-owned replica matching the frozen original identity and master GUID.',
        description:
          'Internal node-sync endpoint. Requires the authenticated node push header and verifies durable upstream ownership, frozen client identity, zero surviving memberships, and runtime absence before retiring the replica row. Independently owned, imported, locally claimed, changed, or attached clients are retained with a typed conflict outcome.',
        body: '{\n  "email": "alice@example.com",\n  "identity": "<sha256-hex>",\n  "masterGuid": "<master-panel-guid>"\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "retireOutcome": "applied",\n    "nodePending": false\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/:email/attach',
        summary: 'Attach an existing client to one or more additional inbounds. Body is JSON.',
        description:
          'A WireGuard client brings its stored `allowedIPs` into the new inbound instead of being given a fresh address, so the call fails with `inbound <id>: wireguard: allowedIPs entry <entry> overlaps <address> used by another client` when its range overlaps an address or prefix a different client of the target inbound holds. Free the address on that inbound first — see POST /panel/api/clients/add for the full rule. Inbounds are applied independently, so the remaining ones are still attached and a `success:false` response can be partial. The new inbounds take the values of the stored client. `client` names other ones for what a client can have differently on each inbound: `flow`, `privateKey` and `publicKey`, `preSharedKey`, `keepAlive`, `wgDeviceLimit`, `forwardedPorts` and `allowedIPsByInbound`. Its other fields are ignored here: change them with POST /panel/api/clients/update/{email} first. Port forwards are never copied from the stored client.' +
          clientNodeApplyDescription,
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email (unique identifier).' },
          {
            name: 'inboundIds',
            in: 'body (json)',
            type: 'integer[]',
            desc: 'Inbound IDs to attach.',
          },
          {
            name: 'client',
            in: 'body (json)',
            type: 'object',
            desc: 'Values for the new inbounds only, in place of the stored ones.',
            optional: true,
          },
        ],
        body: '{\n  "inboundIds": [7, 9]\n}',
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/:email/detach',
        summary: 'Detach a client from one or more inbounds without deleting the client.',
        description:
          'The inbounds are applied concurrently and independently: one that fails no longer stops the others. Every inbound error names the inbound it came from (`inbound 7: <message>`), and several failures are reported together, one per line. So a `success:false` response can still have detached the remaining inbounds. Detach writes nothing beyond the inbounds, so every error carries the prefix.' +
          clientNodeApplyDescription,
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email (unique identifier).' },
          {
            name: 'inboundIds',
            in: 'body (json)',
            type: 'integer[]',
            desc: 'Inbound IDs to detach.',
          },
        ],
        body: '{\n  "inboundIds": [5]\n}',
        ...clientNodeApplyResponse,
      },
      {
        method: 'POST',
        path: '/panel/api/clients/:email/externalLinks',
        summary:
          "Replace a client's external links and external subscriptions. Sends the full set; the server replaces all rows. Disabled rows stay saved for editing but are not emitted in generated subscriptions. The owning client's disabled or expired state also stops these rows from being emitted on future subscription fetches; credentials already imported by an app remain valid until the external provider revokes them.",
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email (unique identifier).' },
          {
            name: 'externalLinks',
            in: 'body',
            type: 'object[]',
            desc: "Full replacement list; the server replaces all rows. Each row supports { kind, value, remark, enable, expiryTime, namePrefix }. kind=link: value must be a supported share link such as vless://, vmess://, trojan://, ss://, hysteria2://, or wireguard://, and remark overrides the exported node name. kind=subscription: value must be an http(s) subscription URL, and namePrefix is prepended to fetched node names. Omit enable to default true; enable=false or an expired expiryTime keeps the row saved but excludes it from generated subscriptions. expiryTime is a unix millisecond timestamp where 0 means no link-specific expiry; the owning client's enabled state and expiry still apply. A negative value is rejected. Rows are matched by kind+value across saves, so id is ignored on write. lastFetchAt and lastFetchError are read-only status fields returned by GET.",
          },
        ],
        body: '{\n  "externalLinks": [\n    { "kind": "link", "value": "vless://uuid@host:443?...#srv", "remark": "DE", "enable": true, "expiryTime": 0 },\n    { "kind": "subscription", "value": "https://provider.example/sub/abc", "remark": "Provider", "enable": false, "expiryTime": 1767225600000, "namePrefix": "[zjh] " }\n  ]\n}',
        response: '{\n  "success": true\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/wireguardDevices',
        summary: 'List WireGuard devices and their per-inbound addresses.',
        description:
          'The original credentials remain the primary device. Additional devices share their parent client email, traffic quota, expiry and enable state. Keep each device configuration on one device. Device-specific subscriptions use the existing subscription URL with the wgDevice query parameter set to the device ID.',
        params: [{ name: 'email', in: 'query', type: 'string', desc: 'Client email.' }],
        response:
          '{\n  "success": true,\n  "obj": {\n    "limit": 5,\n    "inbounds": [\n      {\n        "inboundId": 3,\n        "devices": [\n          {\n            "id": "primary",\n            "name": "",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.2/32"\n            ]\n          },\n          {\n            "id": "e3550bd1-0ba0-48b2-8a91-e57263a23d9d",\n            "name": "Phone",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.3/32"\n            ]\n          }\n        ]\n      }\n    ]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/wireguardDevices',
        summary: 'Create a WireGuard device on every attached WireGuard inbound.',
        description:
          'Keys are generated once and each inbound allocates an available tunnel address. All inbounds commit together. The default limit is 5 devices including primary.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email.' },
          {
            name: 'name',
            in: 'body (json)',
            type: 'string',
            desc: 'Device name with 1 to 64 characters on one line.',
          },
        ],
        body: '{\n  "name": "Phone"\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "limit": 5,\n    "inbounds": [\n      {\n        "inboundId": 3,\n        "devices": [\n          {\n            "id": "primary",\n            "name": "",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.2/32"\n            ]\n          },\n          {\n            "id": "e3550bd1-0ba0-48b2-8a91-e57263a23d9d",\n            "name": "Phone",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.3/32"\n            ]\n          }\n        ]\n      }\n    ]\n  }\n}',
      },
      {
        method: 'PUT',
        path: '/panel/api/clients/wireguardDevices/limit',
        summary: 'Set the maximum number of WireGuard devices.',
        description:
          'The limit includes primary and disabled devices. Choose 1 to 32. Values below the current device count are rejected.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email.' },
          {
            name: 'limit',
            in: 'body (json)',
            type: 'integer',
            desc: 'Maximum device count including primary.',
            defaultValue: 5,
          },
        ],
        body: '{\n  "limit": 5\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "limit": 5,\n    "inbounds": [\n      {\n        "inboundId": 3,\n        "devices": [\n          {\n            "id": "primary",\n            "name": "",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.2/32"\n            ]\n          },\n          {\n            "id": "e3550bd1-0ba0-48b2-8a91-e57263a23d9d",\n            "name": "Phone",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.3/32"\n            ]\n          }\n        ]\n      }\n    ]\n  }\n}',
      },
      {
        method: 'PATCH',
        path: '/panel/api/clients/wireguardDevices/:deviceId',
        summary: 'Rename or enable a WireGuard device.',
        description:
          'The primary device is managed through the parent client. Disabled additional devices retain their reserved addresses.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email.' },
          { name: 'deviceId', in: 'path', type: 'string', desc: 'Additional device UUID.' },
          {
            name: 'name',
            in: 'body (json)',
            type: 'string',
            optional: true,
            desc: 'New device name.',
          },
          {
            name: 'enable',
            in: 'body (json)',
            type: 'boolean',
            optional: true,
            desc: 'Whether the device can connect.',
          },
        ],
        body: '{\n  "name": "Work phone",\n  "enable": true\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "limit": 5,\n    "inbounds": [\n      {\n        "inboundId": 3,\n        "devices": [\n          {\n            "id": "primary",\n            "name": "",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.2/32"\n            ]\n          },\n          {\n            "id": "e3550bd1-0ba0-48b2-8a91-e57263a23d9d",\n            "name": "Phone",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.3/32"\n            ]\n          }\n        ]\n      }\n    ]\n  }\n}',
      },
      {
        method: 'DELETE',
        path: '/panel/api/clients/wireguardDevices/:deviceId',
        summary: 'Delete an additional WireGuard device and release its address.',
        description:
          'The device is removed from every attached WireGuard inbound. Its previously downloaded configuration loses access after the configuration is applied.',
        params: [
          { name: 'email', in: 'query', type: 'string', desc: 'Client email.' },
          { name: 'deviceId', in: 'path', type: 'string', desc: 'Additional device UUID.' },
        ],
        response:
          '{\n  "success": true,\n  "obj": {\n    "limit": 5,\n    "inbounds": [\n      {\n        "inboundId": 3,\n        "devices": [\n          {\n            "id": "primary",\n            "name": "",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.2/32"\n            ]\n          },\n          {\n            "id": "e3550bd1-0ba0-48b2-8a91-e57263a23d9d",\n            "name": "Phone",\n            "enable": true,\n            "privateKey": "...",\n            "publicKey": "...",\n            "allowedIPs": [\n              "10.0.0.3/32"\n            ]\n          }\n        ]\n      }\n    ]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/resetAllTraffics',
        summary:
          'Reset the up/down counters for every client globally. Quotas and expiry are not affected. Triggers an Xray restart if any counter actually moved.',
        response: '{\n  "success": true\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/delDepleted',
        summary:
          'Delete every client whose traffic quota is exhausted (used >= total, when reset is disabled) or whose expiry has passed. Returns the deleted count and triggers an Xray restart when any client was on a running inbound.',
        response: '{\n  "success": true,\n  "obj": {\n    "deleted": 0\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/delOrphans',
        summary:
          'Delete every client that is not attached to any inbound, along with its traffic record, IP log, HWID devices, and external links. Useful for clearing clients left unattached after their inbounds were removed. Returns the deleted count. Cannot be undone.',
        response: '{\n  "success": true,\n  "obj": {\n    "deleted": 0\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/unattachedAudit',
        summary:
          'Read-only bounded keyset audit of unattached client records classified by durable provenance.',
        description:
          'Returns redacted per-client provenance diagnostics (no raw emails or credentials) and aggregate reason counts, separating unknown historical unattached rows from proven managed replicas, sync-orphan marks, and explicit local/imported records.',
        params: [
          {
            name: 'afterId',
            in: 'query',
            type: 'integer',
            desc: 'Keyset cursor returning unattached clients with id greater than afterId.',
            optional: true,
          },
          {
            name: 'limit',
            in: 'query',
            type: 'integer',
            desc: 'Maximum items to return per page (default 200, max 1000).',
            optional: true,
          },
          {
            name: 'includeSummary',
            in: 'query',
            type: 'boolean',
            desc: 'Include aggregate classification counts and retirement diagnostics (defaults to true when afterId is 0, false on subsequent pages).',
            optional: true,
          },
        ],
        response:
          '{\n  "success": true,\n  "obj": {\n    "items": [],\n    "nextCursor": 0,\n    "hasMore": false,\n    "summary": {\n      "totalUnattached": 0,\n      "enabledCount": 0,\n      "withTrafficCount": 0,\n      "countsByClass": {\n        "confirmed_managed_replica": 0,\n        "sync_orphan_marked": 0,\n        "explicit_local_or_import": 0,\n        "unknown_historical": 0\n      },\n      "countsByReason": {},\n      "formerPeerTracked": 0,\n      "pendingReplicaRetirements": 0,\n      "quarantinedRetirementsByReason": {}\n    }\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/export',
        summary:
          'Return every client as a {client, inboundIds, traffic, externalLinks, perInbound} array — the shape /import accepts — so the payload round-trips straight back through /import. traffic carries the usage counters (up, down, resetCount, lastOnline, lastSubFetch) and is omitted for a client with no traffic row; the quota itself stays in client.totalGB. externalLinks carries the external share links and subscriptions of the client and is omitted when there are none. perInbound, keyed by inbound ID, carries what an inbound has for the client where that is not what client says: flow, password (each Shadowsocks 2022 cipher needs a key of its own) and peer, the whole WireGuard or AmneziaWG peer with its keys, addresses, devices and forwarded ports; it is omitted when every inbound has the values of client. Clients with no inbound attachment are included with an empty inboundIds list. The UI shows this in a CodeMirror viewer (copy / download); programmatic callers get the array in obj.',
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "client": {\n        "email": "alice@example.com",\n        "id": "...",\n        "totalGB": 53687091200,\n        "expiryTime": 0,\n        "limitHwid": 2,\n        "enable": true,\n        "subId": "..."\n      },\n      "inboundIds": [7, 9],\n      "traffic": {\n        "up": 1048576,\n        "down": 2097152,\n        "resetCount": 0,\n        "lastOnline": 1735680000000\n      }\n    }\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/import',
        description: bulkClientNodeApplyDescription,
        summary:
          'Import clients from a JSON body { "data": "<json>" }, where data is a string-encoded array produced by /export ([{client, inboundIds, traffic, externalLinks, perInbound}]). Items with inboundIds are created and attached to those inbounds; items with an empty inboundIds list are restored as unattached client records. An optional traffic object restores the usage counters and an optional externalLinks list restores the external links and subscriptions, and an optional perInbound object gives each inbound its own flow, password and tunnel peer back, only for clients this import creates. A client whose email already exists, in any letter case, is never changed — it is returned in skipped. An item with an invalid external link is skipped too. Triggers a single Xray restart at the end if any target inbound was running; a failure while restoring counters or external links still reports success=false after the clients were created.',
        body: '{\n  "data": "[{\\"client\\":{\\"email\\":\\"alice@example.com\\",\\"enable\\":true},\\"inboundIds\\":[7]}]"\n}',
        response:
          '{\n  "success": true,\n  "obj": {\n    "created": 2,\n    "skipped": [\n      { "email": "alice@example.com", "reason": "email already in use: alice@example.com" }\n    ]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkAdjust',
        summary:
          'Shift expiry and/or traffic quota for many clients in one call. addDays/addBytes may be negative. Clients with unlimited expiry (expiryTime=0) or unlimited traffic (totalGB=0) are skipped for the corresponding field — bulk extend never converts unlimited to limited. A client that was auto-disabled solely because it was depleted (expired or over quota) is automatically re-enabled — locally and on its node — when the adjustment lifts it out of depletion; a manually-disabled or still-depleted client is left disabled. The optional flow directive sets the XTLS flow on every client: "none" clears it, "xtls-rprx-vision"/"xtls-rprx-vision-udp443" set it where the inbound supports it (omit or "" to leave it unchanged). The optional limitHwid sets maximum registered devices (0 = unlimited). The optional adTag sets MTProto Telegram sponsor channel ("none" clears). Alternatively, send externalLinks to append external share links and http(s) subscriptions to each selected client in one transaction. This mode cannot be combined with other adjustments. Existing entries, metadata, and ordering are preserved. Duplicates match (kind, value) per client, including repeated input rows; the first entry wins. Missing clients are not written and appear in skipped. externalLinks.added counts inserted rows, externalLinks.skipped counts duplicate rows across found clients, externalLinks.errors counts missing clients, and adjusted counts clients receiving at least one new row. Validation or database failure aborts the whole append without writes. Repeating an append is idempotent and does not restart Xray.',
        description:
          bulkClientNodeApplyDescription +
          ' Send emails for explicit clients or group for server-resolved members. Optionally send an unfiltered remove scopeToken from clientPage to reject stale membership while excluding clients created after the scope was frozen. Clients are checked before their first write. If a client changes groups after its first commit, the adjustment continues for the same client identity. Group responses include skippedCount and at most 20 representative skip records.',
        requestSchema: {
          type: 'object',
          oneOf: [{ required: ['emails'] }, { required: ['group'] }],
          properties: {
            emails: { type: 'array', items: { type: 'string' }, minItems: 1 },
            group: { type: 'string', minLength: 1 },
            scopeToken: { type: 'string' },
            addDays: { type: 'integer' },
            addBytes: { type: 'integer' },
            flow: { type: 'string' },
            limitHwid: { type: 'integer', minimum: 0 },
            adTag: { type: 'string' },
            externalLinks: {
              type: 'array',
              minItems: 1,
              items: { $ref: '#/components/schemas/ExternalLinkInput' },
            },
          },
        },
        body: JSON.stringify(
          {
            emails: ['alice', 'bob'],
            externalLinks: [
              {
                kind: 'link',
                value: 'vless://uuid@example.com:443',
                remark: 'Backup',
                enable: true,
                expiryTime: 0,
              },
              {
                kind: 'subscription',
                value: 'https://provider.example/sub',
                namePrefix: '[provider] ',
                enable: true,
                expiryTime: 0,
              },
            ],
          },
          null,
          2,
        ),
        responseSchema: 'BulkAdjustResult',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkEnable',
        description: bulkClientNodeApplyDescription,
        summary:
          'Enable many clients in one call. Emails are grouped by inbound and applied with a single read-modify-write per inbound; the running Xray (local or remote node) is updated to add each user. Note that enabling a client whose quota is exhausted or whose expiry has passed only flips the flag — the traffic loop will disable it again on the next tick. Returns the changed count and per-email skip reasons.',
        body: '{\n  "emails": ["alice", "bob"]\n}',
        responseSchema: 'BulkSetEnableResult',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkDisable',
        description: bulkClientNodeApplyDescription,
        summary:
          'Disable many clients in one call. Emails are grouped by inbound and applied with a single read-modify-write per inbound; the running Xray (local or remote node) is updated to remove each user. Returns the changed count and per-email skip reasons.',
        body: '{\n  "emails": ["alice", "bob"]\n}',
        responseSchema: 'BulkSetEnableResult',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkDel',
        summary:
          'Delete clients identified by emails or by a server-resolved group. Set keepTraffic to retain client counters.',
        description:
          bulkClientNodeApplyDescription +
          ' For group deletion, an unfiltered remove scopeToken from clientPage rejects stale membership before planning. Clients that leave the scope during the operation are skipped. Group responses include skippedCount and at most 20 representative skip records.',
        requestSchema: {
          type: 'object',
          oneOf: [{ required: ['emails'] }, { required: ['group'] }],
          properties: {
            emails: { type: 'array', items: { type: 'string' } },
            group: { type: 'string', minLength: 1 },
            scopeToken: { type: 'string' },
            keepTraffic: { type: 'boolean' },
          },
        },
        body: JSON.stringify({ emails: ['alice', 'bob'], keepTraffic: false }, null, 2),
        responseSchema: 'BulkDeleteResult',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkCreate',
        description: bulkClientNodeApplyDescription,
        summary:
          'Create many clients in one call. Use subIdPrefix to generate a subscription ID with an independent cryptographically random suffix. Omit client.subId or leave it empty on that item. An item with the email and the stored subId of an existing client adds that client to further inbounds with the re-add rules of /panel/api/clients/add. The result includes per-email skip reasons.',
        requestSchema: {
          type: 'array',
          items: {
            type: 'object',
            required: ['client', 'inboundIds'],
            properties: {
              client: {
                type: 'object',
                required: ['email'],
                properties: {
                  email: { type: 'string' },
                  subId: { type: 'string' },
                  totalGB: { type: 'integer' },
                  expiryTime: { type: 'integer' },
                  limitHwid: { type: 'integer' },
                  enable: { type: 'boolean' },
                },
              },
              inboundIds: { type: 'array', items: { type: 'integer' } },
              subIdPrefix: {
                type: 'string',
                description: 'Optional readable prefix. The panel adds a random suffix.',
              },
            },
          },
        },
        body: JSON.stringify(
          [
            {
              client: { email: 'alice@example.com', totalGB: 53687091200, limitHwid: 2 },
              inboundIds: [7],
              subIdPrefix: 'team',
            },
            {
              client: { email: 'bob@example.com', totalGB: 53687091200, limitHwid: 0 },
              inboundIds: [7, 9],
              subIdPrefix: 'team',
            },
          ],
          null,
          2,
        ),
        responseSchema: 'BulkCreateResult',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/bulkAdd',
        summary:
          "Move clients into a group and update every owning inbound's settings in the same transaction.",
        description:
          'Send one of emails, inboundId, or selection with the target group. Emails and inboundId can create the group. A picker selection targets an existing group and excludes current members. Explicit selections use clientIds. Frozen selections use scopeToken, the original search and up to 1,000 excludedClientIds. A stale selection makes no changes.',
        requestSchema: {
          type: 'object',
          required: ['group'],
          oneOf: [
            { required: ['emails'] },
            { required: ['inboundId'] },
            { required: ['selection'] },
          ],
          properties: {
            group: { type: 'string', minLength: 1 },
            emails: { type: 'array', items: { type: 'string' } },
            inboundId: { type: 'integer', minimum: 1 },
            selection: { $ref: '#/components/schemas/GroupClientSelection' },
          },
        },
        body: JSON.stringify({ group: 'customer-a', inboundId: 7 }, null, 2),
        response: '{\n  "success": true,\n  "obj": {\n    "affected": 2\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/bulkRemove',
        summary:
          'Clear group membership and preserve the clients. Use either emails or a selection scoped to the named group.',
        description:
          'Explicit selections use clientIds. Frozen selections use scopeToken, the original search and up to 1,000 excludedClientIds. Only members of the selected group are eligible. A stale selection makes no changes.',
        requestSchema: {
          type: 'object',
          oneOf: [{ required: ['emails'] }, { required: ['group', 'selection'] }],
          properties: {
            group: { type: 'string', minLength: 1 },
            emails: { type: 'array', items: { type: 'string' } },
            selection: { $ref: '#/components/schemas/GroupClientSelection' },
          },
        },
        body: '{\n  "emails": ["alice", "bob"]\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "affected": 2\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkAttach',
        description: bulkClientNodeApplyDescription,
        summary:
          'Attach many existing clients to many inbounds in one call. Each client keeps its identity (email/UUID/password/subId) and a shared traffic row; all clients are added to a target inbound in a single AddInboundClient call. Clients already present on a target are reported under skipped. Explicit email requests return per-email lists. Alternatively submit selection with explicit clientIds or a frozen allMatching scopeToken plus excludedClientIds and the search and group it was frozen under. Scoped requests start a background job and return {jobId}. Poll GET /bulkAttach/:id for counts or a stale-selection error. Newer IDs stay outside the frozen scope. Changes to the frozen membership are rejected before applying changes. Triggers a single Xray restart if any target inbound was running.',
        params: [
          {
            name: 'emails',
            in: 'body (json)',
            type: 'string[]',
            desc: 'Emails of existing clients to attach. Omit when using selection.',
            optional: true,
          },
          {
            name: 'selection',
            in: 'body (json)',
            type: 'object',
            desc: 'Either {mode: "explicit", clientIds, sourceId?} or {mode: "allMatching", scopeToken, excludedClientIds?, search?, group?, sourceId?}.',
            optional: true,
          },
          {
            name: 'inboundIds',
            in: 'body (json)',
            type: 'integer[]',
            desc: 'Target inbound IDs to attach every client to.',
          },
        ],
        body: '{\n  "emails": ["alice", "bob"],\n  "inboundIds": [7, 9]\n}',
        responseSchema: 'BulkAttachResult',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/bulkAttach/:id',
        summary:
          'Poll a scoped attachment job. The result contains counts per target (attached, skipped, errors); an operation failure sets error instead. Completed results are retained for up to 15 minutes in the running panel process.',
        params: [
          {
            name: 'id',
            in: 'path',
            type: 'string',
            desc: 'Job ID returned by the scoped bulkAttach request.',
          },
        ],
        responseSchema: 'AttachJobStatus',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/detachCandidates',
        summary:
          'Read up to 100 clients currently attached to one inbound. Search matches email or comment. The response includes filtered and attached totals, and marks candidates belonging to an optional frozen scope.',
        params: [
          { name: 'inboundId', in: 'query', type: 'integer', desc: 'Source inbound ID.' },
          {
            name: 'page',
            in: 'query',
            type: 'integer',
            desc: '1-indexed page, defaults to 1.',
            optional: true,
          },
          {
            name: 'search',
            in: 'query',
            type: 'string',
            desc: 'Email or comment substring.',
            optional: true,
          },
          {
            name: 'scopeToken',
            in: 'query',
            type: 'string',
            desc: 'Token from the freeze endpoint.',
            optional: true,
          },
        ],
        responseSchema: 'DetachCandidatePage',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/detachCandidates/freeze',
        summary:
          'Freeze up to 100,000 current memberships of one inbound and return their count and an opaque token. Search does not narrow this selection. Tokens expire after 15 minutes and are held in a bounded in-memory history.',
        body: '{\n  "inboundId": 7\n}',
        responseSchema: 'DetachScopeSummary',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkDetach',
        description: bulkClientNodeApplyDescription,
        summary:
          'Detach client memberships while keeping records and traffic. Legacy email requests accept multiple inbounds and return detached/skipped/errors lists. Scoped requests take exactly one inbound and either explicit clientIds or a frozen allMatching scopeToken with excludedClientIds. Supply a requestId UUID and reuse it with the same payload when retrying. The scoped response is {jobId}. Poll GET /bulkDetach/:id for progress and counts. Changed memberships are skipped and newly attached clients stay outside a frozen scope.',
        params: [
          {
            name: 'emails',
            in: 'body (json)',
            type: 'string[]',
            desc: 'Emails of existing clients to detach. Use either emails or selection.',
            optional: true,
          },
          {
            name: 'selection',
            in: 'body (json)',
            type: 'object',
            desc: 'Explicit IDs or a frozen scope with exclusions.',
            optional: true,
          },
          {
            name: 'requestId',
            in: 'body (json)',
            type: 'string',
            desc: 'UUID required for scoped requests. Retries are idempotent while job history is retained.',
            optional: true,
          },
          {
            name: 'inboundIds',
            in: 'body (json)',
            type: 'integer[]',
            desc: 'Inbound IDs to detach the clients from.',
          },
        ],
        body: '{\n  "emails": ["alice", "bob"],\n  "inboundIds": [7, 9]\n}',
        responseSchema: 'BulkDetachResult',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/bulkDetach/:id',
        summary:
          'Poll a scoped detachment job. A completed result reports detached, skipped and failed client counts and whether node reconciliation is pending. Jobs are retained in a bounded in-memory history for up to 15 minutes after completion.',
        params: [
          { name: 'id', in: 'path', type: 'string', desc: 'Job ID returned by bulkDetach.' },
        ],
        responseSchema: 'DetachJobStatus',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/bulkResetTraffic',
        summary:
          'Zero up/down counters for many clients in one call. Loops the single-reset path so each client its quota had disabled is re-enabled across its attached inbounds and pushed to Xray/remote nodes; a client disabled by hand stays disabled. Returns the count of successfully reset clients.',
        body: '{\n  "emails": ["alice", "bob"]\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "affected": 2\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/groups',
        summary:
          'List all client groups with their member counts and the host groups bound to each. Merges persisted groups (rows in client_groups, including empty placeholders) with the distinct group_name values currently set on clients. Sorted alphabetically (case-insensitive). `up`, `down` and `trafficUsed` count what clients use while they are in the group: joining adds nothing of what a client used before, and what it used in the group stays after it leaves.',
        response:
          '{\n  "success": true,\n  "obj": [\n    { "id": 1, "name": "customer-a", "clientCount": 5, "hostGroupIds": ["cdn-front"], "trafficUsed": 3221225472, "up": 1073741824, "down": 2147483648 },\n    { "id": 2, "name": "internal", "clientCount": 0, "hostGroupIds": [], "trafficUsed": 0, "up": 0, "down": 0 }\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/:name/hosts',
        summary:
          'Replace the host groups attached to a client group. Clients in this group receive the bound host groups instead of the inbound default host pool; other clients are unaffected. An empty array clears the bindings. Returns the saved host group IDs.',
        params: [{ name: 'name', in: 'path', type: 'string', desc: 'Group name (URL-encoded).' }],
        body: '{\n  "hostGroupIds": ["cdn-front"]\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "hostGroupIds": ["cdn-front"]\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/groups/clientPage',
        summary:
          'Page through group candidates, members or subscription IDs. Pages are one-based with a fixed size of 100 and an exact total.',
        description:
          'Add mode excludes current members. Remove mode selects current members. Links mode selects members with a subscription ID. Search matches email, comment and group. freeze=true returns only the matching count, a scope token and the maximum ID for an add or remove selection. For subsequent pages, send maxId and scopeSearch to mark rows inside the frozen filter.',
        params: [
          { name: 'group', in: 'query', type: 'string', desc: 'Group name.' },
          { name: 'mode', in: 'query', type: 'string', enum: ['add', 'remove', 'links'] },
          { name: 'page', in: 'query', type: 'integer', optional: true, defaultValue: 1 },
          { name: 'search', in: 'query', type: 'string', optional: true },
          { name: 'freeze', in: 'query', type: 'boolean', optional: true },
          { name: 'scopeSearch', in: 'query', type: 'string', optional: true },
          { name: 'maxId', in: 'query', type: 'integer', optional: true },
        ],
        responseSchema: 'GroupClientPage',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/groups/subLinks/export',
        summary:
          'Stream all subscription links for a group as tab-separated text. Each row has an email and regular link, followed by a JSON link when enabled.',
        params: [{ name: 'group', in: 'query', type: 'string', desc: 'Group name.' }],
        responses: {
          '200': {
            description: 'Complete subscription link export.',
            content: { 'text/plain': { schema: { type: 'string' } } },
          },
          '400': { description: 'Missing group or subscriptions disabled.' },
        },
      },
      {
        method: 'GET',
        path: '/panel/api/clients/groups/:name/emails',
        summary:
          'Return just the email list of clients that currently belong to the given group. Useful for fanning a single bulk action over an entire group without round-tripping the full client list.',
        params: [{ name: 'name', in: 'path', type: 'string', desc: 'Group name (URL-encoded).' }],
        response: '{\n  "success": true,\n  "obj": ["alice", "bob", "carol"]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/create',
        summary:
          'Create a new group, optionally with host rules bound to it. The group becomes selectable in client forms and the filter drawer even before any client is added to it. Host group IDs are validated before the group is created. Errors if a group with the same name already exists.',
        body: '{\n  "name": "customer-a",\n  "hostGroupIds": ["cdn-front"]\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "name": "customer-a"\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/rename',
        summary:
          "Rename a group and optionally replace its host rules in one transaction. The new name is applied to the client_groups row AND propagated to every matching client (both clients.group_name and the client entry inside every owning inbound's settings JSON). Omit hostGroupIds to leave the bindings unchanged; send an empty array to clear them. Returns the number of clients whose label was updated. Refused when no group has the old name or another one has the new name.",
        body: '{\n  "oldName": "customer-a",\n  "newName": "tier-1",\n  "hostGroupIds": ["cdn-front"]\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "affected": 5\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/delete',
        summary:
          'Remove a group. Deletes the client_groups row and clears the group label from every matching client (both clients.group_name and the inbound settings JSON). The clients themselves are NOT deleted — use /bulkDel after filtering by group for that. Returns the count of clients whose label was cleared.',
        body: '{\n  "name": "customer-a"\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "affected": 5\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/groups/resetTraffic',
        summary:
          "Reset only the group-level traffic counter shown on the groups page. Snapshots the current up/down sum of the group's members as a baseline so the group total reads zero, while leaving each client's own counters (and their quotas) untouched. No Xray restart is triggered. Creates the client_groups row if the group exists only as a derived label; a name no group and no client has is refused.",
        body: '{\n  "name": "customer-a"\n}',
        response: '{\n  "success": true,\n  "obj": {\n    "name": "customer-a"\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/resetTraffic/:email',
        summary:
          'Zero out a single client’s up/down counters. Re-enables a client its quota had disabled across every attached inbound and pushes the change to Xray (or the remote node) so depleted users can connect again immediately; a client disabled by hand stays disabled.',
        params: [{ name: 'email', in: 'path', type: 'string', desc: 'Client email.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/clients/updateTraffic/:email',
        summary:
          'Manually adjust a client’s upload + download counters. Useful for migrations from external accounting systems.',
        description:
          'The new usage holds on every server of the client: a node that counted more starts from zero again. A client its quota had switched off comes back when the new usage is below the quota. Lowering it leaves the total of the client’s group as it is. Negative values and unknown clients are refused.',
        params: [{ name: 'email', in: 'path', type: 'string', desc: 'Client email.' }],
        body: '{\n  "upload": 1073741824,\n  "download": 5368709120\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/ips/:email',
        summary:
          'List source IPs that have connected with the given client’s credentials. Returns an array of "ip (timestamp)" strings.',
        params: [{ name: 'email', in: 'path', type: 'string', desc: 'Client email.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/clients/clearIps/:email',
        summary: 'Reset the recorded IP list for a client.',
        params: [{ name: 'email', in: 'path', type: 'string', desc: 'Client email.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/clients/hwids/:email',
        summary:
          'List registered HWID devices for a client with a short fingerprint and a blocked flag. Bans are scoped to the subscription ID shared by the client. Full hashes are not exposed.',
        params: [{ name: 'email', in: 'path', type: 'string', desc: 'Client email.' }],
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "id": 1,\n      "blocked": false,\n      "firstSeen": 1735000000000,\n      "lastSeen": 1735100000000,\n      "userAgent": "Happ/1.0",\n      "deviceOs": "android",\n      "osVersion": "15",\n      "deviceModel": "Pixel 9",\n      "fingerprint": "6ad17c93e821"\n    }\n  ]\n}',
      },
      {
        method: 'DELETE',
        path: '/panel/api/clients/hwids/:email',
        summary:
          'Clear unblocked HWID registrations for a client so devices can register again. Blocked devices and their bans are preserved.',
        params: [{ name: 'email', in: 'path', type: 'string', desc: 'Client email.' }],
      },
      {
        method: 'DELETE',
        path: '/panel/api/clients/hwids/:email/:id',
        summary:
          'Remove a single unblocked HWID device by its id, freeing one slot under the HWID limit. A blocked device must be unblocked before it can be removed.',
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email.' },
          { name: 'id', in: 'path', type: 'number', desc: 'Device id, from the list endpoint.' },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/clients/hwids/:email/:id/block',
        summary:
          'Block or unblock one device for the client subscription. Send an explicit boolean blocked value. A ban denies subscription bodies for that HWID even with limitHwid=0, does not consume a device slot, and survives clearing devices or changing the limit. It does not revoke copied credentials or identify requests with a different or missing HWID.',
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email.' },
          { name: 'id', in: 'path', type: 'number', desc: 'Device id, from the list endpoint.' },
          {
            name: 'blocked',
            in: 'body (json)',
            type: 'boolean',
            desc: 'true to block the device, false to unblock it.',
          },
        ],
        body: '{\n  "blocked": true\n}',
        response: '{\n  "success": true,\n  "msg": "Updated successfully."\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/onlines',
        summary:
          'List the emails of currently connected clients (last seen within the heartbeat window), deduped across every node.',
        response: '{\n  "success": true,\n  "obj": ["user1", "user2"]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/onlinesByGuid',
        summary:
          'Online client emails grouped by the panelGuid of the node that physically hosts each client. The local panel uses its own GUID; each node (at any depth in a chain) uses its GUID. An empty list means the node reported no online clients. An absent GUID means there is no usable report.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "a1b2-...": ["user1"],\n    "c3d4-...": ["user1", "user2"]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/clientIpsByGuid',
        summary:
          'Per-client source IPs grouped by the panelGuid of the node that observed them. Lets the central panel attribute and enforce per-client IP limits using the real visitor IPs each node sees, instead of the address of the intermediate panel it syncs through.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "a1b2-...": {\n      "user1": [\n        { "ip": "1.2.3.4", "timestamp": 1700000000 }\n      ]\n    }\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/activeInbounds',
        summary:
          "Inbound tags that carried traffic within the heartbeat window, grouped by the hosting node's panelGuid. Use with onlinesByGuid to scope online counts. An empty list means no active tags, an absent GUID means there is no usable report, and null means a confirmed legacy node lacks the activity endpoint. The reserved NUL tag (U+0000) marks a partial report. Inbounds whose tags are absent remain unknown.",
        response:
          '{\n  "success": true,\n  "obj": {\n    "a1b2-...": ["in-443-tcp", "in-8443-tcp"]\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/lastOnline',
        summary: 'Map of client email → last-seen unix timestamp.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "user1": 1700000000,\n    "user2": 1699999000\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/traffic/:email',
        summary: 'Traffic counters for a client identified by email.',
        params: [
          {
            name: 'email',
            in: 'path',
            type: 'string',
            desc: 'Client email (unique across the panel).',
          },
        ],
        responseSchema: 'ClientTraffic',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/usageHistory/:email',
        summary:
          "Usage and change history for one client, behind the edit modal's history button. lifetimeUp/lifetimeDown are every archived window plus the client's live counters; currentUp/currentDown are the still-open window. windows lists the closed cycles, newest first (reason: reset | renew | earlier): one is archived whenever a traffic reset or an auto-renewal zeroes the client's counters, the newest 100 are kept and older ones are folded into a single earlier row, so the lifetime total does not change. nodes is the per-node upload/download accumulated since the last reset. changes is the metadata change log, newest first, capped at the newest 200 rows: one row per changed field (subId, expiry, dataLimit, enable, limitIp, limitHwid, adTag, group, renewalPlan) and a name row for a rename; source is panel | tgbot | auto-renew | node (renamed on a node or by another master of it). A renamed client keeps its history under the new email. The history belongs to the client: once the client is deleted, its history is removed within five minutes. Requires an admin token or a panel login session.",
        params: [
          {
            name: 'email',
            in: 'path',
            type: 'string',
            desc: 'Client email (unique across the panel).',
          },
        ],
        responseSchema: 'ClientUsageHistory',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/subLinks/:subId',
        summary:
          'Return every protocol URL (vless://, vmess://, trojan://, ss://, hysteria://, hy2://) for clients matching the subscription ID. Same result set as the configured subPath endpoint, but as a JSON array — no base64. When an inbound has streamSettings.externalProxy set, one URL is emitted per external proxy. Empty array when the subId has no enabled clients.',
        params: [
          {
            name: 'subId',
            in: 'path',
            type: 'string',
            desc: "Subscription ID, taken from the client's subId field.",
          },
        ],
        response:
          '{\n  "success": true,\n  "obj": [\n    "vless://uuid@host:443?security=reality&...#user1",\n    "vmess://eyJ2IjoyLC..."\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/subscription/download/:subId',
        summary:
          'Render a client subscription payload through the panel origin using the active subscription server so browser downloads avoid cross-origin and mixed-content blocking; the format selector chooses the raw subscription, JSON, or Clash payload.',
        params: [
          {
            name: 'subId',
            in: 'path',
            type: 'string',
            desc: 'Subscription ID (client subId), used as one path segment at the configured subscription endpoint.',
          },
          {
            name: 'format',
            in: 'query',
            type: 'string',
            enum: ['standard', 'json', 'clash'],
            defaultValue: 'standard',
            optional: true,
            desc: 'Payload format: standard raw subscription (base64 when subEncrypt is on), JSON, or Clash/Mihomo YAML.',
          },
        ],
        responseSchema: 'subscriptionPayload',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/happLink/:id',
        summary:
          'Generate a fresh Happ crypt5 link locally from the current client subscription URL when Happ link generation is enabled. The panel applies a resource limit of 8192 UTF-8 bytes to the source URL; this is not a Happ client maximum. Longer sources return success: false with msg: happ_source_too_long and obj: null. The source URL is not sent to a generation provider, and the result is not stored or reused.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Stable client record ID.' }],
        responseSchema: 'HappLinkResult',
      },
      {
        method: 'POST',
        path: '/panel/api/clients/riftLink/:id',
        summary:
          'Generate a Rift deep link (rift://add) and, when RSK1 is enabled, a compact RSK1 key and rift://key deep link for the given client.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Stable client record ID.' }],
        responseSchema: 'RiftLinkResult',
      },
      {
        method: 'GET',
        path: '/panel/api/clients/links/:email',
        summary:
          'Return every URL for one client across all attached inbounds, one per advertised endpoint: the managed hosts of the inbound, else its streamSettings.externalProxy entries, else its own address. Supported protocols: vmess, vless, trojan, shadowsocks, hysteria, mtproto. Protocols without a URL form (socks, http, mixed, wireguard, dokodemo, tunnel) contribute nothing.',
        params: [
          { name: 'email', in: 'path', type: 'string', desc: 'Client email (unique identifier).' },
        ],
        response:
          '{\n  "success": true,\n  "obj": [\n    "vless://uuid@host:443?...#user1"\n  ]\n}',
      },
    ],
  },

  {
    id: 'nodes',
    title: 'Nodes',
    description:
      'Manage remote 3x-ui panels acting as nodes for a central panel. All endpoints under /panel/api/nodes.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/nodes/list',
        summary:
          'List every configured node with its connection details, health, and last heartbeat patch.',
        responseSchema: 'NodeView',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/nodes/overview',
        summary:
          'Read the local panel, unique fleet client counts and sampled remote host telemetry.',
        responseSchema: 'NodeOverview',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/mtls/ca',
        summary:
          "This panel's node-auth CA certificate (public, PEM) to paste into a node's mTLS trust setting. Lazily mints the CA and the master client cert on first call. Pair with setting tlsVerifyMode=mtls on the node.",
        response:
          '{\n  "success": true,\n  "obj": {\n    "caCert": "-----BEGIN CERTIFICATE-----\\n...\\n-----END CERTIFICATE-----\\n"\n  }\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/nodes/mtls/trustCA',
        summary:
          'The stored CA certificate bundle this panel trusts for incoming node-API client certificates. caCert is empty while none is trusted.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "caCert": "-----BEGIN CERTIFICATE-----\\n...\\n-----END CERTIFICATE-----\\n"\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/mtls/trustCA',
        summary:
          "Set the CA certificate this panel trusts for incoming node-API client certificates (this panel acting as a node). Paste the managing panel's CA (from nodes/mtls/ca). An empty caCert disables it. A non-empty value must be a PEM certificate. Applied on the next panel restart.",
        body: '{\n  "caCert": "-----BEGIN CERTIFICATE-----\\n...\\n-----END CERTIFICATE-----\\n"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/mtls/reloadClient',
        summary:
          'Validate the stored master mTLS client credential and invalidate cached transports. Each transport closes its old idle pool and rebuilds with the rotated certificate before its next request.',
      },
      {
        method: 'GET',
        path: '/panel/api/nodes/get/:id',
        summary: 'Fetch a single node by ID.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
        responseSchema: 'NodeView',
      },
      {
        method: 'GET',
        path: '/panel/api/nodes/webCert/:id',
        summary:
          'Fetch a node\'s own web TLS certificate/key file paths (proxied to the node). Used by the inbound form\'s "Set Cert from Panel" so a node-assigned inbound gets paths that exist on the node, not the central panel.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
        response:
          '{\n  "success": true,\n  "obj": {\n    "webCertFile": "/root/cert/example.com/fullchain.pem",\n    "webKeyFile": "/root/cert/example.com/privkey.pem"\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/certHash/:id',
        summary:
          "Compute the hex SHA-256 of a certificate file on the node (proxied to the node) for pinning (pinnedPeerCertSha256). The node reads only files its own inbounds or web settings reference. Used by the inbound form's certificate pin for a node-assigned inbound.",
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Node ID.' },
          {
            name: 'certFile',
            in: 'body (form)',
            type: 'string',
            desc: 'Path to a certificate file on the node.',
            pattern: '.*\\S.*',
          },
        ],
        body: 'certFile=/root/cert.crt',
        response: '{\n  "success": true,\n  "obj": [\n    "e8e2d3..."\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/add',
        summary:
          'Register a new remote node. Provide its URL, write-only apiToken, and optional remark / allowPrivateAddress flag. Responses expose hasApiToken only.',
        description:
          'An enabled node is asked first, and refused when it does not answer, is this panel, or is already in use here, directly or below another node. A node saved with "enable": false need not answer yet.',
        body: '{\n  "name": "de-fra-1",\n  "remark": "",\n  "scheme": "https",\n  "address": "node1.example.com",\n  "port": 2053,\n  "basePath": "/",\n  "apiToken": "abcdef...",\n  "clearApiToken": false,\n  "enable": true,\n  "allowPrivateAddress": false,\n  "tlsVerifyMode": "verify",\n  "pinnedCertSha256": "",\n  "inboundSyncMode": "all",\n  "inboundTags": [],\n  "outboundTag": ""\n}',
        responseSchema: 'NodeView',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/update/:id',
        summary:
          'Replace a node\u2019s connection details. apiToken is write-only: omit it or send an empty string to keep the stored token; set clearApiToken=true to clear it. The stored token goes only to the server it was entered for: a request that names another address or port, pins another certificate, or checks the certificate less strictly than before, has to bring the token. A certificate that stays pinned proves the server at any address. Where no certificate is checked, the address and port alone stand for the server, whichever outbound leads there. With mtls the token may stay away, and the stored one is dropped then. enable also keeps its value when omitted. Every other field left out is reset to its default, tlsVerifyMode, pinnedCertSha256, inboundSyncMode, inboundTags and outboundTag included, so send back what nodes/get returned. The panel selects and drops inbound tags of its own; with the inboundTags you had read in knownInboundTags only your changes to them are applied, without it inboundTags replaces the whole selection.',
        description:
          'When the connection changes, or the node is switched on, the server is asked first and refused for the same reasons as in nodes/add; any other change is saved while the node is offline.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
        body: '{\n  "name": "de-fra-1",\n  "remark": "",\n  "scheme": "https",\n  "address": "node1.example.com",\n  "port": 2053,\n  "basePath": "/",\n  "apiToken": "",\n  "clearApiToken": false,\n  "enable": true,\n  "allowPrivateAddress": false,\n  "tlsVerifyMode": "verify",\n  "pinnedCertSha256": "",\n  "inboundSyncMode": "selected",\n  "inboundTags": ["in-443-tcp"],\n  "knownInboundTags": ["in-443-tcp"],\n  "outboundTag": ""\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/del/:id',
        summary: 'Delete a node.',
        description:
          'Refused while inbounds are assigned to it: delete or move them first. The shared routing rules of this panel are taken off the node if it can be reached.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/setEnable/:id',
        summary: 'Switch a node on or off.',
        description:
          'While it is off, this panel sends it nothing and reads neither its state nor its traffic; its server keeps running. A node that does not answer can be switched on, one whose server is already in use here cannot.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
        body: '{\n  "enable": true\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/test',
        summary:
          'Probe a node without saving it. Uses the body as connection details and returns the same heartbeat snapshot a registered node would have. With the id of a saved node and no apiToken the stored token is used, under the rule of nodes/update.',
        body: '{\n  "name": "de-fra-1",\n  "scheme": "https",\n  "address": "node1.example.com",\n  "port": 2053,\n  "basePath": "/",\n  "apiToken": "abcdef..."\n}',
        responseSchema: 'ProbeResultUI',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/certFingerprint',
        summary:
          "Connect to the node over HTTPS without verifying its certificate and return the leaf certificate's SHA-256 (base64). Used by the Add/Edit Node dialog to fetch and pin a self-signed certificate. Uses the same body as /test.",
        body: '{\n  "name": "de-fra-1",\n  "scheme": "https",\n  "address": "node1.example.com",\n  "port": 2053,\n  "basePath": "/"\n}',
        response: '{\n  "success": true,\n  "obj": "k3b1...base64-sha256...="\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/inbounds',
        summary:
          'Use unsaved node connection details to list the remote inbounds available for selective import. A saved node is asked with its stored token under the rule of nodes/update.',
        body: '{\n  "name": "de-fra-1",\n  "scheme": "https",\n  "address": "node1.example.com",\n  "port": 2053,\n  "basePath": "/",\n  "apiToken": "abcdef..."\n}',
        responseSchema: 'RemoteInboundOption',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/probe/:id',
        summary: 'Probe an existing node, updating its cached health state.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
        responseSchema: 'ProbeResultUI',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/restartXray/:id',
        summary:
          'Restart Xray on one enabled, directly configured node. Active Xray connections are interrupted. Uses the node runtime and accepts admin, node-admin or node-sync credentials on the node. A stale heartbeat does not prevent the request.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/restartPanel/:id',
        summary:
          'Request a restart of the panel and subscription services on one enabled, directly configured node. Requires admin or node-admin credentials on the node; mTLS requires an explicit node-admin bearer token. Success acknowledges scheduling, before the three-second restart delay. A stale heartbeat does not prevent the request. Older nodes may reject node-admin access until upgraded.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Node ID.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/updatePanel',
        summary:
          'Trigger the official panel self-updater on each given node (downloads the latest release and restarts). Only enabled, online nodes are updated; offline/disabled ones are reported as skipped. Prefer "channel": "preserve" (keep each node’s live installed track, stable or dev), "stable" (explicit stable override for this run), or "dev" (explicit dev-latest override for this run); "channel" cannot be combined with "dev" and requires panel v3.4.1+ or a dev+<commit> build on the target. For legacy callers that omit "channel", omitting "dev" or passing "dev": false/null preserves omission (each node follows its own saved setting), while "dev": true requests the dev channel. Returns a per-node result list.',
        body: '{\n  "ids": [1, 2, 3],\n  "channel": "preserve"\n}',
        response:
          '{\n  "success": true,\n  "obj": [\n    { "id": 1, "name": "de-1", "ok": true },\n    { "id": 2, "name": "fr-1", "ok": false, "error": "node is offline" }\n  ]\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/nodes/routing',
        summary:
          'Read the shared routing rules this panel keeps on its selected nodes. rules is the list as edited, including disabled rules and comments. hash names the enabled rules: a node is in sync when its routingHash equals it and its routingError is empty.',
        responseSchema: 'SharedRouting',
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/routing',
        summary:
          'Replace the shared routing rules and the set of nodes that must hold them. The node sync job delivers the enabled rules to every selected node, retries nodes that are offline or refuse them, and removes the rules from nodes that left the set. On a node the rules run right after its stats rule and before its own rules. A rule cannot use inboundTag, and its outboundTag or balancerTag must exist on each selected node. Delivery needs an admin or node-admin token on the node; mTLS requires an explicit node-admin bearer token. Each node reports the outcome in routingHash and routingError.',
        body: '{\n  "rules": [\n    {\n      "type": "field",\n      "comment": "Block ads",\n      "domain": ["geosite:category-ads-all"],\n      "outboundTag": "blocked"\n    }\n  ],\n  "nodeIds": [1, 2]\n}',
        params: [
          {
            name: 'rules',
            in: 'body (json)',
            type: 'object[]',
            desc: 'Xray routing rules. At most 200 rules and 256 KiB. A rule with "enabled": false is kept here but not sent.',
          },
          {
            name: 'nodeIds',
            in: 'body (json)',
            type: 'integer[]',
            desc: 'IDs of the nodes that must hold the rules. Nodes left out lose them.',
          },
        ],
        responseSchema: 'SharedRouting',
      },
      {
        method: 'GET',
        path: '/panel/api/nodes/history/:id/:metric/:bucket',
        summary:
          'Aggregated metric history for a node — same shape as /server/history, scoped to one node.',
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Node ID.' },
          { name: 'metric', in: 'path', type: 'string', desc: 'cpu | mem | netUp | netDown.' },
          {
            name: 'bucket',
            in: 'path',
            type: 'number',
            desc: 'Bucket size in seconds. Allowed: 2, 5, 30, 60, 180, 360, 720, 1440, 2880, 10080.',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/nodes/pendingDeletes/:id',
        summary:
          'Read-only, keyset-paginated diagnostics for pending and quarantined client deletions on one directly enrolled node.',
        description:
          'Read-only POST using a JSON body so sensitive client email cursors stay out of URLs and HTTP request logs, and stored cursors of any length round-trip within the existing 10 MiB global request body limit. Admin session (with normal CSRF protection) or admin API token only (Cache-Control: no-store). Reads only the local pending-delete queue without triggering node RPCs, Xray inventory probes, or queue mutations. Deployment-controlled reverse proxies must not log request bodies for this route.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Directly enrolled node ID.' }],
        requestSchema: {
          type: 'object',
          properties: {
            afterEmail: {
              type: 'string',
              description:
                'Exclusive exact-email keyset cursor returned by the previous page (nextCursor).',
            },
            limit: {
              type: 'integer',
              minimum: 1,
              maximum: 100,
              default: 50,
              description: 'Maximum rows per page (1-100, default 50).',
            },
            includeSummary: {
              type: 'boolean',
              description:
                'Include aggregate counts by reason, oldest known queue timestamp, and earliest nominal retry eligibility (defaults to true on the first page and false on subsequent pages).',
            },
          },
        },
        body: JSON.stringify({ limit: 50, includeSummary: true }, null, 2),
        responseSchema: 'NodePendingDeletesPage',
      },
    ],
  },

  {
    id: 'hosts',
    title: 'Hosts',
    description:
      'Per-inbound override endpoints. Each enabled host renders one extra subscription link/proxy with its own address/port/TLS, superseding the legacy externalProxy array. All endpoints under /panel/api/hosts.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/hosts/list',
        summary:
          "List every host group, ordered by sort order, then remark, then group ID. A group's port is the one all its addresses share, or 0 when they differ; each address in hosts names its own port.",
        responseSchema: 'HostGroup',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/hosts/raw',
        summary:
          'List every host row with its numeric id, for id-based pickers such as the per-client host rule override.',
        responseSchema: 'Host',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/hosts/get/:groupId',
        summary: 'Fetch a single host group by Group ID.',
        params: [{ name: 'groupId', in: 'path', type: 'string', desc: 'Host Group ID.' }],
        responseSchema: 'HostGroup',
      },
      {
        method: 'GET',
        path: '/panel/api/hosts/byInbound/:inboundId',
        summary: "Fetch one inbound's hosts, grouped by host group.",
        params: [{ name: 'inboundId', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        responseSchema: 'HostGroup',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/hosts/tags',
        summary: 'Distinct, sorted set of tags used across all hosts.',
        response: '{\n  "success": true,\n  "obj": ["CDN", "EU", "FAST"]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/add',
        summary:
          'Create a host group on inbounds. Refused when groupId is given and already in use, or when vlessRoute is not a number from 0 to 65535.',
        description:
          'Once the host groups have a saved order, a group without a sortOrder goes last.',
        body: '{\n  "inboundIds": [1],\n  "remark": "cdn-front",\n  "hosts": ["cdn.example.com"],\n  "port": 8443,\n  "security": "same",\n  "tags": ["CDN"]\n}',
        responseSchema: 'Host',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/update/:groupId',
        summary: 'Replace a host group’s content.',
        params: [{ name: 'groupId', in: 'path', type: 'string', desc: 'Host Group ID.' }],
        body: '{\n  "inboundIds": [1],\n  "remark": "cdn-front",\n  "hosts": ["cdn.example.com"],\n  "port": 8443,\n  "security": "same",\n  "tags": ["CDN"]\n}',
        responseSchema: 'Host',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/del/:groupId',
        summary: 'Delete a host group.',
        params: [{ name: 'groupId', in: 'path', type: 'string', desc: 'Host Group ID.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/setEnable/:groupId',
        summary: 'Enable or disable a host group.',
        params: [{ name: 'groupId', in: 'path', type: 'string', desc: 'Host Group ID.' }],
        body: '{\n  "enable": true\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/reorder',
        summary:
          'Set host group sort order by the position of each groupId in the array. IDs must be unique and refer to existing groups; omitted groups follow in their previous order.',
        body: '{\n  "ids": ["abc-123", "def-456"]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/bulk/add',
        summary: 'Add a host group to inbounds (same as /add).',
        body: '{\n  "inboundIds": [1, 2],\n  "hosts": ["cdn.example.com", "cdn2.example.com:443"],\n  "remark": "Cloudflare CDN",\n  "port": 0,\n  "security": "same",\n  "isDisabled": false\n}',
        responseSchema: 'Host',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/bulk/setEnable',
        summary: 'Enable or disable many host groups in one call.',
        body: '{\n  "ids": ["abc-123", "def-456"],\n  "enable": false\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/hosts/bulk/del',
        summary: 'Delete many host groups in one call.',
        body: '{\n  "ids": ["abc-123", "def-456"]\n}',
      },
    ],
  },

  {
    id: 'reality-watch',
    title: 'REALITY watch',
    description:
      'Spare targets per REALITY inbound. Every 10 minutes the panel checks each watched target from this server; after 3 failed checks in a row, an inbound with auto switch on moves to the first spare that passes the same check and a real REALITY connection through a throwaway Xray server and client. Inbounds on nodes, and targets on this machine or the LAN (a bare port, a unix socket, a private address), are not checked.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/realityWatch/list',
        summary:
          'Status of every watched inbound: current target, spares, last check and the switch history.',
        responseSchema: 'RealityWatchStatus',
        responseSchemaArray: true,
      },
      {
        method: 'GET',
        path: '/panel/api/realityWatch/status/:id',
        summary: 'Status of one REALITY inbound.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        responseSchema: 'RealityWatchStatus',
      },
      {
        method: 'POST',
        path: '/panel/api/realityWatch/save/:id',
        summary:
          'Set the spare targets (host[:port], in order of preference, at most 10; the current target is dropped) and whether a dead target is replaced automatically.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        body: '{\n  "auto": true,\n  "spares": ["www.example.com:443"]\n}',
        responseSchema: 'RealityWatchStatus',
      },
      {
        method: 'POST',
        path: '/panel/api/realityWatch/switch/:id',
        summary:
          'Move the inbound to this target now and return its new status. Refused for a node inbound, or unless the target passes the server check and a real REALITY connection. Only target and serverNames change, plus any Hosts of this inbound that pin an old server name.',
        params: [{ name: 'id', in: 'path', type: 'number', desc: 'Inbound ID.' }],
        body: '{\n  "target": "www.example.com:443"\n}',
        responseSchema: 'RealityWatchStatus',
      },
      {
        method: 'POST',
        path: '/panel/api/realityWatch/test',
        summary:
          'Check a target from this server and through a real REALITY connection; feasible is false with a reason when either fails.',
        body: '{\n  "target": "www.example.com:443"\n}',
        responseSchema: 'RealityScanResult',
      },
    ],
  },

  {
    id: 'backup',
    title: 'Backup',
    description: 'Operations that interact with the configured Telegram bot.',
    endpoints: [
      {
        method: 'POST',
        path: '/panel/api/backuptotgbot',
        summary:
          'Send a fresh DB backup to every Telegram chat configured as an admin recipient. No body, no params.',
      },
    ],
  },

  {
    id: 'mcp',
    title: 'MCP',
    description:
      'Model Context Protocol endpoint for AI agents (Claude, Cursor, VS Code). Point an MCP client at this URL with an admin Bearer token; restricted token scopes are refused.',
    endpoints: [
      {
        method: 'POST',
        path: '/panel/api/mcp',
        summary:
          'Stateless streamable-HTTP MCP endpoint (JSON-RPC 2.0). Exposes panel tools for inbounds, clients, server, Xray, nodes, hosts and settings; each tool call runs the matching /panel/api route with the caller’s credentials. Off by default: answers 404 until the MCP server is enabled under Settings → Security → API Token.',
        params: [
          {
            name: 'toolsets',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Comma-separated tool groups to expose: inbounds, clients, server, panel. Omit for all. call_api and get_openapi_spec are always included.',
          },
        ],
        body: '{\n  "jsonrpc": "2.0",\n  "id": 1,\n  "method": "tools/list"\n}',
        responses: {
          '200': {
            description: 'JSON-RPC 2.0 response to the request.',
            content: { 'application/json': { schema: { type: 'object' } } },
          },
          '202': { description: 'Notification accepted. No body.' },
          '404': {
            description: 'The MCP server is disabled, or the request carried no credentials.',
          },
        },
      },
      {
        method: 'GET',
        path: '/panel/api/mcp',
        summary:
          'Always answers 405 Method Not Allowed. The MCP server is stateless and has no server-to-client event stream; MCP clients probe for one after initialize and take the 405 as "none offered".',
        responses: {
          '405': { description: 'No event stream is offered. The Allow header lists POST.' },
          '404': {
            description: 'The MCP server is disabled, or the request carried no credentials.',
          },
        },
      },
    ],
  },

  {
    id: 'settings',
    title: 'Settings',
    description:
      'Panel configuration and user credentials. All endpoints live under /panel/api/setting and require a logged-in session or Bearer token.',
    endpoints: [
      {
        method: 'POST',
        path: '/panel/api/setting/all',
        summary:
          'Return every panel setting: web server, Telegram bot, subscription, security, LDAP. The full JSON blob that the Settings page edits.',
        response:
          '{\n  "success": true,\n  "obj": {\n    "webPort": 2053,\n    "webCertFile": "",\n    "webKeyFile": "",\n    "webBasePath": "/",\n    "subPort": 10882,\n    "subPath": "/sub/",\n    "subClashAutoDetect": false,\n    "subClashUserAgentRegex": "",\n    "subJsonEnable": false,\n    "subJsonAutoDetect": false,\n    "subJsonAlwaysArray": false,\n    "subJsonUserAgentRegex": "",\n    "subJsonPath": "/json/",\n    "subJsonURI": "https://sub.example.com/json/",\n    "subClashEnable": true,\n    "subClashPath": "/clash/",\n    "subClashURI": "https://sub.example.com/clash/",\n    "tgBotEnable": false,\n    "tgBotToken": "",\n    ...\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/defaultSettings',
        summary:
          'Return the computed default settings based on the request host. Useful to preview what a fresh install would use.',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/factoryDefaults',
        summary:
          'Return the shipped (factory) default value per browser-safe setting key, so clients can tell a stored value apart from the default it would fall back to. Per-install material (secret, panelGuid, mTLS keys) and credential fields are never included.',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/update',
        summary:
          'Persist every setting at once. The body mirrors the shape returned by /all. Invalid values (bad ports, missing cert pairs, etc.) are rejected before write.',
        body: '{\n  "webPort": 2053,\n  "webBasePath": "/",\n  "subPort": 10882,\n  "subPath": "/sub/",\n  "subClashAutoDetect": false,\n  "subClashUserAgentRegex": "",\n  "subJsonEnable": false,\n  "subJsonAutoDetect": false,\n  "subJsonAlwaysArray": false,\n  "subJsonUserAgentRegex": "",\n  "subJsonPath": "/json/",\n  "subJsonURI": "https://sub.example.com/json/",\n  "subClashEnable": true,\n  "subClashPath": "/clash/",\n  "subClashURI": "https://sub.example.com/clash/",\n  "tgBotEnable": false,\n  ...\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/validateRegex',
        summary:
          'Validate any regular expression with the backend Go RE2 compiler without saving it.',
        body: '{\n  "regex": "(?m)^general-purpose$"\n}',
        response: '{\n  "success": true,\n  "msg": ""\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/rift/regenerateKey',
        summary:
          'Generate and persist a fresh Ed25519 signing keypair for RIFT1 sealed subscription envelopes, returning the base64url public key.',
        responseSchema: 'RiftRegenerateKeyResult',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/rift/regenerateAuthSecret',
        summary:
          'Generate and persist a fresh 16-byte authentication secret for X-Rift-Key-Auth header verification.',
        responseSchema: 'RiftRegenerateAuthSecretResult',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/rift/preview',
        summary:
          'Validate draft Rift settings and preview the exact HTTP headers, resolved config delivery mode, and compact JSON payload size without saving.',
        body: '{\n  "subRiftAutoDetect": true,\n  "subRiftConfigDelivery": "auto"\n}',
        responseSchema: 'RiftPreviewResult',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/rift/importRouting',
        summary:
          'Import and convert a Happ JSON, happ://routing deeplink, Clash YAML, Rift RemoteConfig JSON, or public HTTPS URL into Rift routing and DNS rules.',
        body: '{\n  "source": "https://example.com/routing.json"\n}',
        responseSchema: 'ImportResult',
      },
      {
        method: 'GET',
        path: '/panel/api/setting/rift/nodeSuggestions',
        summary:
          'Return global enabled panel inbound remarks, inbound externalProxy remarks, and visible host remarks for the Rift proxy-group node picker.',
        responseObjectSchema: {
          type: 'array',
          items: { type: 'string' },
          example: ['DE-Main', 'NL-Backup'],
        },
      },
      {
        method: 'POST',
        path: '/panel/api/setting/updateUser',
        summary:
          'Change the panel admin username and password. Requires the current credentials for verification. The session is refreshed with the new values on success.',
        params: [
          { name: 'oldUsername', in: 'body', type: 'string', desc: 'Current admin username.' },
          { name: 'oldPassword', in: 'body', type: 'string', desc: 'Current admin password.' },
          { name: 'newUsername', in: 'body', type: 'string', desc: 'Desired new username.' },
          { name: 'newPassword', in: 'body', type: 'string', desc: 'Desired new password.' },
        ],
        body: '{\n  "oldUsername": "admin",\n  "oldPassword": "admin",\n  "newUsername": "newadmin",\n  "newPassword": "newpass"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/restartPanel',
        summary:
          'Restart the entire 3x-ui process after a 3-second grace period. The connection drops immediately; the panel comes back online ~5-10 seconds later.',
        description:
          'The answer names the listener that took the call (port, tls) and the one the restarted panel opens (nextPort, nextTls), with XUI_PORT and an unloadable certificate pair already applied. A client reaching the panel through a proxy or a port mapping compares port and tls with the address it used, and follows a change only where they match.',
        responseSchema: 'PanelRestart',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/testSmtp',
        summary:
          'Test SMTP connection with stage-by-stage reporting (connect, auth, send). Returns structured result with stage and message.',
        response:
          '{\n  "success": true,\n  "stage": "send",\n  "msg": "Test email sent successfully"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/testTgBot',
        summary: 'Test Telegram bot connection by sending a test message to the configured chat.',
        response: '{\n  "success": true,\n  "msg": "Test message sent to Telegram"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/tgBotCapabilities',
        summary:
          'Report what the configured bot can do. Inline mode is a BotFather switch, so the panel warns when it is off.',
        responseSchema: 'TgBotCapabilities',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/testDiscord',
        summary: 'Test Discord bot connection by sending a test embed to the configured channel.',
        response: '{\n  "success": true,\n  "msg": "Test notification sent successfully"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/testWechat',
        summary:
          'Send a text test notification using the saved WeChat destination. Supports WeCom group robots and compatible personal WeChat webhook gateways. Requires WeChat notifications to be enabled.',
      },
      {
        method: 'GET',
        path: '/panel/api/setting/getDefaultJsonConfig',
        summary:
          'Return the built-in default Xray JSON config template that ships with this panel version.',
      },
    ],
  },

  {
    id: 'api-tokens',
    title: 'API Tokens',
    description:
      'Manage scoped Bearer tokens for programmatic auth. admin grants the full panel API; monitor is read-only for status and metrics; node-sync manages node configuration without panel updates; node-admin adds panel self-update and shared routing rules from a master to node-sync. Tokens may expire and are stored as SHA-256 hashes. The plaintext is returned only once at creation.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/setting/apiTokens',
        summary:
          'List every API token, enabled or not. The token value is never returned — only metadata.',
        response:
          '{\n  "success": true,\n  "obj": [\n    {\n      "id": 1,\n      "name": "central-panel-a",\n      "enabled": true,\n      "createdAt": 1736000000,\n      "scope": "node-admin",\n      "expiresAt": 0\n    }\n  ]\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/apiTokens/create',
        summary:
          'Mint a scoped API token. The server-generated plaintext is returned only once and stored as a hash.',
        params: [
          {
            name: 'name',
            in: 'body',
            type: 'string',
            desc: 'Human-readable label, e.g. "central-panel-a".',
          },
          {
            name: 'scope',
            in: 'body',
            type: 'string',
            desc: 'admin (default), monitor, node-sync, or node-admin. node-admin inherits node-sync and may also start a panel update and accept routing rules from a master.',
            enum: ['admin', 'monitor', 'node-sync', 'node-admin'],
            optional: true,
          },
          {
            name: 'expiresAt',
            in: 'body',
            type: 'number',
            desc: 'Future Unix milliseconds, or 0 for no expiry.',
            optional: true,
          },
        ],
        body: '{\n  "name": "central-panel-a",\n  "scope": "node-admin",\n  "expiresAt": 1798761600000\n}',
        responseSchema: 'ApiTokenView',
        errorResponse:
          '{\n  "success": false,\n  "msg": "a token with that name already exists"\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/apiTokens/delete/:id',
        summary:
          'Permanently delete a token. Any caller using it stops authenticating immediately.',
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Token row ID.' },
          {
            name: 'expectedScope',
            in: 'body',
            type: 'string',
            desc: 'Stored scope expected by the operator.',
          },
        ],
        body: '{\n  "expectedScope": "node-sync"\n}',
        response: '{\n  "success": true\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/setting/apiTokens/setEnabled/:id',
        summary:
          'Toggle a token enabled/disabled without deleting it. Disabled tokens are rejected by checkAPIAuth on the next request.',
        params: [
          { name: 'id', in: 'path', type: 'number', desc: 'Token row ID.' },
          { name: 'enabled', in: 'body', type: 'boolean', desc: 'New enabled state.' },
          {
            name: 'expectedScope',
            in: 'body',
            type: 'string',
            desc: 'Stored scope expected by the operator.',
          },
        ],
        body: '{\n  "enabled": false,\n  "expectedScope": "node-sync"\n}',
        response: '{\n  "success": true\n}',
      },
    ],
  },

  {
    id: 'xray-settings',
    title: 'Xray Settings',
    description:
      'Xray configuration template, outbound management, Warp/Nord/PIA integration, and config testing. All endpoints under /panel/api/xray.',
    endpoints: [
      {
        method: 'POST',
        path: '/panel/api/xray/',
        summary:
          'Return the Xray config template, available inbound tags, client reverse tags, and the configured outbound test URL. `obj` is one JSON string that holds them all.',
        response:
          '{\n  "success": true,\n  "obj": "{\\"xraySetting\\":{\\"outbounds\\":[{\\"tag\\":\\"direct\\",\\"protocol\\":\\"freedom\\"}]},\\"inboundTags\\":[\\"in-443-tcp\\"],\\"clientReverseTags\\":[],\\"outboundTestUrl\\":\\"https://www.google.com/generate_204\\"}"\n}',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/getDefaultJsonConfig',
        summary:
          'Return the built-in default Xray config shipped with the panel (identical to /panel/api/setting/getDefaultJsonConfig).',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/getOutboundsTraffic',
        summary:
          'Return traffic statistics for every outbound. Each outbound shows up/down/total counters.',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/getXrayResult',
        summary:
          'Return the most recent Xray process stdout/stderr output. Useful to check for startup errors or runtime warnings.',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/update',
        summary:
          'Save the Xray JSON config template and optionally the outbound test URL. Both are sent as form fields.',
        params: [
          {
            name: 'xraySetting',
            in: 'body (form)',
            type: 'string',
            desc: 'Full Xray JSON config template.',
          },
          {
            name: 'outboundTestUrl',
            in: 'body (form)',
            type: 'string',
            desc: 'URL used for outbound reachability tests. Defaults to https://www.google.com/generate_204.',
            optional: true,
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/warp/:action',
        summary: 'Manage Cloudflare Warp integration. The action parameter selects the operation.',
        params: [
          {
            name: 'action',
            in: 'path',
            type: 'string',
            desc: 'data — return Warp stats. del — delete Warp data. config — return current config. reg — register (sends keys). regMasque — register a separate device enrolled for MASQUE and return its warp key pair, addresses and endpoint. changeIp — rotate the endpoint. license — set a Warp+ key. interval — set automatic rotation in days.',
          },
          {
            name: 'privateKey',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=reg.',
            optional: true,
          },
          {
            name: 'publicKey',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=reg.',
            optional: true,
          },
          {
            name: 'license',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=license.',
            optional: true,
          },
          {
            name: 'interval',
            in: 'body (form)',
            type: 'integer',
            desc: 'Non-negative days between automatic rotations. Required when action=interval; 0 disables rotation.',
            optional: true,
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/nord/:action',
        summary: 'Manage NordVPN integration. The action parameter selects the operation.',
        params: [
          {
            name: 'action',
            in: 'path',
            type: 'string',
            desc: 'countries — list available countries. servers — list servers in a country (sends countryId). reg — get NordVPN credentials (sends token). setKey — store NordVPN API key (sends key). data — return current NordVPN connection data. del — delete NordVPN data.',
          },
          {
            name: 'countryId',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=servers.',
            optional: true,
          },
          {
            name: 'token',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=reg.',
            optional: true,
          },
          {
            name: 'key',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=setKey.',
            optional: true,
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/pia/:action',
        summary: 'Manage PIA WireGuard integration. The action parameter selects the operation.',
        params: [
          {
            name: 'action',
            in: 'path',
            type: 'string',
            desc: 'countries — list available countries from the signed PIA server list. servers — list regions and WireGuard servers in a country (sends countryCode). reg — sign in with a PIA username and password (sends username, password, optional autoRenew default false); only when autoRenew=true and NODE_TOKEN_ENCRYPTION is enabled is the password stored encrypted so expiring 24h tokens renew automatically. data — return the signed-in account hint, autoRenew, and encryptionEnabled, renewing an expiring token first when enabled. disableRenewal — erase the stored PIA password while keeping the current token. del — delete stored PIA credentials. addKey — register a WireGuard key with the selected server (sends hostname) and return fields to build the outbound; a token rejected by PIA is renewed and retried once when autoRenew is enabled.',
          },
          {
            name: 'username',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=reg.',
            optional: true,
          },
          {
            name: 'password',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=reg.',
            optional: true,
          },
          {
            name: 'autoRenew',
            in: 'body (form)',
            type: 'boolean',
            desc: 'Optional when action=reg (default false): store the PIA password encrypted with NODE_TOKEN_ENCRYPTION so expiring 24h tokens renew automatically.',
            optional: true,
          },
          {
            name: 'countryCode',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=servers.',
            optional: true,
          },
          {
            name: 'hostname',
            in: 'body (form)',
            type: 'string',
            desc: 'Required when action=addKey.',
            optional: true,
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/openvpnPreflight',
        summary:
          'Inspect and validate one managed OpenVPN profile without saving it or opening a tunnel. The report contains redacted findings. Save validates the profile again.',
        requestSchema: {
          type: 'object',
          additionalProperties: false,
          required: ['profile'],
          properties: {
            profile: {
              type: 'string',
              description: 'Complete UTF-8 .ovpn profile, up to 128 KiB.',
            },
            username: {
              type: 'string',
              description: 'Separate OpenVPN username, up to 255 bytes.',
            },
            password: {
              type: 'string',
              writeOnly: true,
              description: 'Separate OpenVPN password, up to 255 bytes.',
            },
            serverName: {
              type: 'string',
              description:
                'Optional server certificate common name for raw-IP profiles without verify-x509-name or IP SAN.',
            },
            profileMode: {
              type: 'string',
              enum: ['', 'expressvpn-manual'],
              default: '',
              deprecated: true,
              description: 'Deprecated. Compatibility hints are enabled automatically.',
            },
            disabled: {
              type: 'boolean',
              description: 'Stored outbound state, ignored by preflight.',
            },
          },
        },
        responseSchema: 'OpenVPNPreflightReport',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/reconnectOpenVPN',
        summary: 'Reconnect an applied, panel-managed OpenVPN outbound by tag.',
        params: [
          {
            name: 'tag',
            in: 'body (form)',
            type: 'string',
            desc: 'Existing managed outbound tag.',
          },
        ],
        body: 'tag=openvpn-de-01',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/openvpnStatus',
        summary: 'Read sanitized runtime status by tag for applied local OpenVPN outbounds.',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/resetOutboundsTraffic',
        summary: 'Reset traffic counters for a specific outbound by tag.',
        params: [
          {
            name: 'tag',
            in: 'body (form)',
            type: 'string',
            desc: 'Outbound tag to reset (e.g. "proxy", "direct").',
          },
        ],
        body: 'tag=proxy',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/parseOutboundLink',
        summary: 'Parse a share link into an outbound without saving it.',
        description:
          'Accepts vmess://, vless://, trojan://, ss://, hysteria2:// (hy2://), wireguard:// (wg://), masque:// and AmneziaWG vpn:// links and returns the outbound object the Xray template stores. Outbound subscriptions and client external links are read by the same parser. Used by the outbound form’s link import, and by the client form to check external links before it saves anything.',
        params: [
          {
            name: 'link',
            in: 'body (form)',
            type: 'string',
            desc: 'The share link to parse (required).',
            minLength: 1,
          },
          {
            name: 'includeProxy',
            in: 'body (form)',
            type: 'boolean',
            desc: 'Also accept socks5://, socks5h:// and http:// proxy URLs, as the outbound form’s import does. Client external links and subscriptions never take them. Default false.',
            optional: true,
            defaultValue: false,
          },
        ],
        body: 'link=trojan%3A%2F%2Fsecret%40example.com%3A443%3Fsecurity%3Dtls%26sni%3Dexample.com%23edge',
        responseObjectSchema: { type: 'object', additionalProperties: true },
        response:
          '{\n  "success": true,\n  "obj": {\n    "protocol": "trojan",\n    "tag": "edge",\n    "settings": { "address": "example.com", "port": 443, "password": "secret" },\n    "streamSettings": {\n      "network": "tcp",\n      "security": "tls",\n      "tcpSettings": { "header": { "type": "none" } },\n      "tlsSettings": { "serverName": "example.com", "alpn": [], "fingerprint": "", "echConfigList": "", "verifyPeerCertByName": "", "pinnedPeerCertSha256": "" }\n    }\n  }\n}',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/testOutbound',
        summary:
          'Test an outbound configuration. Sends the outbound JSON (required), optionally all outbounds (to resolve sockopt.dialerProxy dependencies), and a mode flag. Testing a WireGuard outbound, or one that dials or resolves names through it, opens a second tunnel with the same key, which can stall the running one for about 15 seconds.',
        params: [
          {
            name: 'outbound',
            in: 'body (form)',
            type: 'string',
            desc: 'JSON-encoded single outbound to test (required).',
          },
          {
            name: 'allOutbounds',
            in: 'body (form)',
            type: 'string',
            desc: 'JSON array of all outbounds — used to resolve dialerProxy chains.',
            optional: true,
          },
          {
            name: 'mode',
            in: 'body (form)',
            type: 'string',
            desc: '"tcp" for a fast dial-only probe (parallel-safe), "real" for a real-delay probe whose delay is the full request time including tunnel establishment. Default/empty uses a full HTTP probe reporting the warm per-request round-trip. Both HTTP variants run through a temp xray instance.',
            optional: true,
          },
        ],
        body: 'outbound={"protocol":"freedom","settings":{}}&mode=tcp',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/testOutbounds',
        summary:
          'Test a batch of outbounds (max 50) through one shared temp xray instance. Returns an array of results in input order, each with the outbound tag, delay, HTTP status and a connect/TLS/TTFB timing breakdown. Testing a WireGuard outbound, or one that dials or resolves names through it, opens a second tunnel with the same key, which can stall the running one for about 15 seconds.',
        params: [
          {
            name: 'outbounds',
            in: 'body (form)',
            type: 'string',
            desc: 'JSON array of outbound configs to test (required).',
          },
          {
            name: 'allOutbounds',
            in: 'body (form)',
            type: 'string',
            desc: 'JSON array of all outbounds — used to resolve dialerProxy chains.',
            optional: true,
          },
          {
            name: 'mode',
            in: 'body (form)',
            type: 'string',
            desc: '"tcp" for fast dial-only probes (UDP-transport outbounds are still probed over HTTP), "real" for real-delay probes whose delay is the full request time including tunnel establishment. Default/empty routes an HTTP request through each outbound and reports the warm per-request round-trip.',
            optional: true,
          },
        ],
        body: 'outbounds=[{"tag":"direct","protocol":"freedom","settings":{}}]&mode=http',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/balancerStatus',
        summary:
          'Live state of routing balancers in the running core (RoutingService.GetBalancerInfo): current override and the targets the strategy prefers. Returns a map keyed by balancer tag.',
        params: [
          {
            name: 'tags',
            in: 'body (form)',
            type: 'string',
            desc: 'Comma-separated balancer tags to query (e.g. "b1,b2").',
          },
        ],
        body: 'tags=b1,b2',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/balancerOverride',
        summary:
          'Force a balancer in the running core to always pick one outbound (RoutingService.OverrideBalancerTarget). Applied live without a restart and kept across config saves; cleared when Xray restarts or the target outbound is removed.',
        params: [
          { name: 'tag', in: 'body (form)', type: 'string', desc: 'Balancer tag (required).' },
          {
            name: 'target',
            in: 'body (form)',
            type: 'string',
            desc: 'Outbound tag to force; it must exist in the running config. Empty clears the override and returns control to the strategy.',
            optional: true,
          },
        ],
        body: 'tag=b1&target=proxy',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/masterRouting',
        summary:
          'List the routing rules that master panels sent to this panel, one entry per master. They run right after the stats rule and before the rules of the Xray template.',
        responseSchema: 'MasterRouting',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/xray/masterRouting',
        summary:
          'Internal node protocol. Make this panel hold exactly the given routing rules for one master; an empty list removes them. The rules are stored only when every outboundTag or balancerTag exists here and the installed Xray accepts them; otherwise success is false and msg is the reason. Repeating the same rules changes nothing. Requires an admin or node-admin token; over mTLS only node-admin counts.',
        body: '{\n  "masterGuid": "6f0c2f0e-8a52-4b0e-9d5e-3f1c2a7b9e10",\n  "rules": [\n    {\n      "type": "field",\n      "domain": ["geosite:category-ads-all"],\n      "outboundTag": "blocked"\n    }\n  ]\n}',
        params: [
          {
            name: 'masterGuid',
            in: 'body (json)',
            type: 'string',
            desc: 'panelGuid of the master that owns these rules.',
          },
          {
            name: 'rules',
            in: 'body (json)',
            type: 'object[]',
            desc: 'Xray routing rules without inboundTag. At most 200 rules and 256 KiB.',
          },
        ],
        responseSchema: 'MasterRoutingAck',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/masterRouting/remove',
        summary:
          'Remove the routing rules one master sent to this panel. A master that still selects this panel sends them again within a few minutes.',
        params: [
          {
            name: 'masterGuid',
            in: 'body (form)',
            type: 'string',
            desc: 'panelGuid of the master whose rules are removed.',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/routeTest',
        summary:
          'Ask the running core which outbound its router would pick for a synthetic connection (RoutingService.TestRoute). No traffic is sent.',
        bodyRequiredOneOf: ['domain', 'ip'],
        params: [
          {
            name: 'domain',
            in: 'body (form)',
            type: 'string',
            desc: 'Target domain. Either domain or ip is required.',
            optional: true,
            minLength: 1,
          },
          {
            name: 'ip',
            in: 'body (form)',
            type: 'string',
            desc: 'Target IP. Either domain or ip is required.',
            optional: true,
            minLength: 1,
          },
          {
            name: 'port',
            in: 'body (form)',
            type: 'number',
            desc: 'Target port (optional).',
            optional: true,
          },
          {
            name: 'network',
            in: 'body (form)',
            type: 'string',
            desc: '"tcp" (default) or "udp".',
            optional: true,
          },
          {
            name: 'inboundTag',
            in: 'body (form)',
            type: 'string',
            desc: 'Simulate arrival on this inbound (optional).',
            optional: true,
          },
          {
            name: 'protocol',
            in: 'body (form)',
            type: 'string',
            desc: 'Sniffed protocol such as http, tls, bittorrent (optional).',
            optional: true,
          },
          {
            name: 'email',
            in: 'body (form)',
            type: 'string',
            desc: 'User attribution for user-based rules (optional).',
            optional: true,
          },
        ],
        body: 'domain=example.com&port=443&network=tcp',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/geodata/files',
        summary:
          'List the geo databases (.dat files) in the Xray asset folder, with the layout detected from their contents, size, modification time and category count. A database that fails to parse is still listed, with the reason in "error". "caseInsensitive" is true when the server opens the file whatever letter case its name is typed in, as on Windows.',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/geodata/categories',
        summary:
          'One page of a database\'s categories, each with its entry count and the attributes its domains carry (e.g. "ads", "cn").',
        params: [
          {
            name: 'file',
            in: 'query',
            type: 'string',
            desc: 'Database file name inside the asset folder, e.g. geosite.dat (required).',
          },
          {
            name: 'q',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Case-insensitive substring filter on the category code.',
          },
          {
            name: 'offset',
            in: 'query',
            type: 'integer',
            optional: true,
            desc: 'Rows to skip. Defaults to 0.',
          },
          {
            name: 'limit',
            in: 'query',
            type: 'integer',
            optional: true,
            desc: 'Rows to return, capped at 500. Omit it to return every category — the index is small and the panel filters it client-side.',
          },
        ],
      },
      {
        method: 'GET',
        path: '/panel/api/xray/geodata/entries',
        summary:
          'One page of the rules inside a category — domain rules typed as domain/full/keyword/regexp for geosite databases, CIDRs for geoip ones.',
        params: [
          {
            name: 'file',
            in: 'query',
            type: 'string',
            desc: 'Database file name inside the asset folder (required).',
          },
          {
            name: 'code',
            in: 'query',
            type: 'string',
            desc: 'Category code, case-insensitive, e.g. google (required).',
          },
          {
            name: 'q',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Case-insensitive substring filter on the rule value.',
          },
          {
            name: 'offset',
            in: 'query',
            type: 'integer',
            optional: true,
            desc: 'Rows to skip. Defaults to 0.',
          },
          {
            name: 'limit',
            in: 'query',
            type: 'integer',
            optional: true,
            desc: 'Rows to return, capped at 500. Defaults to the cap.',
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/geodata/validate',
        summary:
          'Check routing tokens against the databases on disk and return only the ones that do not resolve. Plain domains and CIDRs are ignored. Each issue carries a reason: syntax, fileMissing or categoryMissing.',
        params: [
          {
            name: 'tokens',
            in: 'body (form)',
            type: 'string',
            desc: 'Comma-separated routing tokens, e.g. "geosite:google,geosite:blabla". Max 500 per request.',
          },
          {
            name: 'kind',
            in: 'body (form)',
            type: 'string',
            desc: '"ip" to parse the tokens as IP rules (geoip:, ext-ip:, leading !). Anything else parses them as domain rules (geosite:, ext-site:).',
            optional: true,
          },
        ],
        body: 'kind=domain&tokens=geosite:google,geosite:blabla',
      },
      {
        method: 'GET',
        path: '/panel/api/xray/outbound-subs',
        summary:
          'List all outbound subscriptions (remote URLs that supply additional outbounds), in the order they are merged into the config.',
      },
      {
        method: 'POST',
        path: '/panel/api/xray/outbound-subs',
        summary:
          'Create an outbound subscription. The URL is fetched, parsed into outbounds with stable tags, and merged additively into the running Xray config.',
        params: outboundSubscriptionBodyParams,
      },
      {
        method: 'POST',
        path: '/panel/api/xray/outbound-subs/:id',
        summary:
          'Update an existing outbound subscription by id. Accepts the same form fields as create.',
        params: [
          { name: 'id', in: 'path', type: 'integer', desc: 'Subscription id.' },
          ...outboundSubscriptionBodyParams,
        ],
      },
      {
        method: 'DELETE',
        path: '/panel/api/xray/outbound-subs/:id',
        summary: 'Delete an outbound subscription by id.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Subscription id.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/outbound-subs/:id/del',
        summary:
          'Delete an outbound subscription by id (POST alias of DELETE for clients that cannot send DELETE).',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Subscription id.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/outbound-subs/:id/refresh',
        summary:
          'Force an immediate re-fetch of the subscription and return the parsed outbounds. Signals Xray to reload.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Subscription id.' }],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/outbound-subs/:id/move',
        summary:
          'Reorder a subscription one step up or down in priority (controls its position in the merged outbounds).',
        params: [
          { name: 'id', in: 'path', type: 'integer', desc: 'Subscription id.' },
          {
            name: 'dir',
            in: 'body (form)',
            type: 'string',
            desc: '"up" to raise priority, anything else to lower it.',
            optional: true,
          },
        ],
      },
      {
        method: 'POST',
        path: '/panel/api/xray/outbound-subs/parse',
        summary:
          'Preview a subscription URL: fetch and parse it into outbounds without persisting anything.',
        params: [
          {
            name: 'url',
            in: 'body (form)',
            type: 'string',
            desc: 'Subscription URL to preview (required).',
          },
          {
            name: 'userAgent',
            in: 'body (form)',
            type: 'string',
            desc: 'Custom User-Agent sent while fetching the preview.',
            optional: true,
          },
          {
            name: 'allowPrivate',
            in: 'body (form)',
            type: 'boolean',
            desc: 'Allow a private/internal/loopback URL. Default false.',
            optional: true,
          },
          {
            name: 'allowInsecure',
            in: 'body (form)',
            type: 'boolean',
            desc: 'Skip TLS certificate verification. Default false.',
            optional: true,
          },
        ],
      },
    ],
  },

  {
    id: 'sub-balancers',
    title: 'Subscription Balancers',
    description:
      'Client-side balancers for the JSON subscription: each enabled balancer is emitted as one extra config document whose members are the proxy outbounds of the selected inbounds (routing.balancers + burstObservatory). Managed in Settings → Sub Balancers.',
    endpoints: [
      {
        method: 'GET',
        path: '/panel/api/sub-balancers',
        summary: 'List all subscription balancers in sort order, with problems[] advisories.',
        description:
          'Each balancer carries a problems[] array of diagnostic advisories: unknown_inbound, disabled_inbound, json_incapable_protocol, inbound_without_clients, hosts_excluded_from_json, no_members, invalid_observatory_destination, invalid_observatory_interval, invalid_observatory_sampling, invalid_observatory_timing. Advisories never change the emitted config — a balancer with no resolvable member is still omitted from the JSON subscription. sort_order asc, id asc.',
        responseSchema: 'SubBalancerWithProblems',
        responseSchemaArray: true,
      },
      {
        method: 'POST',
        path: '/panel/api/sub-balancers',
        summary:
          'Create a subscription balancer. It appears in the JSON subscription of every client that sits on at least one selected inbound.',
        params: subBalancerBodyParams,
        responseSchema: 'SubBalancer',
      },
      {
        method: 'POST',
        path: '/panel/api/sub-balancers/:id',
        summary:
          'Update a balancer by id. Accepts the same form fields as create (full-row update); omitting memberWeights or observatory clears their stored values, while omitting enabled keeps its current value.',
        params: [
          { name: 'id', in: 'path', type: 'integer', desc: 'Balancer id.' },
          ...subBalancerBodyParams,
        ],
        responseSchema: 'SubBalancer',
      },
      {
        method: 'DELETE',
        path: '/panel/api/sub-balancers/:id',
        summary: 'Delete a balancer by id.',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Balancer id.' }],
        responseSchema: 'SubBalancer',
      },
      {
        method: 'POST',
        path: '/panel/api/sub-balancers/:id/del',
        summary:
          'Delete a balancer by id (POST alias of DELETE for clients that cannot send DELETE).',
        params: [{ name: 'id', in: 'path', type: 'integer', desc: 'Balancer id.' }],
        responseSchema: 'SubBalancer',
      },
    ],
  },

  {
    id: 'subscription',
    title: 'Subscription Server',
    description:
      'A separate HTTP/HTTPS server that serves proxy subscription links (standard, JSON, and Clash) to clients. The server listens on its own port (default 2096) and is configured in Settings → Subscription. Fresh panels generate random path prefixes for each format; all paths remain configurable. Every subscription endpoint sets response headers for client apps to read traffic/expiry info.',
    subHeader: [
      {
        name: 'Subscription-Userinfo',
        desc: 'Traffic and expiry: <code>upload=N; download=N; total=N; expire=TS</code>',
      },
      { name: 'Profile-Title', desc: 'Base64-encoded subscription display name' },
      { name: 'Profile-Web-Page-Url', desc: 'Link to the subscription info page' },
      { name: 'Support-Url', desc: 'Support contact URL configured in settings' },
      {
        name: 'Profile-Update-Interval',
        desc: 'Suggested polling interval in minutes (e.g. <code>10</code>)',
      },
      { name: 'Announce', desc: 'Base64-encoded announcement string' },
      {
        name: 'Routing-Enable',
        desc: '<code>true</code> or <code>false</code> — whether routing rules are included',
      },
      {
        name: 'Routing',
        desc: 'Global routing rules for client apps that support them (e.g. Happ)',
      },
    ],
    endpoints: [
      {
        method: 'GET',
        path: '/{subPath}:subid',
        summary:
          'Return base64-encoded subscription links for all enabled clients matching the subscription ID. When the request has an Accept: text/html header or ?html=1, renders a styled info page instead. With ?format=info, returns the page view-model as JSON (traffic, expiry, online status; no links) for live polling. The path prefix is configured by subPath.',
        params: [
          { name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' },
          {
            name: 'format',
            in: 'query',
            type: 'string',
            optional: true,
            desc: 'Set to "info" to get the subscription status view-model as JSON instead of the links.',
          },
        ],
      },
      {
        method: 'HEAD',
        path: '/{subPath}:subid',
        summary:
          'Return the same status and subscription metadata headers as GET without a response body.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
        responses: subscriptionHeadResponses,
      },
      {
        method: 'GET',
        path: '/{subPath}:subid/hwid-status',
        summary:
          'Return aggregate HWID device-slot usage for the subscription: whether an HWID limit is active, the limit, how many devices are registered and how many slots remain. Read-only — it never registers a device, so asking does not consume a slot. Counters only: no HWID value, email or device metadata. The path prefix is configured by subPath.',
        description:
          'Responds with the bare HwidSlotStatus object, not the <code>{success,msg,obj}</code> panel envelope, like the other subscription-server routes. With no HWID limit configured, <code>active</code> is false and every counter is 0.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
        responses: {
          '200': {
            description: 'Device-slot counters for the subscription.',
            content: {
              'application/json': { schema: { $ref: '#/components/schemas/HwidSlotStatus' } },
            },
          },
          ...hwidStatusErrorResponses,
        },
      },
      {
        method: 'HEAD',
        path: '/{subPath}:subid/hwid-status',
        summary:
          'Return the HWID device-slot status code and headers as GET without a response body.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
        responses: {
          '200': { description: 'Headers match GET; no response body.' },
          ...hwidStatusErrorResponses,
        },
      },
      {
        method: 'GET',
        path: '/{jsonPath}:subid',
        summary:
          'Return subscription as a JSON array of proxy configs (one per enabled client). Only when JSON subscription is enabled in settings. The path prefix is configured by subJsonPath.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
      },
      {
        method: 'HEAD',
        path: '/{jsonPath}:subid',
        summary:
          'Return the JSON subscription status and metadata headers without a body. Registered only when JSON subscriptions are enabled.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
        responses: subscriptionHeadResponses,
      },
      {
        method: 'GET',
        path: '/{clashPath}:subid',
        summary:
          'Return subscription as a Clash/Mihomo-compatible YAML config, including configured global Clash routing rules. Only when Clash subscription is enabled in settings. The path prefix is configured by subClashPath.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
      },
      {
        method: 'HEAD',
        path: '/{clashPath}:subid',
        summary:
          'Return the Clash subscription status and metadata headers without a body. Registered only when Clash subscriptions are enabled.',
        params: [{ name: 'subid', in: 'path', type: 'string', desc: 'Client subscription ID.' }],
        responses: subscriptionHeadResponses,
      },
    ],
  },

  {
    id: 'websocket',
    title: 'WebSocket',
    description:
      'Real-time status updates via WebSocket. Connect once at <code>ws://<panel>/ws</code> to receive a stream of JSON messages without polling. Requires an authenticated session cookie (Bearer token auth is not supported). Each message has a <code>type</code> field that identifies the payload shape.',
    endpoints: [
      {
        method: 'GET',
        path: '/ws',
        summary:
          'Upgrade an HTTP connection to a WebSocket. Requires an authenticated session cookie (Bearer token auth is not supported here). Returns 101 Switching Protocols on success. The server then pushes JSON messages described below.',
        responses: {
          '101': { description: 'Switching Protocols. WebSocket messages use WebSocketEnvelope.' },
          '401': { description: 'No authenticated panel session cookie.' },
        },
        security: [{ cookieAuth: [] }],
      },
    ],
  },
];
