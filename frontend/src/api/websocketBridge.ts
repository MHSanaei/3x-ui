import { useEffect } from 'react';
import { useQueryClient } from '@tanstack/react-query';

import { getSharedWebSocketClient } from '@/api/websocket';
import { keys } from '@/api/queryKeys';
import { isRecentLocalInvalidate } from '@/api/invalidationTracker';
import { NodeOverviewSchema } from '@/schemas/node';

type Handler = (payload: unknown) => void;

export function useWebSocketBridge() {
  const queryClient = useQueryClient();

  useEffect(() => {
    const client = getSharedWebSocketClient();
    const pendingInvalidations = new Set<'inbounds' | 'clients'>();
    let invalidateTimer: number | undefined;

    const onInvalidate: Handler = (payload) => {
      const p = payload as { type?: string } | undefined;
      if (!p || (p.type !== 'inbounds' && p.type !== 'clients')) return;
      pendingInvalidations.add(p.type);
      if (invalidateTimer !== undefined) return;
      invalidateTimer = window.setTimeout(() => {
        invalidateTimer = undefined;
        if (!isRecentLocalInvalidate()) {
          for (const type of pendingInvalidations) {
            queryClient.invalidateQueries({ queryKey: keys[type].root() });
          }
        }
        pendingInvalidations.clear();
      }, 200);
    };

    const onOutbounds: Handler = (payload) => {
      if (!Array.isArray(payload)) return;
      queryClient.setQueryData(keys.xray.outboundsTraffic(), payload);
    };

    const onNodes: Handler = (payload) => {
      if (!Array.isArray(payload)) return;
      queryClient.setQueryData(keys.nodes.list(), payload);
    };

    const onNodesOverview: Handler = (payload) => {
      const overview = NodeOverviewSchema.safeParse(payload);
      if (overview.success) queryClient.setQueryData(keys.nodes.overview(), overview.data);
    };

    const onInbounds: Handler = (payload) => {
      if (!Array.isArray(payload)) return;
      queryClient.setQueryData(keys.inbounds.slim(), payload);
    };

    client.on('invalidate', onInvalidate);
    client.on('outbounds', onOutbounds);
    client.on('nodes', onNodes);
    client.on('nodesOverview', onNodesOverview);
    client.on('inbounds', onInbounds);
    client.connect();

    return () => {
      client.off('invalidate', onInvalidate);
      client.off('outbounds', onOutbounds);
      client.off('nodes', onNodes);
      client.off('nodesOverview', onNodesOverview);
      client.off('inbounds', onInbounds);
      clearTimeout(invalidateTimer);
    };
  }, [queryClient]);
}
