import { z } from 'zod';

import { Base64 } from '@/utils';

import { KCP_HEADER_TYPE_TO_MASK } from './mkcp-legacy-mask';
import { normalizeUdpHop, upgradeLegacyUdpHop } from './udphop-mask';
import { upgradeLegacyXdnsMasks } from './xdns-mask';

// Focused share-link parser for the OutboundFormModal's link-import
// helper. Each parser returns a wire-shape outbound record (the same
// shape OutboundsTab.tsx stores in templateSettings.outbounds[]) or
// null when the input doesn't match.
//
// Scope: address + port + auth + remark, plus the network/security
// fields the common vmess:// / vless:// links carry as query params.
// XHTTP advanced fields (xPaddingBytes, scMaxEachPostBytes,
// scMinPostsIntervalMs, uplinkChunkSize, noGRPCHeader) round-trip when
// present in either the JSON or URL params. xmux and downloadSettings
// round-trip through the `extra` JSON blob. reality shortIds, padding
// obfs key/header/placement, hysteria udphop are still left
// to the user to fill in after import — the legacy Outbound.fromLink
// was ~250 lines of dense edge-case handling we don't need to
// replicate verbatim for the common phone-to-panel workflow.

type Raw = Record<string, unknown>;

// XHTTP knob keys grouped by wire type. Used by both the URL query-param
// (vless/trojan) branch and the vmess JSON branch to consistently pull
// the same set of advanced fields when present. Keep order ~stable to
// match the schema's authoring order so diffs read naturally.
const XHTTP_STRING_KEYS = [
  'xPaddingBytes',
  'xPaddingKey',
  'xPaddingHeader',
  'xPaddingPlacement',
  'xPaddingMethod',
  'sessionIDPlacement',
  'sessionIDKey',
  'sessionIDTable',
  'sessionIDLength',
  'seqPlacement',
  'seqKey',
  'uplinkDataPlacement',
  'uplinkDataKey',
  'scMaxEachPostBytes',
  'scMinPostsIntervalMs',
  'scStreamUpServerSecs',
  'uplinkHTTPMethod',
] as const;
// Legacy share links (pre xray-core #6258) carry sessionPlacement/sessionKey.
// Map them onto the renamed keys so old links still import. Mirrors the
// schema-level migrateLegacyXhttp.
const XHTTP_LEGACY_ALIASES: Record<string, string> = {
  sessionPlacement: 'sessionIDPlacement',
  sessionKey: 'sessionIDKey',
};
const XHTTP_NUMBER_KEYS = [
  'scMaxBufferedPosts',
  'serverMaxHeaderBytes',
  'uplinkChunkSize',
] as const;
const XHTTP_BOOL_KEYS = ['xPaddingObfsMode', 'noSSEHeader', 'noGRPCHeader'] as const;
// Nested objects the inbound link bundles into the `extra` JSON blob
// (and vmess JSON carries inline). The outbound form adapter expands
// xmux into the XMUX sub-form (enableXmux) on load.
const XHTTP_OBJECT_KEYS = ['xmux', 'downloadSettings', 'headers'] as const;

function asBool(s: string | null): boolean | undefined {
  if (s === null) return undefined;
  return s === 'true' || s === '1';
}

function applyXhttpStringFromParams(xhttp: Raw, params: URLSearchParams): void {
  // Precedence from lowest to highest: stream-init default →
  // x_padding_bytes snake_case alias → extra JSON payload →
  // explicit camelCase URL param. Apply in that order so each tier
  // overwrites the previous when present.
  const padBytesAlt = params.get('x_padding_bytes');
  if (padBytesAlt !== null && padBytesAlt !== '') {
    xhttp.xPaddingBytes = padBytesAlt;
  }
  // The inbound link bundles advanced xhttp knobs into `extra=<json>`.
  // Decode and merge so re-importing a share link round-trips the full
  // xhttp config (xPaddingBytes, scMaxEachPostBytes, sessionKey, etc.).
  const extra = params.get('extra');
  if (extra) {
    try {
      const parsed = JSON.parse(extra) as Record<string, unknown>;
      applyXhttpStringFromJson(xhttp, parsed);
    } catch {
      // malformed extra — silently ignore, the panel can still operate
      // on the rest of the link
    }
  }
  for (const k of XHTTP_STRING_KEYS) {
    const v = params.get(k);
    if (v !== null && v !== '') xhttp[k] = v;
  }
  for (const k of XHTTP_NUMBER_KEYS) {
    const v = params.get(k);
    if (v !== null && v !== '') {
      xhttp[k] = k === 'uplinkChunkSize' && v.includes('-') ? v : Number(v) || 0;
    }
  }
  for (const k of XHTTP_BOOL_KEYS) {
    const v = params.get(k);
    if (v !== null && v !== '') xhttp[k] = asBool(v);
  }
  // Fill renamed keys from legacy params only when the new key is absent.
  for (const [legacy, renamed] of Object.entries(XHTTP_LEGACY_ALIASES)) {
    if (xhttp[renamed] === undefined) {
      const v = params.get(legacy);
      if (v !== null && v !== '') xhttp[renamed] = v;
    }
  }
}

function applyXhttpStringFromJson(xhttp: Raw, json: Record<string, unknown>): void {
  for (const k of XHTTP_STRING_KEYS) {
    if (typeof json[k] === 'string') xhttp[k] = json[k];
  }
  for (const [legacy, renamed] of Object.entries(XHTTP_LEGACY_ALIASES)) {
    if (xhttp[renamed] === undefined && typeof json[legacy] === 'string') {
      xhttp[renamed] = json[legacy];
    }
  }
  for (const k of XHTTP_NUMBER_KEYS) {
    if (typeof json[k] === 'number' || (k === 'uplinkChunkSize' && typeof json[k] === 'string')) {
      xhttp[k] = json[k];
    }
  }
  for (const k of XHTTP_BOOL_KEYS) {
    if (typeof json[k] === 'boolean') xhttp[k] = json[k];
  }
  for (const k of XHTTP_OBJECT_KEYS) {
    const v = json[k];
    if (v && typeof v === 'object' && !Array.isArray(v)) xhttp[k] = v;
  }
}

