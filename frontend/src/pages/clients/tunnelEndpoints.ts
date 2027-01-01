import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import type { TunnelEndpoint, TunnelEndpoints, TunnelPeers } from '@/schemas/client';

// The client as one tunnel inbound knows it, down to the preshared key and keepalive it has none of.
export function clientOnTunnel(
  client: ClientRecord,
  inbound: InboundOption,
  peers: TunnelPeers | undefined,
): ClientRecord {
  const peer = peers?.[inbound.id];
  if (!peer) return client;
  if (inbound.protocol === 'tuic') {
    return { ...client, password: peer.password || client.password };
  }
  return {
    ...client,
    privateKey: peer.privateKey,
    publicKey: peer.publicKey,
    preSharedKey: peer.preSharedKey,
    keepAlive: peer.keepAlive,
  };
}

// One client config per Host the server lists for the inbound; `undefined` is the inbound's own address.
export function tunnelConfigEndpoints(
  inbound: InboundOption,
  endpoints: TunnelEndpoints | undefined,
): (TunnelEndpoint | undefined)[] {
  return endpoints?.[inbound.id] ?? [undefined];
}

// A Host group shares one remark across its addresses, so only dest:port is unique.
export function tunnelEndpointLabel(endpoint: TunnelEndpoint | undefined): string {
  return endpoint ? `${endpoint.dest}:${endpoint.port}` : '';
}
