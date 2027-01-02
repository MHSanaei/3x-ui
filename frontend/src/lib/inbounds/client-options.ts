import type { InboundOption } from '@/schemas/client';

import { formatInboundLabel } from './label';

const CLIENT_PROTOCOLS = new Set([
  'vmess',
  'vless',
  'trojan',
  'shadowsocks',
  'hysteria',
  'mtproto',
  'wireguard',
  'amneziawg',
  'tuic',
  'masque',
  'openvpn',
]);

export function isInboundMultiUser(record: { protocol?: string }): boolean {
  return CLIENT_PROTOCOLS.has(record.protocol ?? '');
}

/** Select options for the inbounds that hold clients. */
export function clientInboundOptions(inbounds: InboundOption[]) {
  return inbounds.filter(isInboundMultiUser).map((ib) => {
    const label = formatInboundLabel(ib.tag, ib.remark);
    return { value: ib.id, label, title: label };
  });
}

/** The same list without switched-off inbounds, except those the client is already on. */
export function attachableInboundOptions(inbounds: InboundOption[], attachedIds: number[] = []) {
  return clientInboundOptions(
    inbounds.filter((ib) => ib.enable !== false || attachedIds.includes(ib.id)),
  );
}