function buildStream(network: string, security: string): Raw {
  const stream: Raw = { network, security };
  switch (network) {
    case 'tcp':
      stream.tcpSettings = { header: { type: 'none' } };
      break;
    case 'kcp':
      stream.kcpSettings = {
        mtu: 1350,
        tti: 20,
        uplinkCapacity: 5,
        downlinkCapacity: 20,
        cwndMultiplier: 1,
        maxSendingWindow: 2097152,
      };
      break;
    case 'ws':
      stream.wsSettings = { path: '/', host: '', headers: {}, heartbeatPeriod: 0 };
      break;
    case 'grpc':
      stream.grpcSettings = { serviceName: '', authority: '', multiMode: false };
      break;
    case 'httpupgrade':
      stream.httpupgradeSettings = { path: '/', host: '', headers: {} };
      break;
    case 'xhttp':
      stream.xhttpSettings = {
        path: '/',
        host: '',
        mode: 'auto',
        headers: {},
        xPaddingBytes: '100-1000',
      };
      break;
    default:
      stream.tcpSettings = { header: { type: 'none' } };
  }
  if (security === 'tls') {
    stream.tlsSettings = {
      serverName: '',
      alpn: [],
      fingerprint: '',
      echConfigList: '',
      verifyPeerCertByName: '',
      pinnedPeerCertSha256: '',
    };
  } else if (security === 'reality') {
    stream.realitySettings = {
      publicKey: '',
      fingerprint: 'chrome',
      serverName: '',
      shortId: '',
      spiderX: '',
      mldsa65Verify: '',
    };
  }
  return stream;
}

function applyTransportParams(stream: Raw, params: URLSearchParams): void {
  const network = stream.network as string;
  const host = params.get('host') ?? '';
  const path = params.get('path') ?? '/';
  switch (network) {
    case 'ws':
      (stream.wsSettings as Raw).host = host;
      (stream.wsSettings as Raw).path = path;
      break;
    case 'grpc': {
      const grpc = stream.grpcSettings as Raw;
      const serviceName = params.get('serviceName') ?? params.get('path') ?? '';
      grpc.serviceName = serviceName;
      grpc.authority = params.get('authority') ?? '';
      grpc.multiMode = params.get('mode') === 'multi';
      break;
    }
    case 'httpupgrade':
      (stream.httpupgradeSettings as Raw).host = host;
      (stream.httpupgradeSettings as Raw).path = path;
      break;
    case 'xhttp': {
      const xhttp = stream.xhttpSettings as Raw;
      xhttp.host = host;
      xhttp.path = path;
      if (params.get('mode')) xhttp.mode = params.get('mode');
      applyXhttpStringFromParams(xhttp, params);
      break;
    }
    case 'kcp': {
      // mtu/tti on kcpSettings; header/seed via applyMkcpLegacyFromShare.
      const kcp = stream.kcpSettings as Raw;
      const mtu = kcpParamInRange(params.get('mtu'), KCP_MIN_MTU, KCP_MAX_MTU);
      if (mtu !== null) kcp.mtu = mtu;
      const tti = kcpParamInRange(params.get('tti'), KCP_MIN_TTI, KCP_MAX_TTI);
      if (tti !== null) kcp.tti = tti;
      break;
    }
    case 'tcp':
      // vless/trojan TCP HTTP camouflage rides on header=http+host+path
      if (params.get('headerType') === 'http' || params.get('type') === 'http') {
        (stream.tcpSettings as Raw).header = {
          type: 'http',
          request: {
            version: '1.1',
            method: 'GET',
            path: path.split(',').filter(Boolean),
            headers: host ? { Host: host.split(',').filter(Boolean) } : {},
          },
        };
      }
      break;
  }
}

// mKCP bounds mirror xray-core's KCPConfig.Build checks (a value outside them fails
// the whole config load); mtu's ceiling is the int32 that fits its uint32 field.
const KCP_MIN_MTU = 21;
const KCP_MAX_MTU = 0x7fffffff;
const KCP_MIN_TTI = 10;
const KCP_MAX_TTI = 1000;

// Decimal digits only, like the Go importer's strconv.Atoi; anything else keeps
// buildStream's default.
function kcpParamInRange(raw: string | null, min: number, max: number): number | null {
  if (raw === null || !/^\d+$/.test(raw)) return null;
  const n = Number(raw);
  return Number.isSafeInteger(n) && n >= min && n <= max ? n : null;
}

// The inbound link emits the entire finalmask object as a JSON-encoded
// `fm` query param. Decode and attach to streamSettings so quicParams and the
// tcp+udp masks round-trip on outbound import; a legacy udpHop becomes the mask.
function applyFinalMaskParam(stream: Raw, params: URLSearchParams): void {
  const fm = params.get('fm');
  if (fm) {
    try {
      const parsed = JSON.parse(fm) as Record<string, unknown>;
      if (parsed && typeof parsed === 'object') {
        sanitizeFinalMaskQuicParams(parsed);
        if (Array.isArray(parsed.udp)) parsed.udp = upgradeLegacyXdnsMasks(parsed.udp).next;
        stream.finalmask = normalizeUdpHop(upgradeLegacyUdpHop(parsed).next).next;
      }
    } catch {
      // malformed fm — leave streamSettings.finalmask absent
    }
  }
  applyMkcpLegacyFromShare(stream, params);
}

