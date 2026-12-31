import { createDefaultDNSOutboundSettings } from '@/lib/xray/outbound-defaults';
import { rawOutboundToFormValues } from '@/lib/xray/outbound-form-adapter';
import {
  canEnableOutboundReality,
  canEnableOutboundStream,
  canEnableOutboundTls,
} from '@/lib/xray/protocol-capabilities';
import { udpMaskChoice, XDNS_KCP_MTU } from '@/lib/xray/udp-mask-choice';
import type { OutboundFormValues } from '@/schemas/forms/outbound-form';
import { XDriveStreamSettingsSchema } from '@/schemas/protocols/stream/xdrive';

import { networkOptionsFor } from './outbound-form-constants';

// Per-network bootstrap. Mirrors the legacy class constructors so the
// initial state for each transport matches what xray-core expects.
export function newStreamSlice(network: string): Record<string, unknown> {
  switch (network) {
    case 'tcp':
      return { network: 'tcp', tcpSettings: { header: { type: 'none' } } };
    case 'kcp':
      return {
        network: 'kcp',
        kcpSettings: {
          mtu: 1350,
          tti: 20,
          uplinkCapacity: 5,
          downlinkCapacity: 20,
          cwndMultiplier: 1,
          maxSendingWindow: 2097152,
        },
      };
    case 'ws':
      return {
        network: 'ws',
        wsSettings: { path: '/', host: '', headers: {}, heartbeatPeriod: 0 },
      };
    case 'grpc':
      return {
        network: 'grpc',
        grpcSettings: { serviceName: '', authority: '', multiMode: false },
      };
    case 'httpupgrade':
      return {
        network: 'httpupgrade',
        httpupgradeSettings: { path: '/', host: '', headers: {} },
      };
    case 'xhttp':
      return {
        network: 'xhttp',
        xhttpSettings: {
          path: '/',
          host: '',
          mode: '',
          headers: [],
          xPaddingBytes: '100-1000',
        },
      };
    case 'hysteria':
      return {
        network: 'hysteria',
        hysteriaSettings: {
          version: 2,
          auth: '',
          udpIdleTimeout: 60,
        },
      };
    case 'xdrive':
      return { network: 'xdrive', xdriveSettings: XDriveStreamSettingsSchema.parse({}) };
    case 'masque':
      return { network: 'masque', masqueSettings: {} };
    default:
      return { network: 'tcp', tcpSettings: { header: { type: 'none' } } };
  }
}

// Hysteria2 always rides its own QUIC transport with TLS — the panel never
// offers another transport or 'none' security for it.
export function hysteriaStreamSlice(): Record<string, unknown> {
  return {
    ...newStreamSlice('hysteria'),
    security: 'tls',
    tlsSettings: {
      serverName: '',
      alpn: ['h3'],
      fingerprint: '',
      echConfigList: '',
      verifyPeerCertByName: '',
      pinnedPeerCertSha256: '',
    },
  };
}

// MASQUE needs TLS (xray-core refuses it otherwise) and dials HTTP/3 unless the ALPN
// offers h2 alone, so it starts on h3 like Hysteria.
export function masqueStreamSlice(): Record<string, unknown> {
  const { tlsSettings } = hysteriaStreamSlice();
  return { ...newStreamSlice('masque'), security: 'tls', tlsSettings };
}

type Mask = { type?: string };
type QuicParams = { congestion?: unknown };

// The core reads the name in any case.
function runsCongestion(network: string, congestion: unknown): boolean {
  const name = String(congestion ?? '').toLowerCase();
  if (name === 'brutal') return network === 'hysteria';
  return name !== 'force-brutal' || network !== 'xdrive';
}

// Socket options and masks belong to no transport. What breaks the new one stays behind: masks its
// form does not offer, mkcp-legacy off the mKCP packets it wraps, a congestion control Xray refuses.
function carriedOver(
  stream: Record<string, unknown>,
  protocol: string,
  network: string,
): Record<string, unknown> {
  const kept: Record<string, unknown> = {};
  if (stream.sockopt) kept.sockopt = stream.sockopt;
  if (stream.finalmask) {
    const masks = { ...(stream.finalmask as { udp?: Mask[]; quicParams?: QuicParams }) };
    const offered: (string | undefined)[] = udpMaskChoice(protocol, network, 'client').types;
    const works = ({ type }: Mask) =>
      offered.includes(type) && (network === 'kcp' || type !== 'mkcp-legacy');
    if (Array.isArray(masks.udp)) masks.udp = masks.udp.filter(works);
    if (!runsCongestion(network, masks.quicParams?.congestion)) {
      masks.quicParams = { ...masks.quicParams, congestion: undefined };
    }
    kept.finalmask = masks;
  }
  return kept;
}

