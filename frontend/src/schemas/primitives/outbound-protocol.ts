// xray-core lowercases a protocol id before it resolves the handler, so a
// template pasted as "Freedom" still runs as the freedom outbound.
export function isOutboundProtocol(
  outbound: { protocol?: unknown } | null | undefined,
  id: string,
): boolean {
  const protocol = outbound?.protocol;
  return typeof protocol === 'string' && protocol.toLowerCase() === id;
}

export const OutboundProtocols = Object.freeze({
  Freedom: 'freedom',
  Blackhole: 'blackhole',
  DNS: 'dns',
  VMess: 'vmess',
  VLESS: 'vless',
  Trojan: 'trojan',
  Shadowsocks: 'shadowsocks',
  Wireguard: 'wireguard',
  AmneziaWG: 'amneziawg',
  OpenVPN: 'openvpn',
  Hysteria: 'hysteria',
  Masque: 'masque',
  Socks: 'socks',
  HTTP: 'http',
  Loopback: 'loopback',
});

export const OutboundDomainStrategies = Object.freeze([
  'AsIs',
  'UseIP',
  'UseIPv4',
  'UseIPv6',
  'UseIPv6v4',
  'UseIPv4v6',
  'ForceIP',
  'ForceIPv6v4',
  'ForceIPv6',
  'ForceIPv4v6',
  'ForceIPv4',
] as const);

export type OutboundDomainStrategy = (typeof OutboundDomainStrategies)[number];

// The core's own second names for two outbounds; the panel stores the first ones.
const OUTBOUND_PROTOCOL_ALIASES: Readonly<Record<string, string>> = {
  direct: OutboundProtocols.Freedom,
  block: OutboundProtocols.Blackhole,
};

export function canonicalOutboundProtocol(protocol: string): string {
  const id = protocol.toLowerCase();
  return Object.hasOwn(OUTBOUND_PROTOCOL_ALIASES, id) ? OUTBOUND_PROTOCOL_ALIASES[id] : id;
}
