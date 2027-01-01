import type { InboundOption } from '@/hooks/useClients';
import type { TunnelEndpoint, TunnelEndpoints } from '@/schemas/client';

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