/** Restore headerType/seed into finalmask.udp mkcp-legacy; fm= mkcp-legacy wins. */
function applyMkcpLegacyFromShare(stream: Raw, params: URLSearchParams): void {
  let headerType = (params.get('headerType') ?? '').trim();
  const seed = params.get('seed') ?? '';
  if (headerType === 'none') headerType = '';
  if (!headerType && !seed) return;
  const network = stream.network;
  if (typeof network === 'string' && network && network !== 'kcp') return;

  let maskHeader = '';
  if (headerType) {
    if (!Object.hasOwn(KCP_HEADER_TYPE_TO_MASK, headerType)) return;
    maskHeader = KCP_HEADER_TYPE_TO_MASK[headerType];
  }

  const finalmask = (stream.finalmask as Raw) ?? {};
  const udp = Array.isArray(finalmask.udp) ? [...(finalmask.udp as unknown[])] : [];
  if (udp.some((m) => (m as Raw)?.type === 'mkcp-legacy')) return;

  // One mask per field, seed first: MkcpLegacy.Build ignores value once header is
  // set, and the chain puts the last mask outermost on the wire (header around cipher).
  if (seed) udp.push(mkcpLegacyMask('', seed));
  if (maskHeader) udp.push(mkcpLegacyMask(maskHeader, ''));
  finalmask.udp = udp;
  stream.finalmask = finalmask;
}

function mkcpLegacyMask(header: string, value: string): Raw {
  return { type: 'mkcp-legacy', settings: { header, value } };
}

function ensureFinalMask(stream: Raw): Raw {
  if (!stream.finalmask || typeof stream.finalmask !== 'object') stream.finalmask = {};
  return stream.finalmask as Raw;
}

// Rebuild the salamander mask from the standard Hysteria2 obfs pair; an fm=
// password wins. obfs=gecko adds min/maxPacketSize stored as packetSize.
function applyHysteria2Obfs(stream: Raw, params: URLSearchParams): void {
  const obfs = (params.get('obfs') ?? '').toLowerCase();
  const isGecko = obfs === 'gecko';
  if (!isGecko && obfs !== 'salamander') return;
  const password = firstParam(params, 'obfs-password', 'obfs_password', 'obfsPassword');
  if (!password) return;
  let packetSize = '';
  if (isGecko) {
    // Both halves required and numeric, matching the export side; anything
    // else is dropped rather than stored as a malformed range.
    const minSize = (params.get('minPacketSize') ?? '').trim();
    const maxSize = (params.get('maxPacketSize') ?? '').trim();
    const min = Number(minSize);
    const max = Number(maxSize);
    if (
      /^\d+$/.test(minSize) &&
      /^\d+$/.test(maxSize) &&
      Number.isSafeInteger(min) &&
      Number.isSafeInteger(max) &&
      min >= 1 &&
      max >= min &&
      max <= 2048
    ) {
      packetSize = `${min}-${max}`;
    }
  }
  const finalmask = ensureFinalMask(stream);
  const udp = Array.isArray(finalmask.udp) ? (finalmask.udp as Raw[]) : [];
  const existing = udp.find(
    (m) => m && typeof m === 'object' && (m as Raw).type === 'salamander',
  ) as Raw | undefined;
  if (existing) {
    const settings = (
      existing.settings && typeof existing.settings === 'object'
        ? existing.settings
        : (existing.settings = {})
    ) as Raw;
    if (typeof settings.password !== 'string' || settings.password.length === 0)
      settings.password = password;
    if (
      packetSize !== '' &&
      !(typeof settings.packetSize === 'string' && settings.packetSize.length > 0)
    )
      settings.packetSize = packetSize;
    return;
  }
  const settings: Raw = { password };
  if (packetSize !== '') settings.packetSize = packetSize;
  finalmask.udp = [...udp, { type: 'salamander', settings }];
}

// Rebuild the UDP port-hopping range from the standard mport param. xray-core
// 26.9.9 replaced finalmask.quicParams.udpHop with a 'udphop' UDP mask, whose
// intervalremote mode is what the old key used to do; an fm= mask wins.
function applyHysteria2Hop(stream: Raw, params: URLSearchParams): void {
  const ports = firstParam(params, 'mport');
  if (!ports) return;
  const finalmask = ensureFinalMask(stream);
  const udp = Array.isArray(finalmask.udp) ? (finalmask.udp as Raw[]) : [];
  if (udp.some((mask) => (mask as Raw | undefined)?.type === 'udphop')) return;
  finalmask.udp = [
    ...udp,
    { type: 'udphop', settings: { mode: 'intervalremote', interval: '5-10', remotePorts: ports } },
  ];
}

const QUIC_PARAMS_NUMERIC_KEYS = [
  'initStreamReceiveWindow',
  'maxStreamReceiveWindow',
  'initConnectionReceiveWindow',
  'maxConnectionReceiveWindow',
  'maxIdleTimeout',
  'keepAlivePeriod',
  'maxIncomingStreams',
] as const;

const DURATION_SECONDS: Record<string, number> = { ms: 0.001, s: 1, m: 60, h: 3600 };

const QUIC_NUMERIC_MAX = 1e15;

function coerceQuicNumeric(value: unknown): number | null {
  if (typeof value === 'number' && Number.isFinite(value)) {
    return Math.trunc(value);
  }
  if (typeof value === 'string') {
    const asNumber = Number(value);
    if (value.trim() !== '' && Number.isFinite(asNumber)) {
      return Math.trunc(asNumber);
    }
    const duration = /^(-?\d+(?:\.\d+)?)(ms|s|m|h)$/.exec(value.trim());
    if (duration) {
      return Math.trunc(Number(duration[1]) * DURATION_SECONDS[duration[2]]);
    }
  }
  return null;
}

function clampQuicNumeric(key: string, n: number): number | null {
  if (n < 0 || n > QUIC_NUMERIC_MAX) return null;
  if (n === 0) return 0;
  if (key === 'keepAlivePeriod') return Math.min(Math.max(n, 2), 60);
  if (key === 'maxIdleTimeout') return Math.min(Math.max(n, 4), 120);
  if (key === 'maxIncomingStreams') return Math.max(n, 8);
  return n;
}

