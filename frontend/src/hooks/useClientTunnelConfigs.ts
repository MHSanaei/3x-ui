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
  const enabled = active && hasTunnel && email !== '';
  const query = useQuery({
    queryKey: keys.clients.tunnelConfigs(email),
    enabled,
    queryFn: () => fetchClientTunnelConfigs(email),
    // A Host or inbound edit changes them without touching the clients cache.
    staleTime: 0,
    refetchOnMount: 'always',
    // A refetch picks new random CIDR addresses under the open window's QR codes.
    refetchOnWindowFocus: false,
  });
  // The cache keeps the last answer across closed windows; only a settled fresh read is current.
  const settled = enabled && query.fetchStatus === 'idle';
  const current = settled && query.isSuccess ? query.data : undefined;
  const { wireguard, amneziawg } = useMemo(() => {
    const configs: TunnelConfig[] = (current ?? []).flatMap((config) => {
      const inbound = inboundsById[config.inboundId];
      if (!inbound) return [];
      const endpoint = [config.deviceName, config.endpoint].filter(Boolean).join(' - ');
      return [{ ...config, inbound, endpoint }];
    });
    return {
      wireguard: configs.filter((config) => config.inbound.protocol === 'wireguard'),
      amneziawg: configs.filter((config) => config.inbound.protocol === 'amneziawg'),
    };
  }, [current, inboundsById]);
  return {
    wireguard,
    amneziawg,
    isLoading: enabled && !settled,
    error: settled && query.isError ? query.error : null,
    retry: () => void query.refetch(),
  };
}