// The security stays only where the form offers it; elsewhere it would go along unseen.
function offeredSecurity(protocol: string, network: string, security: string): string {
  const target = { protocol, streamSettings: { network, security } };
  if (security === 'tls' && !canEnableOutboundTls(target)) return 'none';
  if (security === 'reality' && !canEnableOutboundReality(target)) return 'none';
  return security;
}

// Swaps the per-network settings and carries over what the new network can still use. Dropping
// tlsSettings here silently wiped the spoofed SNI on save (#4791).
export function applyNetworkChange(
  protocol: string,
  prevStream: Record<string, unknown> | undefined,
  next: string,
): Record<string, unknown> {
  const stream = prevStream ?? {};
  const newSecurity = offeredSecurity(protocol, next, (stream.security as string) ?? 'none');
  const newStream: Record<string, unknown> = {
    ...newStreamSlice(next),
    ...carriedOver(stream, protocol, next),
    security: newSecurity,
  };
  const { udp } = (newStream.finalmask ?? {}) as { udp?: Mask[] };
  if (next === 'kcp' && udp?.some(({ type }) => type === 'xdns')) {
    newStream.kcpSettings = { ...(newStream.kcpSettings as object), mtu: XDNS_KCP_MTU };
  }
  if (newSecurity === 'tls' && stream.tlsSettings) {
    const tls = stream.tlsSettings as { alpn?: string[] };
    const seeded = newTlsAlpn(protocol, stream.network as string);
    const isSeed = seeded.length > 0 && tls.alpn?.join() === seeded.join();
    newStream.tlsSettings = isSeed ? { ...tls, alpn: newTlsAlpn(protocol, next) } : tls;
  } else if (newSecurity === 'reality' && stream.realitySettings)
    newStream.realitySettings = stream.realitySettings;
  return newStream;
}

export function buildAddModeValues(): OutboundFormValues {
  return rawOutboundToFormValues({});
}

export function newProtocolValues(protocol: string): OutboundFormValues {
  const settings = protocol === 'dns' ? createDefaultDNSOutboundSettings() : undefined;
  return rawOutboundToFormValues({ protocol, settings });
}

// An HTTP proxy that picks h2 gets its CONNECT over h2, which not every proxy serves on RAW TLS.
export function newTlsAlpn(protocol: string, network: string): string[] {
  return protocol === 'http' && network === 'tcp' ? ['http/1.1'] : [];
}

// What a stream keeps when the outbound moves to another protocol: only what that one can show.
export function streamForProtocol(
  protocol: string,
  prevStream: Record<string, unknown> | undefined,
): Record<string, unknown> {
  const stream = prevStream ?? {};
  if (protocol === 'hysteria') {
    return { ...hysteriaStreamSlice(), ...carriedOver(stream, protocol, 'hysteria') };
  }
  if (protocol === 'masque') {
    return { ...masqueStreamSlice(), ...carriedOver(stream, protocol, 'masque') };
  }
  if (protocol === 'wireguard' || !canEnableOutboundStream({ protocol })) {
    const kept: Record<string, unknown> = {};
    if (stream.sockopt) kept.sockopt = stream.sockopt;
    if (stream.finalmask && protocol === 'freedom') kept.finalmask = stream.finalmask;
    return kept;
  }
  const network = (stream.network as string) ?? '';
  if (network && !networkOptionsFor(protocol).some(({ value }) => value === network)) {
    return { ...newStreamSlice('tcp'), ...carriedOver(stream, protocol, 'tcp'), security: 'none' };
  }
  const next = { ...stream, ...carriedOver(stream, protocol, network || 'tcp') };
  const security = (stream.security as string) ?? 'none';
  if (offeredSecurity(protocol, network || 'tcp', security) !== security) {
    const { tlsSettings: _tls, realitySettings: _reality, ...rest } = next;
    return { ...rest, security: 'none' };
  }
  const tls = stream.tlsSettings as { alpn?: unknown } | undefined;
  const alpn = newTlsAlpn(protocol, network);
  if (tls && alpn.length > 0 && !(Array.isArray(tls.alpn) && tls.alpn.length > 0)) {
    return { ...next, tlsSettings: { ...tls, alpn } };
  }
  return next;
}
