import type { HostRecord } from '@/schemas/api/host';
import { hostLinksClosed, withHostEndpoints } from '@/lib/hosts/host-link';
import { inboundFromDb } from '@/lib/xray/inbound-from-db';
import {
  type GenWireguardFanoutInput,
  genAmneziaWGPeerConfigs,
  genAmneziaWGPeerLinks,
  genWireguardPeerConfigs,
  genWireguardPeerLinks,
  preferPublicHost,
} from '@/lib/xray/inbound-link';

import type { DBInboundLike } from './types';

export function infoLinkInput(
  dbInbound: DBInboundLike,
  hosts: HostRecord[],
  nodeAddress = '',
  publicHost = '',
  peerOffset = 0,
): GenWireguardFanoutInput | undefined {
  const baseInbound = inboundFromDb(dbInbound);
  if (hostLinksClosed(baseInbound, dbInbound.id, hosts)) return undefined;
  const fallbackHostname = preferPublicHost(window.location.hostname, publicHost);
  const hostEndpoints = withHostEndpoints(
    baseInbound,
    dbInbound.id,
    hosts,
    nodeAddress,
    fallbackHostname,
  );
  return {
    inbound: hostEndpoints.inbound,
    managedHostEndpoints: hostEndpoints.managedHostEndpoints,
    remark: dbInbound.remark,
    hostOverride: nodeAddress,
    fallbackHostname,
    peerOffset,
  };
}

export function tunnelInfoOutputs(input?: GenWireguardFanoutInput) {
  switch (input?.inbound.protocol) {
    case 'wireguard':
      return { configs: genWireguardPeerConfigs(input), links: genWireguardPeerLinks(input) };
    case 'amneziawg':
      return { configs: genAmneziaWGPeerConfigs(input), links: genAmneziaWGPeerLinks(input) };
    default:
      return { configs: [], links: [] };
  }
}
