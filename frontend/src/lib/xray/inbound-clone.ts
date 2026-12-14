import { RandomUtil, Wireguard } from '@/utils';
import { generateAwgObfuscation } from '@/lib/xray/amneziawg-obfuscation';
import {
  createDefaultInboundSettings,
  createDefaultProxyAccount,
} from '@/lib/xray/inbound-defaults';
import { coerceInboundJsonField, type DBInbound } from '@/models/dbinbound';
import { Protocols } from '@/schemas/primitives';

type JsonRecord = Record<string, unknown>;

function isRecord(value: unknown): value is JsonRecord {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

// I1-I5, padding, timing and the trailer/cookie switches are the operator's mimicry and
// client-compatibility profile, so only the values that fingerprint the server are renewed.
function freshAmneziawgServer(server: JsonRecord): JsonRecord {
  const { jc, jmin, jmax, s1, s2, s3, s4, h1, h2, h3, h4, headerProtectionKey } =
    generateAwgObfuscation();
  const { privateKey, publicKey } = Wireguard.generateKeypair();
  const fresh: JsonRecord = { privateKey, publicKey, jc, jmin, jmax, s1, s2, h1, h2, h3, h4 };
  // Left unset in the source, these stay unset so clients that lack them still connect.
  if (server.s3) fresh.s3 = s3;
  if (server.s4) fresh.s4 = s4;
  if (server.headerProtectionKey) fresh.headerProtectionKey = headerProtectionKey;
  return { ...server, ...fresh };
}

// The clone has no clients yet, so no one can depend on these inbound-level secrets (#7559).
// Each comes from the generator the add form uses, so its format matches a new inbound.
function withFreshCredentials(protocol: string, settings: JsonRecord): JsonRecord {
  switch (protocol) {
    case Protocols.WIREGUARD:
      return { ...settings, secretKey: Wireguard.generateKeypair().privateKey };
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
      if (!Array.isArray(settings.accounts)) return settings;
      return { ...settings, accounts: settings.accounts.map(() => createDefaultProxyAccount()) };
    default:
      return settings;
  }
}

// Only Reality short IDs are renewed: the key pair, target and SNI are transport
// identity an operator may share on purpose, and the form rotates them on demand.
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
  let clonedSettings: string;
  try {
    const raw = { ...coerceInboundJsonField(dbInbound.settings) };
    raw.clients = [];
    clonedSettings = JSON.stringify(withFreshCredentials(dbInbound.protocol, raw));
  } catch {
    const fallback = createDefaultInboundSettings(dbInbound.protocol);
    clonedSettings = fallback ? JSON.stringify(fallback, null, 2) : '{}';
  }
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
