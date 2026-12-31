import type { UdpMaskType } from '@/schemas/protocols/stream/finalmask';

/** The mKCP packet size at which xDNS answers still fit; at the default a transfer stalls. */
export const XDNS_KCP_MTU = 900;

export interface UdpMaskChoice {
  types: UdpMaskType[];
  initial: UdpMaskType;
}

// What each carrier was seen to work with on core 26.12.22: QUIC packets overflow xDNS answers, a
// Shadowsocks listener takes noise for a client, and a storage API undoes no mask at all.
export function udpMaskChoice(
  protocol: string,
  network: string,
  side: 'server' | 'client',
): UdpMaskChoice {
  const oneSided: UdpMaskType[] = side === 'client' ? ['udphop', 'turn'] : ['filter'];
  const all: UdpMaskType[] = [
    'salamander',
    'mkcp-legacy',
    'xdns',
    'xicmp',
    'realm',
    'header-custom',
    'noise',
    'sudoku',
    ...oneSided,
  ];
  const without = (...excluded: UdpMaskType[]) => all.filter((type) => !excluded.includes(type));
  switch (protocol) {
    case 'freedom':
      return { types: all, initial: 'turn' };
    case 'wireguard':
      return { types: all, initial: 'salamander' };
    case 'hysteria':
    case 'masque':
      return { types: without('xdns', 'xicmp'), initial: 'salamander' };
  }
  if (network === 'xdrive') return { types: ['noise'], initial: 'noise' };
  if (protocol === 'shadowsocks' && network !== 'kcp' && network !== 'xhttp') {
    return { types: without('xdns', 'xicmp', 'realm', 'noise'), initial: 'salamander' };
  }
  return { types: all, initial: 'mkcp-legacy' };
}
