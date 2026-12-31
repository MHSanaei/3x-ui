import { tlsAlpn } from '@/lib/xray/inbound-tag';
import { transportListensOnUdp } from '@/lib/xray/protocol-capabilities';
import { coerceInboundJsonField } from '@/models/dbinbound';
import type { HostRecord } from '@/schemas/api/host';
import { foldSettingsAliases } from '@/schemas/protocols/inbound';

import type { StreamHints } from './types';

export function readStreamHints(streamSettings: unknown): StreamHints {
  const stream = coerceInboundJsonField(streamSettings) as { network?: string; security?: string };
  return {
    network: stream.network ?? '',
    isTls: stream.security === 'tls',
    isReality: stream.security === 'reality',
    isUdp: transportListensOnUdp(stream, tlsAlpn(stream)),
  };
}

// Display label for a network value. All known transports render in
// upper-case for visual consistency with the TCP/UDP/TLS/Reality tags
// already shown alongside; compound names (`httpupgrade`, `splithttp`,
// `xhttp`) get a tiny touch of casing so they don't read as one word.
export function networkLabel(network: string): string {
  const n = (network || '').toLowerCase();
  if (!n) return 'TCP';
  switch (n) {
    case 'httpupgrade':
      return 'HTTPUpgrade';
    case 'splithttp':
      return 'SplitHTTP';
    case 'xhttp':
      return 'XHTTP';
  }
  return n.toUpperCase();
}

// Shadowsocks and Tunnel keep their L4 list in settings, apart from streamSettings. A stored row can
// hold any shape the core reads it in, an array included.
function commaNetworkLabel(protocol: string, settings: unknown, key: string): string {
  const folded = foldSettingsAliases(protocol, coerceInboundJsonField(settings));
  const list = (folded as Record<string, unknown>)[key];
  return typeof list === 'string' && list !== '' ? list.toUpperCase() : 'TCP';
}

export function shadowsocksNetworkLabel(settings: unknown): string {
  return commaNetworkLabel('shadowsocks', settings, 'network');
}

export function tunnelNetworkLabel(settings: unknown): string {
  return commaNetworkLabel('tunnel', settings, 'allowedNetwork');
}

// Mixed (socks+http combo) is always TCP at L4; settings.udp=true adds
// UDP-associate support on the same port (SOCKS5 UDP).
export function mixedNetworkLabel(settings: unknown): string {
  const st = coerceInboundJsonField(settings) as { udp?: boolean };
  return st.udp ? 'TCP,UDP' : 'TCP';
}

export function isInboundMultiUser(record: { protocol: string }): boolean {
  switch (record.protocol) {
    case 'vmess':
    case 'vless':
    case 'trojan':
    case 'shadowsocks':
    case 'hysteria':
    case 'mtproto':
    case 'wireguard':
    case 'amneziawg':
    case 'tuic':
    case 'masque':
    case 'openvpn':
      return true;
    default:
      return false;
  }
}

/** Max host remarks shown inline before truncating with "+N". */
export const HOST_REMARK_VISIBLE_LIMIT = 2;

/** Join Host Group remarks onto inbound ids using existing /hosts/list fields. */
export function buildHostRemarksByInboundId(
  hosts: Pick<HostRecord, 'remark' | 'inboundIds' | 'hosts' | 'isDisabled'>[],
): Map<number, string[]> {
  const map = new Map<number, string[]>();
  for (const host of hosts) {
    if (host.isDisabled) continue;
    const addressFallback = Array.isArray(host.hosts)
      ? host.hosts.map((h) => (h || '').trim()).find(Boolean) || ''
      : '';
    const label = (host.remark || '').trim() || addressFallback;
    if (!label) continue;
    for (const inboundId of host.inboundIds || []) {
      if (!Number.isFinite(inboundId)) continue;
      const list = map.get(inboundId) ?? [];
      if (!list.includes(label)) list.push(label);
      map.set(inboundId, list);
    }
  }
  return map;
}

export function formatHostRemarksLabel(
  remarks: string[],
  visibleLimit = HOST_REMARK_VISIBLE_LIMIT,
): { display: string; full: string } {
  const full = remarks.join(', ');
  if (remarks.length <= visibleLimit) {
    return { display: full, full };
  }
  const visible = remarks.slice(0, visibleLimit).join(', ');
  const more = remarks.length - visibleLimit;
  return { display: `${visible}, +${more}`, full };
}