// xray-core rejects the whole config when these quicParams fields are not
// plain integers within its accepted ranges (keepAlivePeriod 0 or 2-60,
// maxIdleTimeout 0 or 4-120, maxIncomingStreams 0 or >= 8), so coerce
// numeric/duration strings, clamp the ranged fields, and drop anything
// unparseable, negative, or absurdly large (#5783). Mirrors the Go parser in
// internal/util/link/outbound.go.
function sanitizeFinalMaskQuicParams(parsed: Record<string, unknown>): void {
  const raw = parsed.quicParams;
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return;
  const quic = raw as Record<string, unknown>;
  for (const key of QUIC_PARAMS_NUMERIC_KEYS) {
    if (!(key in quic)) continue;
    const coerced = coerceQuicNumeric(quic[key]);
    const clamped = coerced === null ? null : clampQuicNumeric(key, coerced);
    if (clamped === null) {
      delete quic[key];
      continue;
    }
    quic[key] = clamped;
  }
}

// The panel exports tcp/http obfuscation as the SIP002 obfs-local plugin only,
// so the header it stands for has to be rebuilt before the transport is applied.
function applyObfsLocalPluginParams(params: URLSearchParams): void {
  if (params.get('headerType') || params.get('type') === 'http') return;
  const parts = (params.get('plugin') ?? '').split(';');
  if (parts[0] !== 'obfs-local') return;
  let obfs = '';
  let host = '';
  for (const part of parts.slice(1)) {
    const eq = part.indexOf('=');
    if (eq < 0) continue;
    const key = part.slice(0, eq);
    if (key === 'obfs') obfs = part.slice(eq + 1);
    else if (key === 'obfs-host') host = part.slice(eq + 1);
  }
  if (obfs !== 'http') return;
  params.set('type', 'tcp');
  params.set('headerType', 'http');
  if (host) params.set('host', host);
}

function applySecurityParams(stream: Raw, params: URLSearchParams): void {
  if (stream.security === 'tls') {
    const tls = stream.tlsSettings as Raw;
    tls.serverName = params.get('sni') ?? '';
    tls.fingerprint = params.get('fp') ?? '';
    const alpn = params.get('alpn');
    if (alpn) tls.alpn = alpn.split(',');
    tls.echConfigList = params.get('ech') ?? '';
    tls.verifyPeerCertByName = params.get('vcn') ?? '';
    tls.pinnedPeerCertSha256 = params.get('pcs') ?? '';
    const cs = params.get('cs');
    if (cs) tls.cipherSuites = cs;
  } else if (stream.security === 'reality') {
    const reality = stream.realitySettings as Raw;
    reality.serverName = params.get('sni') ?? '';
    reality.fingerprint = params.get('fp') ?? 'chrome';
    reality.publicKey = params.get('pbk') ?? '';
    reality.shortId = params.get('sid') ?? '';
    reality.spiderX = params.get('spx') ?? '';
    reality.mldsa65Verify = params.get('pqv') ?? '';
  }
}

