import {
  canEnableReality,
  canEnableStream,
  canEnableTls,
  type CapabilityProtocolSlice,
} from '@/lib/xray/protocol-capabilities';

type Stream = Record<string, unknown>;

const PLAIN_TCP: Stream = { network: 'tcp', security: 'none', tcpSettings: {} };
// Transports that one protocol alone offers in the inbound form.
const OWN_TRANSPORT: Record<string, string> = {
  hysteria: 'hysteria',
  masque: 'masque',
  xdrive: 'vless',
};

/** Drops a TLS or REALITY block the target does not offer: its form has no control to repair it. */
export function withOfferedSecurity(stream: Stream, target: CapabilityProtocolSlice): Stream {
  const offered =
    (stream.security === 'tls' && canEnableTls(target)) ||
    (stream.security === 'reality' && canEnableReality(target));
  if (offered) return stream;
  const { tlsSettings: _tls, realitySettings: _reality, ...rest } = stream;
  return { ...rest, security: 'none' };
}

/** What is left of a new inbound's stream once another protocol is picked for it. */
export function streamForProtocol(
  current: Stream | undefined,
  protocol: string,
  settings?: CapabilityProtocolSlice['settings'],
): Stream | undefined {
  if (!canEnableStream({ protocol })) return undefined;
  const network = typeof current?.network === 'string' ? current.network : '';
  const owner = OWN_TRANSPORT[network];
  if (!current || !network || (owner && owner !== protocol)) return { ...PLAIN_TCP };
  return withOfferedSecurity(current, { protocol, settings, streamSettings: { network } });
}
