// Client-side mirror of the backend inbound-tag derivation
// (web/service/port_conflict.go). Keep in sync; inbound-tag.test.ts guards parity.

import { transportListensOnUdp } from './protocol-capabilities';

type TransportBits = number;
const TCP: TransportBits = 1;
const UDP: TransportBits = 2;

function asString(v: unknown): string {
  return typeof v === 'string' ? v : '';
}

export function tlsAlpn(streamSettings: Record<string, unknown> | undefined): string[] {
  const tls = streamSettings?.tlsSettings as { alpn?: unknown } | undefined;
  return Array.isArray(tls?.alpn) ? (tls.alpn as string[]) : [];
}

function inboundTransports({ protocol, streamSettings, settings }: InboundTagInput): TransportBits {
  const stream = transportListensOnUdp(streamSettings, tlsAlpn(streamSettings)) ? UDP : TCP;
  return transportsOver(protocol, streamSettings, settings, stream, stream);
}

// Up to v3.13.5 XHTTP was TCP whatever its ALPN, and a listed "tcp" was TCP over any transport.
function formerTagTransports({
  protocol,
  streamSettings,
  settings,
}: InboundTagInput): TransportBits {
  const stream = transportListensOnUdp(streamSettings, []) ? UDP : TCP;
  return transportsOver(protocol, streamSettings, settings, stream, TCP);
}

// Takes the socket the transport opens, and the one it opens for a "tcp" listed in the settings.
function transportsOver(
  protocol: string,
  streamSettings: Record<string, unknown> | undefined,
  settings: Record<string, unknown> | undefined,
  stream: TransportBits,
  listedTcp: TransportBits,
): TransportBits {
  if (
    protocol === 'hysteria' ||
    protocol === 'wireguard' ||
    protocol === 'amneziawg' ||
    protocol === 'tuic'
  )
    return UDP;
  if (protocol === 'masque') return masqueTransports(streamSettings);

  let bits: TransportBits = stream;

  if (settings) {
    if (protocol === 'shadowsocks' || protocol === 'tunnel') {
      const key = protocol === 'tunnel' ? 'allowedNetwork' : 'network';
      const n = asString(settings[key]);
      if (n !== '') {
        bits = 0;
        for (const part of n.split(',')) {
          const p = part.trim();
          if (p === 'tcp') bits |= listedTcp;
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
  const alpn = tlsAlpn(streamSettings);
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

function tagFor(input: InboundTagInput, bits: TransportBits): string {
  return (
    nodeTagPrefix(input.nodeId) + baseInboundTag(input.port ?? 0) + '-' + transportTagSuffix(bits)
  );
}

function isNumberedTag(tag: string, base: string): boolean {
  if (tag === base) return true;
  const prefix = `${base}-`;
  return tag.startsWith(prefix) && /^[0-9]+$/.test(tag.slice(prefix.length));
}

export function composeInboundTag(input: InboundTagInput): string {
  return tagFor(input, inboundTransports(input));
}

export function isAutoInboundTag(tag: string, input: InboundTagInput): boolean {
  return tag === '' || isNumberedTag(tag, composeInboundTag(input));
}

export function isFormerAutoInboundTag(tag: string, input: InboundTagInput): boolean {
  return isNumberedTag(tag, tagFor(input, formerTagTransports(input)));
}
