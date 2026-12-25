import { useCallback, useEffect, useRef } from 'react';
import { focusManager, onlineManager, useQueryClient } from '@tanstack/react-query';

import { PANEL_SESSION_END_EVENT } from '@/api/inboundInvalidation';
import { keys } from '@/api/queryKeys';
import { getSharedWebSocketClient } from '@/api/websocket';
import { scheduleSummaryRefresh, SUMMARY_REFRESH_INTERVAL_MS } from './summaryInvalidation';
import type { InboundSummaryRow } from './summaryQuery';

export function useSummaryLive(
  enabled: boolean,
  rows: InboundSummaryRow[] | undefined,
  updatedAt: number,
) {
  const queryClient = useQueryClient();
  const schedule = useRef<ReturnType<typeof scheduleSummaryRefresh> | null>(null);
  const requestRefresh = useCallback(() => schedule.current?.invalidate(), []);

  useEffect(() => {
    if (!enabled) return;
    const client = getSharedWebSocketClient();
    const cache = queryClient.getQueryCache();
    const summary = { queryKey: keys.inbounds.summary(), exact: true };
    const badges = { queryKey: keys.inbounds.badges() };
    const summaryQuery = cache.find(summary);
    const initial = summaryQuery?.state;
    let hadConnection = client.isConnected;
    let leavingPage = false;
    let sessionEnded = false;
    const refresh = scheduleSummaryRefresh(
      () =>
        queryClient.refetchQueries(
          { ...summary, type: 'active' },
          { throwOnError: true, cancelRefetch: false },
        ),
      () => !leavingPage && !sessionEnded && focusManager.isFocused() && onlineManager.isOnline(),
      initial?.fetchStatus === 'fetching' ? Date.now() : initial?.dataUpdatedAt || undefined,
    );
    schedule.current = refresh;
    const unsubscribeCache = cache.subscribe((event) => {
      if (
        event.type === 'updated' &&
        event.query === summaryQuery &&
        (event.action.type === 'fetch' || event.action.type === 'continue')
      ) {
        refresh.noteFetch();
      }
    });

    // Query.reset() destroys the old retryer synchronously and clears its data.
    // A request that ignores its AbortSignal can no longer publish to this cache.
    const resetReadModel = () => {
      refresh.reset();
      cache.find(summary)?.reset();
      for (const query of cache.findAll(badges)) query.reset();
    };
    const connected = () => {
      hadConnection = true;
      requestRefresh();
    };
    const disconnected = () => {
      if (!hadConnection) return;
      hadConnection = false;
      // Keep the last rows visible while the socket reconnects. Late
      // responses from the previous connection must not publish.
      refresh.reset();
      void queryClient.cancelQueries(summary);
      void queryClient.invalidateQueries({ ...summary, refetchType: 'none' });
      for (const query of cache.findAll(badges)) query.reset();
      requestRefresh();
    };
    const endSession = () => {
      sessionEnded = true;
      resetReadModel();
    };
    const pageHide = () => {
      leavingPage = true;
      resetReadModel();
    };
    const pageShow = () => {
      leavingPage = false;
      requestRefresh();
    };
    const invalidate = (message: unknown) => {
      const type = (message as { type?: string } | null)?.type;
      if (type === 'inbounds' || type === 'clients') requestRefresh();
    };
    const traffic = (payload: unknown) => {
      if (payload && typeof payload === 'object' && 'onlineByGuid' in payload) requestRefresh();
    };
    const stats = (payload: unknown) => {
      const delta = payload as { clients?: unknown; inbounds?: unknown } | null;
      if (
        [delta?.clients, delta?.inbounds].some((rows) => Array.isArray(rows) && rows.length > 0)
      ) {
        requestRefresh();
      }
    };
    const listeners = {
      traffic,
      client_stats: stats,
      invalidate,
      inbounds: requestRefresh,
      connected,
      disconnected,
    };
    for (const [event, handler] of Object.entries(listeners)) client.on(event, handler);
    const unsubscribeFocus = focusManager.subscribe((focused) => {
      if (focused) requestRefresh();
    });
    const unsubscribeOnline = onlineManager.subscribe((online) => {
      if (online) requestRefresh();
    });
    const poll = setInterval(requestRefresh, SUMMARY_REFRESH_INTERVAL_MS);
    window.addEventListener(PANEL_SESSION_END_EVENT, endSession);
    window.addEventListener('pagehide', pageHide);
    window.addEventListener('pageshow', pageShow);

    return () => {
      for (const [event, handler] of Object.entries(listeners)) client.off(event, handler);
      unsubscribeCache();
      unsubscribeFocus();
      unsubscribeOnline();
      clearInterval(poll);
      window.removeEventListener(PANEL_SESSION_END_EVENT, endSession);
      window.removeEventListener('pagehide', pageHide);
      window.removeEventListener('pageshow', pageShow);
      schedule.current = null;
      refresh.stop();
      void queryClient.cancelQueries(summary);
    };
  }, [enabled, queryClient, requestRefresh]);

  useEffect(() => {
    if (!enabled || !rows?.length) return;
    let next = Infinity;
    for (const row of rows) {
      if (row.observedAt && row.nextRefreshAt && row.nextRefreshAt > row.observedAt) {
        next = Math.min(next, updatedAt + row.nextRefreshAt - row.observedAt);
      }
    }
    if (next === Infinity) return;
    const arm = (): ReturnType<typeof setTimeout> =>
      setTimeout(
        () => {
          if (Date.now() >= next) requestRefresh();
          else timer = arm();
        },
        Math.max(0, Math.min(next - Date.now(), 2_147_483_647)),
      );
    let timer = arm();
    return () => clearTimeout(timer);
  }, [enabled, rows, updatedAt, requestRefresh]);
}
