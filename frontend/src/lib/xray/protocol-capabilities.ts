// Pure-function ports of the legacy Inbound class capability predicates
// (canEnableTls, canEnableReality, canEnableTlsFlow, canEnableStream,
// canEnableVisionSeed, isSS2022). Each accepts the minimal
// slice of an InboundFormValues it needs, so the same predicate can be
// called against a partial-row, a full form value, or a hand-built test
// fixture without the caller projecting a whole object.

const TLS_ELIGIBLE_PROTOCOLS = ['vmess', 'vless', 'trojan', 'shadowsocks'];
const TLS_NETWORKS = ['tcp', 'ws', 'http', 'grpc', 'httpupgrade', 'xhttp'];
const REALITY_ELIGIBLE_PROTOCOLS = ['vless', 'trojan'];
const REALITY_NETWORKS = ['tcp', 'http', 'grpc', 'xhttp'];
const STREAM_PROTOCOLS = [
  'vmess',
  'vless',
  'trojan',
  'shadowsocks',
  'hysteria',
  'wireguard',
  'tunnel',
  'masque',
];
// The core dials an upstream HTTP or SOCKS proxy through the outbound's stream, TLS included.
// Outbound only: what an inbound of these protocols may have is decided by the lists above.
const PROXY_OUTBOUND_PROTOCOLS = ['http', 'socks'];
const VISION_FLOW = 'xtls-rprx-vision';
const SS_2022_PREFIX = '2022';

export interface CapabilityProtocolSlice {
  protocol: string;
  settings?: { encryption?: string; decryption?: string; network?: string };
  streamSettings?: { network?: string; security?: string };
}

export interface CapabilityVlessSlice extends CapabilityProtocolSlice {
  settings?: { encryption?: string; decryption?: string; clients?: { flow?: string }[] };
}

export interface CapabilityShadowsocksSlice extends CapabilityProtocolSlice {
  settings?: { encryption?: string; method?: string };
}

export function canEnableTls(values: CapabilityProtocolSlice): boolean {
  if (values.protocol === 'hysteria' || values.protocol === 'masque') return true;
  if (!TLS_ELIGIBLE_PROTOCOLS.includes(values.protocol)) return false;
  return TLS_NETWORKS.includes(values.streamSettings?.network ?? '');
}

// An XDRIVE stream's tlsSettings shape only its HTTPS calls to the storage API (SNI, uTLS
// fingerprint). The core reads them on listeners too, but the panel offers them to outbounds alone.
export function canEnableOutboundTls(values: CapabilityProtocolSlice): boolean {
  if (canEnableTls(values)) return true;
  const network = values.streamSettings?.network ?? '';
  if (PROXY_OUTBOUND_PROTOCOLS.includes(values.protocol)) return TLS_NETWORKS.includes(network);
  return TLS_ELIGIBLE_PROTOCOLS.includes(values.protocol) && network === 'xdrive';
}

// xray-core dials hysteria over QUIC, and masque too unless its ALPN offers h2 without h3
// (transport/internet/masque/dialer.go usesHTTP2).
export function dialsOverQuic(network: string | undefined, alpn: readonly string[] = []): boolean {
  if (network === 'hysteria') return true;
  return network === 'masque' && !(alpn.includes('h2') && !alpn.includes('h3'));
}

// Whether a transport opens a UDP socket for the TCP side of a proxy, as the core's listeners do.
export function transportListensOnUdp(
  stream: { network?: string; security?: string } | undefined,
  alpn: readonly string[],
): boolean {
  const { network, security } = stream ?? {};
  if (network === 'xhttp') return security === 'tls' && alpn.length === 1 && alpn[0] === 'h3';
  return network === 'kcp' || network === 'quic';
}

// Shadowsocks opens a socket of its own for native UDP, which these transports already use.
export function opensUdpPortTwice(
  values: CapabilityProtocolSlice,
  alpn: readonly string[],
): boolean {
  return (
    values.protocol === 'shadowsocks' &&
    values.settings?.network === 'tcp,udp' &&
    transportListensOnUdp(values.streamSettings, alpn)
  );
}

// Whether an inbound accepts no TCP connection at all, so nothing read from one applies to it.
export function listensOnUdpOnly(
  values: CapabilityProtocolSlice,
  alpn: readonly string[],
): boolean {
  if (values.protocol === 'wireguard' || values.protocol === 'hysteria') return true;
  if (values.protocol === 'masque') return !alpn.includes('h2');
  return transportListensOnUdp(values.streamSettings, alpn);
}

