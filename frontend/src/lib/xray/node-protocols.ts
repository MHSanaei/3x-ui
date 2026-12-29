import { Protocols } from '@/schemas/primitives';

/*
 * Protocols whose inbounds can live on a sub-node (the "Deploy To" set).
 * Everything else (http, mixed, tunnel, tun) is panel-local only. The sidecar
 * protocols run on the node's own panel; the backend refuses a node too old.
 * Shared by the inbound form's Deploy To selector and the clone dialog's
 * target picker so the two surfaces can never drift apart.
 */
export const NODE_ELIGIBLE_PROTOCOLS: Readonly<Record<string, true>> = {
  [Protocols.VLESS]: true,
  [Protocols.VMESS]: true,
  [Protocols.TROJAN]: true,
  [Protocols.SHADOWSOCKS]: true,
  [Protocols.HYSTERIA]: true,
  [Protocols.WIREGUARD]: true,
  [Protocols.MTPROTO]: true,
  [Protocols.AMNEZIAWG]: true,
  [Protocols.TUIC]: true,
  [Protocols.MASQUE]: true,
};

// Mirrors moveSupportsProtocol in Go. The sidecar protocols have no listener in the core to move.
const MOVABLE_PROTOCOLS: ReadonlySet<string> = new Set([
  Protocols.VLESS,
  Protocols.VMESS,
  Protocols.TROJAN,
  Protocols.SHADOWSOCKS,
  Protocols.HYSTERIA,
  Protocols.WIREGUARD,
  Protocols.MASQUE,
  Protocols.HTTP,
  Protocols.MIXED,
  Protocols.TUNNEL,
  Protocols.TUN,
]);

/** Whether an inbound has anywhere to move to: one that nodes cannot host only moves back to this panel. */
export function canMoveInbound(
  inbound: { protocol: string; nodeId?: number | null },
  hasNodes: boolean,
): boolean {
  if (!hasNodes || !MOVABLE_PROTOCOLS.has(inbound.protocol)) return false;
  return inbound.protocol in NODE_ELIGIBLE_PROTOCOLS || typeof inbound.nodeId === 'number';
}
