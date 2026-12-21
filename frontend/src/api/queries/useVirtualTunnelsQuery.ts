import { useQuery } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import {
  VirtualTunnelLogSchema,
  VirtualTunnelsResponseSchema,
  type VirtualTunnel,
  type VirtualTunnelStatus,
} from '@/schemas/api/virtualTunnel';
import { keys } from '@/api/queryKeys';

export interface VirtualTunnelsData {
  tunnels: VirtualTunnel[];
  statuses: VirtualTunnelStatus[];
}

async function fetchVirtualTunnels(): Promise<VirtualTunnelsData> {
  const msg = await HttpUtil.get('/panel/api/virtualTunnels', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch tunnels');
  const validated = parseMsg(msg, VirtualTunnelsResponseSchema, 'virtualTunnels');
  return validated.obj ?? { tunnels: [], statuses: [] };
}

export function useVirtualTunnelsQuery() {
  const query = useQuery({
    queryKey: keys.virtualTunnels.list(),
    queryFn: fetchVirtualTunnels,
    refetchInterval: 3000,
  });
  return {
    tunnels: query.data?.tunnels ?? [],
    statuses: query.data?.statuses ?? [],
    loading: query.isFetching,
    fetched: query.data !== undefined || query.isError,
    fetchError: query.error ? (query.error as Error).message : '',
  };
}

async function fetchLogs(id: number): Promise<string> {
  const msg = await HttpUtil.get(`/panel/api/virtualTunnels/logs/${id}`, undefined, {
    silent: true,
  });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch logs');
  const validated = parseMsg(msg, VirtualTunnelLogSchema, 'virtualTunnels/logs');
  return validated.obj?.log ?? '';
}

export function useVirtualTunnelLogs(id: number | null) {
  const query = useQuery({
    queryKey: keys.virtualTunnels.logs(id ?? 0),
    queryFn: () => fetchLogs(id as number),
    enabled: id !== null,
    refetchInterval: 3000,
  });
  return { log: query.data ?? '', loading: query.isFetching };
}
