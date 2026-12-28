// Client-side mirror of the backend inbound-tag derivation
// (web/service/port_conflict.go). Keep in sync; inbound-tag.test.ts guards parity.

type TransportBits = number;
const TCP: TransportBits = 1;
const UDP: TransportBits = 2;

function asString(v: unknown): string {
  return typeof v === 'string' ? v : '';
}

export function tsubasaConfiguredTransport(
  settings: Record<string, unknown> | undefined,
): 'udp' | 'faketcp' | 'auto' | 'unknown' {
  const server = settings?.server;
  if (server == null) return 'udp';
  if (typeof server !== 'object' || Array.isArray(server)) return 'unknown';
  const mode = (server as Record<string, unknown>).transport;
  if (mode === undefined) return 'udp';
  return mode === 'udp' || mode === 'faketcp' || mode === 'auto' ? mode : 'unknown';
}
function inboundTransports(
  protocol: string,
  streamSettings: Record<string, unknown> | undefined,
  settings: Record<string, unknown> | undefined,
): TransportBits {
  if (
    protocol === 'hysteria' ||
    protocol === 'wireguard' ||
    protocol === 'amneziawg' ||
    protocol === 'tuic'
  )
    return UDP;
  if (protocol === 'tsubasa') {
    const mode = tsubasaConfiguredTransport(settings);
    return mode === 'udp' ? UDP : mode === 'faketcp' ? TCP : TCP | UDP;
  }
  if (protocol === 'masque') return masqueTransports(streamSettings);

  let bits: TransportBits = 0;
  const network = asString(streamSettings?.network);
  if (network === 'kcp' || network === 'quic') bits |= UDP;
  else bits |= TCP;

  if (settings) {
    if (protocol === 'shadowsocks' || protocol === 'tunnel') {
      const key = protocol === 'tunnel' ? 'allowedNetwork' : 'network';
      const n = asString(settings[key]);
      if (n !== '') {
        bits = 0;
        for (const part of n.split(',')) {
          const p = part.trim();
          if (p === 'tcp') bits |= TCP;
          else if (p === 'udp') bits |= UDP;
        }
      }
    } else if (protocol === 'mixed') {
      if (settings.udp === true) bits |= UDP;
    }
  }

  if (bits === 0) bits = TCP;
  return bits;
}

// MASQUE listens HTTP/2 on TCP when the ALPN offers h2, HTTP/3 on UDP when it offers
// h3 or does not offer h2.
function masqueTransports(streamSettings: Record<string, unknown> | undefined): TransportBits {
  const tls = streamSettings?.tlsSettings as { alpn?: unknown } | undefined;
  const alpn = Array.isArray(tls?.alpn) ? (tls.alpn as unknown[]) : [];
  const h2 = alpn.includes('h2');
  let bits: TransportBits = 0;
  if (h2) bits |= TCP;
  if (!h2 || alpn.includes('h3')) bits |= UDP;
  return bits;
}

function transportTagSuffix(bits: TransportBits): string {
  if (bits === TCP) return 'tcp';
  if (bits === UDP) return 'udp';
  if (bits === (TCP | UDP)) return 'tcpudp';
  return 'any';
}

function baseInboundTag(port: number): string {
  return `in-${port}`;
}

function nodeTagPrefix(nodeId: number | null | undefined): string {
  return nodeId == null ? '' : `n${nodeId}-`;
}

export interface InboundTagInput {
  port: number;
  nodeId: number | null | undefined;
  protocol: string;
  streamSettings?: Record<string, unknown>;
  settings?: Record<string, unknown>;
}

export function composeInboundTag(input: InboundTagInput): string {
  const bits = inboundTransports(input.protocol, input.streamSettings, input.settings);
  return (
    nodeTagPrefix(input.nodeId) + baseInboundTag(input.port ?? 0) + '-' + transportTagSuffix(bits)
  );
}

export function isAutoInboundTag(tag: string, input: InboundTagInput): boolean {
  if (tag === '') return true;
  const base = composeInboundTag(input);
  if (tag === base) return true;
  const prefix = `${base}-`;
  if (!tag.startsWith(prefix)) return false;
  const suffix = tag.slice(prefix.length);
  return suffix !== '' && /^[0-9]+$/.test(suffix);
}
