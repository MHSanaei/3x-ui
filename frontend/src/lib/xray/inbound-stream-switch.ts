import {
  canEnableReality,
  canEnableStream,
  canEnableTls,
  type CapabilityProtocolSlice,
} from '@/lib/xray/protocol-capabilities';
import { defaultTlsAlpn } from '@/lib/xray/inbound-tls-defaults';

type Stream = Record<string, unknown>;

const PLAIN_TCP: Stream = { network: 'tcp', security: 'none', tcpSettings: {} };
// Transports that one protocol alone offers in the inbound form.
const OWN_TRANSPORT: Record<string, string> = {
  hysteria: 'hysteria',
  masque: 'masque',
  xdrive: 'vless',
};

interface Origin {
  protocol: string;
  network?: string;
}

// An ALPN list still at the old default follows the transport; one the operator chose stays, unless
// the new transport speaks HTTP/1.1 only.
function carriedAlpn(alpn: unknown, from: Origin, target: CapabilityProtocolSlice): unknown {
  const next = defaultTlsAlpn(target.streamSettings?.network, target.protocol);
  const untouched =
    Array.isArray(alpn) && alpn.join() === defaultTlsAlpn(from.network, from.protocol).join();
  return untouched || !next.includes('h2') ? next : alpn;
}

/** Carries TLS or REALITY to another protocol or transport, or clears it where it is not offered. */
export function carrySecurity(
  stream: Stream,
  from: Origin,
  target: CapabilityProtocolSlice,
): Stream {
  if (stream.security === 'reality' && canEnableReality(target)) return stream;
  if (stream.security === 'tls' && canEnableTls(target)) {
    const tls = (stream.tlsSettings ?? {}) as Stream;
    return { ...stream, tlsSettings: { ...tls, alpn: carriedAlpn(tls.alpn, from, target) } };
  }
  const { tlsSettings: _tls, realitySettings: _reality, ...rest } = stream;
  return { ...rest, security: 'none' };
}

/** What is left of a new inbound's stream once another protocol is picked for it. */
export function streamForProtocol(
  current: Stream | undefined,
  from: string,
  protocol: string,
  settings?: CapabilityProtocolSlice['settings'],
): Stream | undefined {
  if (!canEnableStream({ protocol })) return undefined;
  const network = typeof current?.network === 'string' ? current.network : '';
  const owner = OWN_TRANSPORT[network];
  if (!current || !network || (owner && owner !== protocol)) return { ...PLAIN_TCP };
  const target = { protocol, settings, streamSettings: { network } };
  return carrySecurity(current, { protocol: from, network }, target);
}