// Reports whether a TLS target dials a single TCP endpoint for automatic cert probing
// (conservatively excludes QUIC, XHTTP, and XDRIVE transports).
export function supportsTcpTlsCertProbe(
  protocol: string | undefined,
  network: string | undefined,
  alpn: readonly string[] = [],
): boolean {
  if (!protocol || !network) return false;
  if (network === 'xhttp' || network === 'xdrive') return false;
  if (protocol === 'masque' && network !== 'masque') return false;
  if (dialsOverQuic(protocol, alpn) || dialsOverQuic(network, alpn)) return false;
  return canEnableOutboundTls({ protocol, streamSettings: { network } });
}

export function canEnableReality(values: CapabilityProtocolSlice): boolean {
  const network = values.streamSettings?.network ?? '';
  // Shadowsocks native UDP is a separate transport that REALITY does not wrap.
  if (values.protocol === 'shadowsocks') {
    return network === 'tcp' && values.settings?.network === 'tcp';
  }
  if (values.protocol === 'vmess')
    return network === 'tcp' || network === 'grpc' || network === 'xhttp';
  if (!REALITY_ELIGIBLE_PROTOCOLS.includes(values.protocol)) return false;
  return REALITY_NETWORKS.includes(network);
}

export function canEnableOutboundReality(values: CapabilityProtocolSlice): boolean {
  if (canEnableReality(values)) return true;
  const network = values.streamSettings?.network ?? '';
  return PROXY_OUTBOUND_PROTOCOLS.includes(values.protocol) && REALITY_NETWORKS.includes(network);
}

// VLESS encryption (vlessenc / ML-KEM) is on when encryption or decryption holds
// a generated value (e.g. "mlkem768x25519plus.native.0rtt.<key>") rather than
// the "none"/"" sentinel. The value is never the literal "vlessenc" (that is the
// `xray vlessenc` subcommand). decryption is the server-side value; encryption is
// stored for link generation — either being set means it is on.
function hasVlessEncryption(settings: CapabilityProtocolSlice['settings']): boolean {
  const isSet = (v?: string) => v != null && v !== '' && v !== 'none';
  return isSet(settings?.encryption) || isSet(settings?.decryption);
}

// xray-core 26.10.17 (#7182) refuses a VLESS flow on XDRIVE, encrypted or not.
export function canEnableTlsFlow(values: CapabilityProtocolSlice): boolean {
  if (values.protocol !== 'vless') return false;
  const network = values.streamSettings?.network;
  const security = values.streamSettings?.security;

  if (network === 'xdrive') return false;

  // Classic XTLS Vision: raw TCP carried over TLS or REALITY.
  const normalizedNetwork = network?.toLowerCase();
  if (
    (normalizedNetwork === 'tcp' || normalizedNetwork === 'raw') &&
    (security === 'tls' || security === 'reality')
  ) {
    return true;
  }

  // xray-core runs Vision inside VLESS encryption (encryption.CommonConn) on any transport.
  return hasVlessEncryption(values.settings);
}

// An HTTP or Mixed inbound takes TLS and socket options over plain TCP, no other transport or security.
export function isProxyInbound(protocol: string): boolean {
  return protocol === 'http' || protocol === 'mixed';
}

export function canEnableStream(values: { protocol: string }): boolean {
  return STREAM_PROTOCOLS.includes(values.protocol);
}

// Whether the panel offers a choice of transport, so a stream that names none means the core's RAW.
export function hasTransportChoice(protocol: string): boolean {
  return TLS_ELIGIBLE_PROTOCOLS.includes(protocol);
}

export function canEnableOutboundStream(values: { protocol: string }): boolean {
  return canEnableStream(values) || PROXY_OUTBOUND_PROTOCOLS.includes(values.protocol);
}

// mtproto and amneziawg are served by an external process/interface, not
// Xray, so the Xray sniffing block does not apply to either. Every other
// inbound supports sniffing.
const VIRTUAL_TUNNEL_PROTOCOLS = ['openvpn'];
export function isVirtualTunnelProtocol(protocol: string): boolean {
  return VIRTUAL_TUNNEL_PROTOCOLS.includes(protocol);
}
export function canEnableSniffing(values: { protocol: string }): boolean {
  return (
    values.protocol !== 'mtproto' &&
    values.protocol !== 'amneziawg' &&
    values.protocol !== 'tuic' &&
    !isVirtualTunnelProtocol(values.protocol)
  );
}

// Vision seed applies only when XTLS Vision (TCP/TLS) flow is selected
// AND at least one VLESS client uses the vision flow. Excludes UDP variant.
export function canEnableVisionSeed(values: CapabilityVlessSlice): boolean {
  if (!canEnableTlsFlow(values)) return false;
  const clients = values.settings?.clients;
  if (!Array.isArray(clients)) return false;
  return clients.some((c) => c?.flow === VISION_FLOW);
}

export function isSS2022(values: CapabilityShadowsocksSlice): boolean {
  const method = values.protocol === 'shadowsocks' ? (values.settings?.method ?? '') : '';
  return method.substring(0, 4) === SS_2022_PREFIX;
}
