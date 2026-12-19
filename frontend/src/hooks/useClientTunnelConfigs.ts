import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';

import { keys } from '@/api/queryKeys';
import { fetchClientTunnelConfigs } from '@/api/tunnelConfigs';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';

export interface TunnelConfig {
  inbound: InboundOption;
  deviceId: string;
  deviceName: string;
  enabled: boolean;
  // Names the device and the Host address apart; '' for the only one.
  endpoint: string;
  text: string;
}

const TUNNEL_PROTOCOLS = ['wireguard', 'amneziawg'];

export function tunnelInbounds(
  client: ClientRecord | null | undefined,
  inboundsById: Record<number, InboundOption>,
  protocols = TUNNEL_PROTOCOLS,
): InboundOption[] {
  return (client?.inboundIds ?? [])
    .map((id) => inboundsById[id])
    .filter((inbound): inbound is InboundOption => protocols.includes(inbound?.protocol ?? ''));
}

// The panel renders the .conf files, so they match the subscription's addresses and remarks.
export function useClientTunnelConfigs(
  client: ClientRecord | null | undefined,
  inboundsById: Record<number, InboundOption>,
  active: boolean,
) {
  const email = client?.email ?? '';
  const hasTunnel = tunnelInbounds(client, inboundsById).length > 0;
  const query = useQuery({
    queryKey: keys.clients.tunnelConfigs(email),
    enabled: active && hasTunnel && email !== '',
    queryFn: () => fetchClientTunnelConfigs(email),
    // A Host or inbound edit changes them without touching the clients cache.
    staleTime: 0,
    refetchOnMount: 'always',
    // A refetch picks new random CIDR addresses under the open window's QR codes.
    refetchOnWindowFocus: false,
  });
  const { wireguard, amneziawg } = useMemo(() => {
    const configs: TunnelConfig[] = (hasTunnel ? (query.data ?? []) : []).flatMap((config) => {
      const inbound = inboundsById[config.inboundId];
      if (!inbound) return [];
      const endpoint = [config.deviceName, config.endpoint].filter(Boolean).join(' - ');
      return [{ ...config, inbound, endpoint }];
    });
    return {
      wireguard: configs.filter((config) => config.inbound.protocol === 'wireguard'),
      amneziawg: configs.filter((config) => config.inbound.protocol === 'amneziawg'),
    };
  }, [hasTunnel, query.data, inboundsById]);
  return { wireguard, amneziawg, isLoading: query.isLoading };
}