function decodeRemark(url: URL): string {
  try {
    return decodeURIComponent(url.hash.replace(/^#/, ''));
  } catch {
    return url.hash.replace(/^#/, '');
  }
}

function percentDecoded(raw: string): string {
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw;
  }
}

// URL.username stays percent-encoded, unlike Go's User.Username() the backend import uses.
function decodeUserinfo(url: URL): string {
  return percentDecoded(url.username);
}

export function parseVmessLink(link: string): Raw | null {
  if (!link.startsWith('vmess://')) return null;
  try {
    const decoded = Base64.decode(link.slice('vmess://'.length));
    const json = JSON.parse(decoded) as Record<string, unknown>;
    const network = (json.net as string) || 'tcp';
    const security = json.tls === 'tls' || json.tls === 'reality' ? json.tls : 'none';
    if (security === 'reality' && (typeof json.pbk !== 'string' || !json.pbk.trim())) return null;
    const stream = buildStream(network, security);
    // Map the vmess JSON's net-specific keys onto the stream branch.
    if (network === 'tcp' && json.type === 'http') {
      (stream.tcpSettings as Raw).header = {
        type: 'http',
        request: {
          version: '1.1',
          method: 'GET',
          path: ((json.path as string) ?? '/').split(',').filter(Boolean),
          headers: json.host ? { Host: (json.host as string).split(',').filter(Boolean) } : {},
        },
      };
    } else if (network === 'ws') {
      (stream.wsSettings as Raw).host = json.host ?? '';
      (stream.wsSettings as Raw).path = json.path ?? '/';
    } else if (network === 'grpc') {
      (stream.grpcSettings as Raw).serviceName = json.path ?? '';
      (stream.grpcSettings as Raw).authority = json.authority ?? '';
      (stream.grpcSettings as Raw).multiMode = json.type === 'multi';
    } else if (network === 'httpupgrade') {
      (stream.httpupgradeSettings as Raw).host = json.host ?? '';
      (stream.httpupgradeSettings as Raw).path = json.path ?? '/';
    } else if (network === 'xhttp') {
      const xhttp = stream.xhttpSettings as Raw;
      xhttp.host = json.host ?? '';
      xhttp.path = json.path ?? '/';
      if (typeof json.mode === 'string' && json.mode) xhttp.mode = json.mode;
      else if (
        typeof json.type === 'string' &&
        ['auto', 'packet-up', 'stream-up', 'stream-one'].includes(json.type)
      )
        xhttp.mode = json.type;
      applyXhttpStringFromJson(xhttp, json);
    } else if (network === 'kcp') {
      applyTransportParams(
        stream,
        new URLSearchParams({ mtu: String(json.mtu ?? ''), tti: String(json.tti ?? '') }),
      );
    }
    // The vmess object carries fm as-is and the mKCP header and seed as type and path.
    const maskParams = new URLSearchParams();
    if (typeof json.fm === 'string') maskParams.set('fm', json.fm);
    if (network === 'kcp') {
      if (typeof json.type === 'string') maskParams.set('headerType', json.type);
      if (typeof json.path === 'string') maskParams.set('seed', json.path);
    }
    applyFinalMaskParam(stream, maskParams);
    if (security === 'tls') {
      const tls = stream.tlsSettings as Raw;
      tls.serverName = json.sni ?? '';
      tls.fingerprint = json.fp ?? '';
      if (json.alpn) tls.alpn = (json.alpn as string).split(',');
      // The vmess object names the certificate checks the url-param protocols
      // pass through applySecurityParams, under the same short names.
      if (typeof json.ech === 'string') tls.echConfigList = json.ech;
      if (typeof json.vcn === 'string') tls.verifyPeerCertByName = json.vcn;
      if (typeof json.pcs === 'string') tls.pinnedPeerCertSha256 = json.pcs;
      if (typeof json.cs === 'string') tls.cipherSuites = json.cs;
    } else if (security === 'reality') {
      const params = new URLSearchParams();
      for (const field of ['sni', 'fp', 'pbk', 'sid', 'spx', 'pqv']) {
        const value = json[field];
        if (typeof value === 'string') params.set(field, value);
      }
      applySecurityParams(stream, params);
    }

    const port = Number(json.port) || 443;
    const rawScy = (json.scy as string) || 'auto';
    const userSecurity = rawScy === 'none' || rawScy === 'zero' ? 'auto' : rawScy;
    return {
      protocol: 'vmess',
      tag: typeof json.ps === 'string' ? json.ps : '',
      settings: {
        vnext: [
          {
            address: json.add ?? '',
            port,
            users: [{ id: json.id ?? '', security: userSecurity }],
          },
        ],
      },
      streamSettings: stream,
    };
  } catch {
    return null;
  }
}

function parseUrlLink(link: string, expectedProto: string): URL | null {
  try {
    const url = new URL(link);
    if (url.protocol.replace(/:$/, '') !== expectedProto) return null;
    return url;
  } catch {
    return null;
  }
}

export function parseVlessLink(link: string): Raw | null {
  const url = parseUrlLink(link, 'vless');
  if (!url) return null;
  const id = decodeUserinfo(url);
  const address = url.hostname;
  const port = Number(url.port) || 443;
  const params = url.searchParams;
  const network = params.get('type') ?? 'tcp';
  const security = (params.get('security') ?? 'none') as string;
  const stream = buildStream(network, security);
  applyTransportParams(stream, params);
  applySecurityParams(stream, params);
  applyFinalMaskParam(stream, params);
  return {
    protocol: 'vless',
    tag: decodeRemark(url),
    settings: {
      address,
      port,
      id,
      flow: params.get('flow') ?? '',
      encryption: params.get('encryption') ?? 'none',
    },
    streamSettings: stream,
  };
}

export function parseTrojanLink(link: string): Raw | null {
  const url = parseUrlLink(link, 'trojan');
  if (!url) return null;
  const password = decodeUserinfo(url);
  const address = url.hostname;
  const port = Number(url.port) || 443;
  const params = url.searchParams;
  const network = params.get('type') ?? 'tcp';
  const security = (params.get('security') ?? 'tls') as string;
  const stream = buildStream(network, security);
  applyTransportParams(stream, params);
  applySecurityParams(stream, params);
  applyFinalMaskParam(stream, params);
  return {
    protocol: 'trojan',
    tag: decodeRemark(url),
    settings: {
      servers: [{ address, port, password }],
    },
    streamSettings: stream,
  };
}

// The ASCII characters Go's net/url refuses in a host; bytes from 0x80 up pass as they do there.
const NON_HOST_CHAR = /[^\w\-.~!$&'()*+,;=:[\]<>"%\u0080-\uffff]/;

// Mirrors ssHostPort in internal/util/link: an authority only, port 1-65535, IPv6 unbracketed.
// Like net/url, brackets hold only IPv6 and an escaped ASCII byte other than %25 is refused.
function ssHostPort(hostPort: string): { host: string; port: number } | null {
  const colon = hostPort.lastIndexOf(':');
  if (colon < 0 || NON_HOST_CHAR.test(hostPort)) return null;
  const portText = hostPort.slice(colon + 1);
  const port = Number(portText);
  if (!/^\d+$/.test(portText) || port < 1 || port > 65535) return null;
  const bracketed = /^\[([^\]]+)\]$/.exec(hostPort.slice(0, colon));
  const rawHost = bracketed ? bracketed[1] : hostPort.slice(0, colon);
  if (!rawHost || (!bracketed && /[[\]]/.test(rawHost))) return null;
  if (/%(?!25)[0-7][0-9a-f]/i.test(rawHost)) return null;
  let host: string;
  try {
    host = decodeURIComponent(rawHost);
  } catch {
    return null;
  }
  if (bracketed && !z.ipv6().safeParse(host.split('%')[0]).success) return null;
  return { host, port };
}

export function parseShadowsocksLink(link: string): Raw | null {
  if (!link.startsWith('ss://')) return null;
  // Two link shapes coexist:
  //   modern:  ss://base64(method:password)@host:port#remark
  //   legacy:  ss://base64(method:password@host:port)#remark
  // Query may carry Xray-native stream params (type/security/sni/alpn/fp)
  // emitted by the SS share-link generator — preserve them like trojan/vless.
  // Try modern first; fall back to legacy decode of the whole userinfo+host.
  let userInfo: string;
  let host: string;
  let port: number;
  let remark = '';
  const hashIndex = link.indexOf('#');
  const linkNoHash = hashIndex >= 0 ? link.slice(0, hashIndex) : link;
  if (hashIndex >= 0) {
    try {
      remark = decodeURIComponent(link.slice(hashIndex + 1));
    } catch {
      remark = '';
    }
  }
  const queryIndex = linkNoHash.indexOf('?');
  const rawQuery = queryIndex >= 0 ? linkNoHash.slice(queryIndex + 1) : '';
  const core = queryIndex >= 0 ? linkNoHash.slice(0, queryIndex) : linkNoHash;
  const atIndex = core.lastIndexOf('@');
  if (atIndex >= 0) {
    const rawUserInfo = core.slice('ss://'.length, atIndex);
    if (rawUserInfo.includes(':')) {
      // SIP022 (2022-blake3-*) userinfo is percent-encoded, never base64
      // (a literal ':' can't appear in a base64/base64url string).
      try {
        userInfo = decodeURIComponent(rawUserInfo);
      } catch {
        userInfo = rawUserInfo;
      }
    } else {
      try {
        userInfo = Base64.decode(rawUserInfo);
      } catch {
        userInfo = rawUserInfo;
      }
    }
    const endpoint = ssHostPort(core.slice(atIndex + 1).replace(/\/+$/, ''));
    if (!endpoint) return null;
    ({ host, port } = endpoint);
  } else {
    let decoded: string;
    try {
      decoded = Base64.decode(core.slice('ss://'.length));
    } catch {
      return null;
    }
    // The password is plain text here and may hold an "@"; the host cannot.
    const at = decoded.lastIndexOf('@');
    if (at < 0) return null;
    userInfo = decoded.slice(0, at);
    const endpoint = ssHostPort(decoded.slice(at + 1));
    if (!endpoint) return null;
    ({ host, port } = endpoint);
  }
  const sep = userInfo.indexOf(':');
  const method = sep < 0 ? '2022-blake3-aes-128-gcm' : userInfo.slice(0, sep);
  const password = sep < 0 ? userInfo : userInfo.slice(sep + 1);
  const params = new URLSearchParams(rawQuery);
  applyObfsLocalPluginParams(params);
  const network = params.get('type') ?? 'tcp';
  const security = (params.get('security') ?? 'none') as string;
  const stream = buildStream(network, security);
  applyTransportParams(stream, params);
  applySecurityParams(stream, params);
  applyFinalMaskParam(stream, params);
  return {
    protocol: 'shadowsocks',
    tag: remark,
    settings: {
      servers: [{ address: host, port, password, method }],
    },
    streamSettings: stream,
  };
}

// Userpass auth arrives as user:pass; apernet/hysteria parseURI joins the halves back.
function hysteria2Auth(url: URL): string {
  return percentDecoded(url.password ? `${url.username}:${url.password}` : url.username);
}

export function parseHysteria2Link(link: string): Raw | null {
  const url = parseUrlLink(link, 'hysteria2') ?? parseUrlLink(link, 'hy2');
  if (!url) return null;
  // hysteria2's auth rides as the URL userinfo. The streamSettings
  // network branch is the dedicated 'hysteria' transport — the modal's
  // newStreamSlice('hysteria') initializer fills in receive-window
  // defaults; we override the user-set fields here.
  const auth = hysteria2Auth(url);
  const address = url.hostname;
  const port = Number(url.port) || 443;
  const params = url.searchParams;
  const alpn = params.get('alpn');
  const stream: Raw = {
    network: 'hysteria',
    security: 'tls',
    hysteriaSettings: {
      version: 2,
      auth,
      udpIdleTimeout: 60,
    },
    tlsSettings: {
      serverName: params.get('sni') ?? '',
      alpn: alpn ? alpn.split(',') : ['h3'],
      fingerprint: params.get('fp') ?? '',
      echConfigList: params.get('ech') ?? '',
      verifyPeerCertByName: params.get('vcn') ?? '',
      pinnedPeerCertSha256: params.get('pinSHA256') ?? '',
    },
  };
  applyFinalMaskParam(stream, params);
  applyHysteria2Obfs(stream, params);
  applyHysteria2Hop(stream, params);
  return {
    protocol: 'hysteria',
    tag: decodeRemark(url),
    settings: { address, port, version: 2 },
    streamSettings: stream,
  };
}

// The tunnel IPv4 Cloudflare gives every WARP device; v2rayNG falls back to it as well
// when a link names no address, and the core refuses a warp block without one.
const WARP_DEVICE_ADDRESS = '172.16.0.2/32';

function splitComma(value: string | null): string[] {
  return (value ?? '')
    .split(',')
    .map((part) => part.trim())
    .filter(Boolean);
}

function masqueLinkHeaders(raw: string): Record<string, string> | null {
  try {
    const headers: unknown = JSON.parse(raw);
    if (!headers || typeof headers !== 'object' || Array.isArray(headers)) return null;
    const entries = Object.entries(headers);
    if (entries.some(([, value]) => typeof value !== 'string')) return null;
    return Object.fromEntries(entries) as Record<string, string>;
  } catch {
    return null;
  }
}

// v2rayNG's masque:// form: the userinfo is a WARP private key, and a server login
// rides the headers param (the form 3x-ui writes for its own inbounds).
export function parseMasqueLink(link: string): Raw | null {
  const url = parseUrlLink(link, 'masque');
  if (!url) return null;
  const privateKey = decodeUserinfo(url);
  // v2rayNG reads a query "+" as a literal plus, and WARP keys are base64.
  const params = new URLSearchParams(url.search.replace(/\+/g, '%2B'));
  const publicKey = params.get('publickey') ?? '';

  const masqueSettings: Raw = {};
  const host = params.get('host');
  if (host) masqueSettings.host = host;
  const path = params.get('path');
  if (path) masqueSettings.path = path;
  const rawHeaders = params.get('headers');
  if (rawHeaders) {
    const headers = masqueLinkHeaders(rawHeaders);
    if (!headers) return null;
    masqueSettings.headers = headers;
  }
  if (privateKey || publicKey) {
    const address = splitComma(params.get('address'));
    masqueSettings.warp = {
      privateKey,
      publicKey,
      address: address.length > 0 ? address : [WARP_DEVICE_ADDRESS],
    };
  }

  const stream: Raw = {
    network: 'masque',
    security: 'tls',
    masqueSettings,
    tlsSettings: {
      serverName: '',
      alpn: ['h3'],
      fingerprint: '',
      echConfigList: '',
      verifyPeerCertByName: '',
      pinnedPeerCertSha256: '',
    },
  };
  applySecurityParams(stream, params);
  applyFinalMaskParam(stream, params);

  const settings: Raw = { address: url.hostname, port: Number(url.port) || 443 };
  const remoteDNS = splitComma(params.get('dns'));
  if (remoteDNS.length > 0) settings.remoteDNS = remoteDNS;

  return { protocol: 'masque', tag: decodeRemark(url), settings, streamSettings: stream };
}

function firstParam(params: URLSearchParams, ...keys: string[]): string | null {
  for (const k of keys) {
    const v = params.get(k);
    if (v !== null && v !== '') return v;
  }
  return null;
}

export function parseWireguardLink(link: string): Raw | null {
  const url = parseUrlLink(link, 'wireguard') ?? parseUrlLink(link, 'wg');
  if (!url) return null;
  const secretKey = decodeUserinfo(url);
  const params = url.searchParams;
  const host = url.hostname;
  const port = url.port;
  const endpoint = host ? (port ? `${host}:${port}` : host) : '';

  const addressRaw = firstParam(params, 'address', 'ip') ?? '';
  const address = addressRaw
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);

  const allowedRaw = firstParam(params, 'allowedips', 'allowed_ips');
  const allowedIPs = allowedRaw
    ? allowedRaw
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean)
    : ['0.0.0.0/0', '::/0'];

  const peer: Raw = {
    publicKey: firstParam(params, 'publickey', 'publicKey', 'public_key', 'peerPublicKey') ?? '',
    endpoint,
    allowedIPs,
  };
  const psk = firstParam(params, 'presharedkey', 'preshared_key', 'pre-shared-key', 'psk');
  if (psk) peer.preSharedKey = psk;
  const keepAliveRaw = firstParam(
    params,
    'keepalive',
    'persistentkeepalive',
    'persistent_keepalive',
  );
  if (keepAliveRaw !== null) {
    const k = Number(keepAliveRaw);
    if (Number.isFinite(k)) peer.keepAlive = k;
  }

  const settings: Raw = { secretKey, address, peers: [peer] };
  const mtuRaw = firstParam(params, 'mtu');
  if (mtuRaw !== null) {
    const m = Number(mtuRaw);
    if (Number.isFinite(m)) settings.mtu = m;
  }
  const reservedRaw = firstParam(params, 'reserved');
  if (reservedRaw) {
    const reserved = reservedRaw
      .split(',')
      .map((s) => Number(s.trim()))
      .filter((n) => Number.isFinite(n));
    if (reserved.length > 0) settings.reserved = reserved;
  }

  const outbound: Raw = { protocol: 'wireguard', tag: decodeRemark(url), settings };
  // The core dials the peer through streamSettings.finalmask (proxy/wireguard/client.go).
  const stream: Raw = {};
  applyFinalMaskParam(stream, params);
  if (Object.keys(stream).length > 0) outbound.streamSettings = stream;
  return outbound;
}

