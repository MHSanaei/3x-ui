import { useEffect, useMemo } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';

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
    queryKey: keys.clients.tunnelConfigs.byClient(email),
    enabled,
    queryFn: () => fetchClientTunnelConfigs(email),
    // With data to replace, a client edit restarts a first read in flight instead of joining it.
    initialData: [],
    // A Host or inbound edit changes them without touching the clients cache.
    staleTime: 0,
    refetchOnMount: 'always',
    // A refetch picks new random CIDR addresses under the open window's QR codes.
    refetchOnWindowFocus: false,
  });
  // The configs carry private keys, and the next opening must not join a read still in flight: drop
  // both when the window closes (it stays mounted) or its page is left.
  const queryClient = useQueryClient();
  useEffect(() => {
    // Runs after useQuery's own effects, so a query this window has left is already inactive.
    const drop = () =>
      queryClient.removeQueries({ queryKey: keys.clients.tunnelConfigs.root(), type: 'inactive' });
    drop();
    return drop;
  }, [enabled, email, queryClient]);
  // The last answer stays in view while it is read again, with its exports off (isRefetching);
  // isFetched tells an answer from the initial [].
  const settled = enabled && query.fetchStatus === 'idle';
  const current = enabled && query.isSuccess && query.isFetched ? query.data : undefined;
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
    isLoading: enabled && !settled && !current,
    isRefetching: !settled && !!current,
    error: settled && query.isError ? query.error : null,
    retry: () => void query.refetch(),
  };
}
