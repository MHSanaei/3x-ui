import { useQuery } from '@tanstack/react-query';
import { useMemo } from 'react';

import { HttpUtil } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';
import { NodeListSchema, NodeOverviewSchema } from '@/schemas/node';
import type { NodeRecord } from '@/schemas/node';
import { keys } from '@/api/queryKeys';

export type { NodeRecord };

async function fetchNodeOverview() {
  const msg = await HttpUtil.get('/panel/api/nodes/overview', undefined, { silent: true });
  if (!msg.success || msg.obj == null) throw new Error(msg.msg || 'Failed to fetch node overview');
  return NodeOverviewSchema.parse(msg.obj);
}

const emptyNodes: NodeRecord[] = [];

export function useNodeOverviewQuery() {
  const query = useQuery({
    queryKey: keys.nodes.overview(),
    queryFn: fetchNodeOverview,
    refetchInterval: 5_000,
  });
  return {
    nodes: query.data?.nodes ?? emptyNodes,
    fleet: query.data?.fleet,
    nodesUpdatedAt: query.dataUpdatedAt,
    loading: query.isFetching,
    fetched: query.data !== undefined || query.isError,
    fetchError: query.isLoadingError ? query.error.message : '',
    refreshError: query.isRefetchError ? query.error.message : '',
    refetch: query.refetch,
  };
}

export interface NodeTotals {
  total: number;
  online: number;
  offline: number;
  avgLatency: number;
  inbounds: number;
  clients: number;
  onlineClients: number;
  depleted: number;
}

export function summarizeNodes(nodes: NodeRecord[]): NodeTotals {
  let online = 0;
  let offline = 0;
  let latencySum = 0;
  let latencyCount = 0;
  let inbounds = 0;
  let clients = 0;
  let onlineClients = 0;
  let depleted = 0;
  for (const n of nodes) {
    inbounds += n.inboundCount || 0;
    clients += n.clientCount || 0;
    onlineClients += n.onlineCount || 0;
    depleted += n.depletedCount || 0;
    if (!n.enable) continue;
    if (n.status === 'online') {
      online += 1;
      if (n.latencyMs && n.latencyMs > 0) {
        latencySum += n.latencyMs;
        latencyCount += 1;
      }
    } else if (n.status === 'offline') {
      offline += 1;
    }
  }
  return {
    total: nodes.length,
    online,
    offline,
    avgLatency: latencyCount > 0 ? Math.round(latencySum / latencyCount) : 0,
    inbounds,
    clients,
    onlineClients,
    depleted,
  };
}

async function fetchNodes(): Promise<NodeRecord[]> {
  const msg = await HttpUtil.get('/panel/api/nodes/list', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch nodes');
  const validated = parseMsg(msg, NodeListSchema, 'nodes/list');
  return Array.isArray(validated.obj) ? validated.obj : [];
}

export function useNodesQuery(options: { enabled?: boolean } = {}) {
  const query = useQuery({
    queryKey: keys.nodes.list(),
    queryFn: fetchNodes,
    enabled: options.enabled ?? true,
  });

  const nodes = useMemo(() => query.data ?? [], [query.data]);

  const totals = useMemo(() => summarizeNodes(nodes), [nodes]);

  return {
    nodes,
    nodesUpdatedAt: query.dataUpdatedAt,
    totals,
    loading: query.isFetching,
    fetched: query.data !== undefined || query.isError,
    fetchError: query.error ? (query.error as Error).message : '',
    refetch: query.refetch,
  };
}