const AWG_CONF_INTS: Record<string, string> = {
  mtu: 'mtu',
  jc: 'jc',
  jmin: 'jmin',
  jmax: 'jmax',
  s1: 's1',
  s2: 's2',
  s3: 's3',
  s4: 's4',
};
const AWG_CONF_STRINGS: Record<string, string> = {
  h1: 'h1',
  h2: 'h2',
  h3: 'h3',
  h4: 'h4',
  i1: 'i1',
  i2: 'i2',
  i3: 'i3',
  i4: 'i4',
  i5: 'i5',
  headerprotectionkey: 'headerProtectionKey',
  contentpaddingaddition: 'contentPaddingAddition',
  rekeyaftertime: 'rekeyAfterTime',
  rekeytimeout: 'rekeyTimeout',
  rejectaftertime: 'rejectAfterTime',
  keepalivetimeout: 'keepaliveTimeout',
  maxhandshakeattempts: 'maxHandshakeAttempts',
};

function splitList(v: string): string[] {
  return v
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

// Mirrors Go's awgConfBool and awg-tools' parse_bool: "on"/"off" in any case, or a decimal
// number that is on when non-zero. Values parse_bool refuses stay off.
function awgConfBool(v: string): boolean {
  return v.toLowerCase() === 'on' || (/^\d+$/.test(v) && /[1-9]/.test(v));
}

// Mirrors Go's amneziaWGOutboundFromConf: only known keys survive, so wg-quick hooks never do.
function amneziaWGOutboundFromConf(conf: string, fallbackTag: string): Raw | null {
  // An absent .conf line means 0 (as in Go); the form adapter would default S3/S4 to 12.
  const settings: Raw = {
    ...Object.fromEntries(Object.values(AWG_CONF_INTS).map((f) => [f, 0])),
    randomTrailers: false,
    disableCookies: false,
  };
  const peer: Raw = { allowedIPs: ['0.0.0.0/0', '::/0'] };
  let tag = '';
  for (const rawLine of conf.split('\n')) {
    const line = rawLine.trim();
    if (line.startsWith('#')) {
      if (!tag) tag = line.slice(1).trim();
      continue;
    }
    const eq = line.indexOf('=');
    if (eq < 0) continue;
    const key = line.slice(0, eq).trim().toLowerCase();
    const v = line.slice(eq + 1).trim();
    if (key in AWG_CONF_INTS) {
      if (/^\d+$/.test(v)) settings[AWG_CONF_INTS[key]] = Number(v);
    } else if (key in AWG_CONF_STRINGS) {
      settings[AWG_CONF_STRINGS[key]] = v;
    } else if (key === 'privatekey') settings.secretKey = v;
    else if (key === 'address') settings.address = splitList(v);
    else if (key === 'dns') {
      const dns = splitList(v);
      if (dns.length > 0) settings.dns = dns[0];
    } else if (key === 'randomtrailers') settings.randomTrailers = awgConfBool(v);
    else if (key === 'disablecookies') settings.disableCookies = awgConfBool(v);
    else if (key === 'publickey') peer.publicKey = v;
    else if (key === 'presharedkey') peer.presharedKey = v;
    else if (key === 'allowedips') peer.allowedIPs = splitList(v);
    else if (key === 'endpoint') peer.endpoint = v;
    // The outbound holds one interval; a ranged "20-30" keeps its lower bound so NAT refresh survives.
    else if (key === 'persistentkeepalive' && /^\d+\s*(-\s*\d+)?$/.test(v))
      peer.keepAlive = parseInt(v, 10);
  }
  if (!settings.secretKey || !peer.publicKey || !peer.endpoint) return null;
  settings.peers = [peer];
  return { protocol: 'amneziawg', tag: tag || fallbackTag, settings };
}

// Same per-key cap as Go's maxAmneziaVPNPayload; a real key is a few KiB.
const MAX_AMNEZIAVPN_PAYLOAD = 1 << 20;

// inflateBounded stops reading once the cap is passed, so a zip bomb never lands in memory.
async function inflateBounded(zlib: Uint8Array<ArrayBuffer>, cap: number): Promise<string | null> {
  const reader = new Blob([zlib])
    .stream()
    .pipeThrough(new DecompressionStream('deflate'))
    .getReader();
  const decoder = new TextDecoder();
  let text = '';
  let total = 0;
  for (let r = await reader.read(); !r.done; r = await reader.read()) {
    total += r.value.length;
    if (total > cap) {
      await reader.cancel();
      return null;
    }
    text += decoder.decode(r.value, { stream: true });
  }
  return text + decoder.decode();
}

const AmneziaVPNKeySchema = z.object({
  description: z.string().optional(),
  containers: z.array(
    z.object({ awg: z.object({ last_config: z.string().optional() }).optional() }),
  ),
});
const AmneziaVPNLastConfigSchema = z.object({ config: z.string() });

// vpn:// is base64url(.conf) from 3x-ui, or base64url(qCompress(JSON)) from the AmneziaVPN
// app: a 4-byte length, then zlib, holding the .conf in containers[].awg.last_config.
export async function parseAmneziaVPNLink(link: string): Promise<Raw | null> {
  if (!link.startsWith('vpn://')) return null;
  try {
    const b64 = link.slice('vpn://'.length).replace(/-/g, '+').replace(/_/g, '/');
    const bytes = Uint8Array.from(atob(b64 + '='.repeat((4 - (b64.length % 4)) % 4)), (c) =>
      c.charCodeAt(0),
    );
    if (bytes.length <= 6 || bytes[4] !== 0x78) {
      return amneziaWGOutboundFromConf(new TextDecoder().decode(bytes), '');
    }
    const json = await inflateBounded(bytes.slice(4), MAX_AMNEZIAVPN_PAYLOAD);
    if (json === null) return null;
    const key = AmneziaVPNKeySchema.parse(JSON.parse(json));
    for (const c of key.containers) {
      if (!c.awg?.last_config) continue;
      const { config } = AmneziaVPNLastConfigSchema.parse(JSON.parse(c.awg.last_config));
      if (config) return amneziaWGOutboundFromConf(config, key.description ?? '');
    }
    return null;
  } catch {
    return null;
  }
}

// Accept an authority and an optional tag. Check the original spelling before
// URL normalizes HTTP paths (e.g. /feed/..) or treats backslashes as slashes.
function parseProxyLink(link: string): Raw | null {
  const match = /^(socks5h?|http):\/\/([^\s/?#\\]+)\/?(?:#.*)?$/i.exec(link);
  if (!match) return null;
  const scheme = match[1].toLowerCase();
  const authority = match[2];
  const url = parseUrlLink(link, scheme);
  if (!url || !url.hostname || authority.endsWith(':')) return null;
  const address = url.hostname.replace(/^\[|\]$/g, '');
  const port = Number(url.port || (scheme === 'http' ? 80 : 1080));
  if (!z.hostname().safeParse(address).success && !z.ipv6().safeParse(address).success) return null;
  if (port === 0 || (authority.includes('@') && (!url.username || !url.password))) return null;

  try {
    const users = url.username
      ? [{ user: decodeURIComponent(url.username), pass: decodeURIComponent(url.password) }]
      : [];
    return {
      protocol: scheme === 'http' ? 'http' : 'socks',
      // Xray's default forwards hostnames. Plain SOCKS5 must resolve locally
      // without falling back to proxy DNS if the lookup fails.
      ...(scheme !== 'http' && { targetStrategy: scheme === 'socks5' ? 'ForceIP' : 'AsIs' }),
      tag: decodeRemark(url),
      settings: { servers: [{ address, port, users }] },
    };
  } catch {
    return null;
  }
}

// Proxy URLs are manual imports only. Client external links must still
// match the schemes accepted by the server's link.ParseLink.
export async function parseOutboundLink(link: string): Promise<Raw | null> {
  const trimmed = link.trim();
  return parseProxyLink(trimmed) ?? parseExternalShareLink(trimmed);
}

export async function parseExternalShareLink(link: string): Promise<Raw | null> {
  const trimmed = link.trim();
  if (!trimmed) return null;
  const outbound =
    parseVmessLink(trimmed) ??
    parseVlessLink(trimmed) ??
    parseTrojanLink(trimmed) ??
    parseShadowsocksLink(trimmed) ??
    parseHysteria2Link(trimmed) ??
    parseWireguardLink(trimmed) ??
    parseMasqueLink(trimmed) ??
    (await parseAmneziaVPNLink(trimmed));
  if (outbound) dropHostLocalKeys(outbound);
  return outbound;
}

// Keys that redirect the core's dial or name files on the importing host; extra=, fm= and
// vmess JSON copy provider objects verbatim, and the core binds keys case-folded.
const HOST_LOCAL_KEYS = new Set(['dialerproxy', 'certificatefile', 'keyfile', 'masterkeylog']);

function dropHostLocalKeys(value: unknown): void {
  if (Array.isArray(value)) {
    value.forEach(dropHostLocalKeys);
    return;
  }
  if (!value || typeof value !== 'object') return;
  const obj = value as Raw;
  for (const key of Object.keys(obj)) {
    // Upper-casing first folds the long s and the Kelvin sign the way Go's decoder does.
    if (HOST_LOCAL_KEYS.has(key.toUpperCase().toLowerCase())) delete obj[key];
    else dropHostLocalKeys(obj[key]);
  }
}
