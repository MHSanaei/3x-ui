import { RandomUtil, Wireguard } from '@/utils';
import {
  type AwgObfuscation,
  awgClientVersion,
  generateAwgObfuscation,
  handshakesOffTransportGrid,
} from '@/lib/xray/amneziawg-obfuscation';
import { createDefaultProxyAccount } from '@/lib/xray/inbound-defaults';
import { coerceInboundJsonField, type DBInbound } from '@/models/dbinbound';
import { Protocols } from '@/schemas/primitives';

type JsonRecord = Record<string, unknown>;

function isRecord(value: unknown): value is JsonRecord {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

const isOn = (value: unknown) => Number(value) > 0;

// A blank Hn is rendered as n, WireGuard's own message type, and the backend's range parser
// reads "01" or "1 - 1" as n too, so those spellings are vanilla as well (headerOrDefault).
function isCustomHeader(value: unknown, n: number): boolean {
  const header = String(value ?? '').replace(/\s/g, '');
  if (header === '') return false;
  const bounds = header.split('-');
  return bounds.length > 2 || !bounds.every((b) => /^\d+$/.test(b) && Number(b) === n);
}

const AWG_HEADERS = ['h1', 'h2', 'h3', 'h4'] as const;

// Only obfuscation the source turns on is renewed: a vanilla or older-client profile must stay
// one (#6557). I1-I5, padding, timing and the switches are the operator's profile and are kept.
function freshAmneziawgServer(server: JsonRecord): JsonRecord {
  const version = awgClientVersion(server);
  let fresh = renewAmneziawgObfuscation(server, generateAwgObfuscation(version));
  // A 2.0 draw clears the transport grid of its own S4, but a source with S4 off keeps its S4.
  // Kept S1/S2 can make the grid unreachable, so the redraws are capped.
  const renewed = (['s1', 's2', 's3'] as const).filter((s) => isOn(server[s]));
  for (let draws = 1; version === '2.0' && draws < 64; draws++) {
    if (handshakesOffTransportGrid(fresh, renewed)) break;
    fresh = renewAmneziawgObfuscation(server, generateAwgObfuscation(version));
  }
  return fresh;
}

function renewAmneziawgObfuscation(server: JsonRecord, generated: AwgObfuscation): JsonRecord {
  const fresh: JsonRecord = { ...server, ...Wireguard.generateKeypair() };
  const renew = (...fields: (keyof AwgObfuscation)[]) => {
    for (const field of fields) fresh[field] = generated[field];
  };
  if (isOn(server.jc)) renew('jc', 'jmin', 'jmax');
  if (isOn(server.s1)) renew('s1');
  if (isOn(server.s2)) renew('s2');
  // ValidateObfuscation rejects S1 + 56 == S2. With only one side renewed the generator cannot
  // rule that out, so the pair then keeps the source's values, which the backend already accepted.
  if ((Number(fresh.s1) || 0) + 56 === Number(fresh.s2)) {
    fresh.s1 = server.s1;
    fresh.s2 = server.s2;
  }
  if (isOn(server.s3)) renew('s3');
  if (isOn(server.s4)) renew('s4');
  if (server.headerProtectionKey) renew('headerProtectionKey');
  // Custom headers take the draw's form: ranges from the 2.0 generator, single values otherwise.
  AWG_HEADERS.forEach((h, i) => {
    if (isCustomHeader(server[h], i + 1)) renew(h);
  });
  return fresh;
}

// The clone has no clients yet, so no one can depend on these inbound-level secrets (#7559).
// Each comes from the generator the add form uses, so its format matches a new inbound.
function withFreshCredentials(protocol: string, settings: JsonRecord): JsonRecord {
  switch (protocol) {
    case Protocols.WIREGUARD: {
      // The backend prefers a stored public key, so the clone leaves it to be derived anew.
      const { publicKey: _publicKey, pubKey: _pubKey, ...rest } = settings;
      return { ...rest, secretKey: Wireguard.generateKeypair().privateKey };
    }
    case Protocols.AMNEZIAWG:
      // No server block: the backend builds a fresh one on add, so leave it to that.
      if (!isRecord(settings.server)) return settings;
      return { ...settings, server: freshAmneziawgServer(settings.server) };
    case Protocols.SHADOWSOCKS: {
      const method = typeof settings.method === 'string' ? settings.method : undefined;
      return { ...settings, password: RandomUtil.randomShadowsocksPassword(method) };
    }
    case Protocols.HTTP:
    case Protocols.MIXED:
      // auth is kept. A no-auth Mixed row's stored accounts apply once auth is switched to password.
      if (!Array.isArray(settings.accounts)) return settings;
      return { ...settings, accounts: settings.accounts.map(() => createDefaultProxyAccount()) };
    default:
      return settings;
  }
}

// Short IDs are drawn afresh, not checked against the source: an overlap admits no one to a clone
// without clients. Key pair, target and SNI are transport identity an operator may share on purpose.
function cloneStreamSettings(value: unknown): string {
  const stream = coerceInboundJsonField(value);
  const reality = stream.realitySettings;
  if (isRecord(reality) && Array.isArray(reality.shortIds)) {
    const realitySettings = { ...reality, shortIds: RandomUtil.randomShortIds() };
    return JSON.stringify({ ...stream, realitySettings });
  }
  return typeof value === 'string' ? value : JSON.stringify(value ?? {});
}

/*
 * Payload for POST /panel/api/inbounds/add reproducing `dbInbound` as a
 * staged copy: fresh port, empty client list (emails are unique panel-wide
 * and UUIDs must not repeat across nodes), disabled, no tag (the backend
 * regenerates one with the correct per-node prefix), cleared listen (listen
 * addresses are node-local). `nodeId === null` targets the local panel; the
 * field is omitted from the wire payload then, matching the add-form adapter.
 */
export function buildClonePayload(dbInbound: DBInbound, port: number, nodeId: number | null) {
  // A malformed source coerces to {}, so the clone gets just an empty client list.
  const raw = { ...coerceInboundJsonField(dbInbound.settings), clients: [] };
  const clonedSettings = JSON.stringify(withFreshCredentials(dbInbound.protocol, raw));
  const streamSettingsString = cloneStreamSettings(dbInbound.streamSettings);
  const sniffingString =
    typeof dbInbound.sniffing === 'string'
      ? dbInbound.sniffing
      : JSON.stringify(dbInbound.sniffing ?? {});
  return {
    up: 0,
    down: 0,
    total: 0,
    remark: `${dbInbound.remark} (clone)`,
    enable: false,
    expiryTime: 0,
    listen: '',
    port,
    protocol: dbInbound.protocol,
    settings: clonedSettings,
    streamSettings: streamSettingsString,
    sniffing: sniffingString,
    shareAddrStrategy: dbInbound.shareAddrStrategy,
    shareAddr: dbInbound.shareAddr,
    subSortIndex: dbInbound.subSortIndex,
    excludeFromSub: dbInbound.excludeFromSub,
    disableFlow: dbInbound.disableFlow,
    trafficReset: dbInbound.trafficReset,
    trafficResetDay: dbInbound.trafficResetDay,
    preserveClientTraffic: dbInbound.preserveClientTraffic,
    ...(nodeId != null ? { nodeId } : {}),
  };
}

/*
 * Random clone port in the add-form's range, avoiding ports already bound on
 * the target node (client-side pre-check; the backend's node-scoped conflict
 * check stays the final arbiter). A few random tries cover the common sparse
 * case; a target so dense that those all miss falls back to a deterministic
 * scan so a free port is always found when one exists.
 */
export function pickClonePort(used: Set<number> | undefined): number {
  let port = RandomUtil.randomInteger(10000, 60000);
  if (!used) return port;
  for (let attempts = 0; attempts < 20 && used.has(port); attempts++) {
    port = RandomUtil.randomInteger(10000, 60000);
  }
  if (used.has(port)) {
    for (port = 10000; port <= 60000 && used.has(port); port++) {
      /* dense-range scan */
    }
    if (port > 60000) port = RandomUtil.randomInteger(10000, 60000);
  }
  return port;
}
