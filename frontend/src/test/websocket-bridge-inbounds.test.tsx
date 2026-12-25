import { act, renderHook, waitFor } from '@testing-library/react';
import { focusManager, onlineManager, QueryClientProvider, useQuery } from '@tanstack/react-query';
import type { ReactNode } from 'react';
import { expect, it, vi } from 'vitest';

import { endPanelSession, invalidateInboundQueries } from '@/api/inboundInvalidation';
import { keys } from '@/api/queryKeys';
import { getSharedWebSocketClient } from '@/api/websocket';
import { useWebSocketBridge } from '@/api/websocketBridge';
import type { InboundSummaryRow } from '@/pages/inbounds/summaryQuery';
import { useSummaryLive } from '@/pages/inbounds/useSummaryLive';

import { makeTestQueryClient } from './test-utils';

it('refreshes inbounds and clients when a mutation invalidates both resources', async () => {
  const sockets: EventTarget[] = [];
  class FixtureSocket extends EventTarget {
    static readonly CONNECTING = 0;
    static readonly OPEN = 1;
    readyState = FixtureSocket.CONNECTING;
    constructor() {
      super();
      sockets.push(this);
    }
    close() {}
  }
  vi.stubGlobal('WebSocket', FixtureSocket);
  const queryClient = makeTestQueryClient();
  let rows = [{ id: 1, remark: 'Before update' }];
  const fetchInbounds = vi.fn(async () => rows);
  const fetchClients = vi.fn(async () => []);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const { result, unmount } = renderHook(
    () => {
      useWebSocketBridge();
      useQuery({ queryKey: keys.clients.all(), queryFn: fetchClients });
      return useQuery({ queryKey: keys.inbounds.slim(), queryFn: fetchInbounds });
    },
    { wrapper },
  );

  try {
    await waitFor(() => expect(result.current.data).toEqual(rows));
    const [connected] = sockets;
    if (!connected) throw new Error('WebSocket was not connected');
    rows = [{ id: 1, remark: 'After update' }];
    act(() => {
      for (const type of ['inbounds', 'inbounds', 'clients']) {
        connected.dispatchEvent(
          new MessageEvent('message', {
            data: JSON.stringify({ type: 'invalidate', payload: { type } }),
          }),
        );
      }
    });
    await waitFor(() => expect(result.current.data).toEqual(rows));
    expect(fetchInbounds).toHaveBeenCalledTimes(2);
    expect(fetchClients).toHaveBeenCalledTimes(2);
  } finally {
    unmount();
    getSharedWebSocketClient().disconnect();
    vi.unstubAllGlobals();
  }
});

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function summaryFixture() {
  const sockets: EventTarget[] = [];
  class FixtureSocket extends EventTarget {
    static readonly CONNECTING = 0;
    static readonly OPEN = 1;
    readyState = FixtureSocket.CONNECTING;
    constructor() {
      super();
      sockets.push(this);
    }
    close() {}
  }
  vi.useFakeTimers();
  vi.stubGlobal('WebSocket', FixtureSocket);
  const queryClient = makeTestQueryClient();
  const key = keys.inbounds.summary();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const emit = (type: string, payload: unknown) =>
    sockets
      .at(-1)
      ?.dispatchEvent(new MessageEvent('message', { data: JSON.stringify({ type, payload }) }));
  return {
    sockets,
    queryClient,
    key,
    wrapper,
    emit,
    advance: (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms)),
    cleanup() {
      getSharedWebSocketClient().disconnect();
      focusManager.setFocused(undefined);
      onlineManager.setOnline(true);
      queryClient.clear();
      vi.unstubAllGlobals();
      vi.useRealTimers();
    },
  };
}

it('publishes during structural and regular storms and retains a single trailing refresh', async () => {
  const f = summaryFixture();
  const slow = deferred<string[]>();
  const last = deferred<string[]>();
  let signal: AbortSignal | undefined;
  const fetchRows = vi
    .fn()
    .mockImplementationOnce(({ signal: requestSignal }) => {
      signal = requestSignal;
      return slow.promise;
    })
    .mockResolvedValueOnce(['second'])
    .mockImplementationOnce(({ signal: requestSignal }) => {
      signal = requestSignal;
      return last.promise;
    });
  f.queryClient.setQueryData(f.key, ['before'], { updatedAt: Date.now() - 15_000 });
  const view = renderHook(
    () => {
      useWebSocketBridge();
      useQuery({ queryKey: f.key, queryFn: fetchRows, staleTime: Infinity });
      useSummaryLive(true, undefined, 0);
    },
    { wrapper: f.wrapper },
  );
  const storm = () => {
    f.emit('invalidate', { type: 'inbounds' });
    f.emit('invalidate', { type: 'clients' });
    f.emit('inbounds', []);
    f.emit('traffic', { onlineByGuid: {} });
    f.emit('client_stats', { clients: [{ id: 1 }] });
  };

  try {
    act(() => f.sockets[0].dispatchEvent(new Event('open')));
    for (let i = 0; i < 10; i++) {
      act(storm);
      await f.advance(300);
    }
    expect(fetchRows).toHaveBeenCalledTimes(1);
    expect(signal?.aborted).toBe(false);
    await act(async () => slow.resolve(['first result']));
    expect(f.queryClient.getQueryData(f.key)).toEqual(['first result']);
    for (let i = 0; i < 91; i++) {
      act(storm);
      await f.advance(300);
    }
    expect(fetchRows).toHaveBeenCalledTimes(3);
    expect(f.queryClient.getQueryData(f.key)).toEqual(['second']);
    expect(signal?.aborted).toBe(false);

    view.unmount();
    expect(signal?.aborted).toBe(true);
    await act(async () => last.resolve(['late after unmount']));
    act(storm);
    await f.advance(60_000);
    expect(fetchRows).toHaveBeenCalledTimes(3);
    expect(f.queryClient.getQueryData(f.key)).toEqual(['second']);
  } finally {
    view.unmount();
    f.cleanup();
  }
});

it('refreshes immediately after a local mutation and fences an in-flight summary', async () => {
  const f = summaryFixture();
  const oldSummary = deferred<string[]>();
  let oldSignal: AbortSignal | undefined;
  const fetchRows = vi
    .fn()
    .mockImplementationOnce(({ signal }) => {
      oldSignal = signal;
      return oldSummary.promise;
    })
    .mockResolvedValue(['after mutation']);
  f.queryClient.setQueryData(f.key, ['before mutation']);
  const view = renderHook(
    () => {
      useQuery({ queryKey: f.key, queryFn: fetchRows, staleTime: Infinity });
      useSummaryLive(true, undefined, 0);
    },
    { wrapper: f.wrapper },
  );
  try {
    act(() => {
      void f.queryClient.refetchQueries({ queryKey: f.key });
    });
    expect(fetchRows).toHaveBeenCalledTimes(1);
    await act(() => invalidateInboundQueries(f.queryClient));
    expect(fetchRows).toHaveBeenCalledTimes(2);
    expect(oldSignal?.aborted).toBe(true);
    await act(async () => oldSummary.resolve(['stale request']));
    expect(f.queryClient.getQueryData(f.key)).toEqual(['after mutation']);
  } finally {
    view.unmount();
    f.cleanup();
  }
});

it.each(['disconnect', 'pagehide', 'logout'])(
  'fences late summaries and badge pages across %s',
  async (transition) => {
    const f = summaryFixture();
    const oldSummary = deferred<string[]>();
    const oldBadge = deferred<string[]>();
    let summarySignal: AbortSignal | undefined;
    let badgeSignal: AbortSignal | undefined;
    const fetchRows = vi
      .fn()
      .mockImplementationOnce(({ signal }) => {
        summarySignal = signal;
        return oldSummary.promise;
      })
      .mockResolvedValue(['same inbound ID, new database']);
    const fetchBadge = vi.fn(({ signal }: { signal: AbortSignal }) => {
      badgeSignal = signal;
      return oldBadge.promise;
    });
    const badgeKey = keys.inbounds.badge(1, 'active', 2, 'old-revision');
    f.queryClient.setQueryData(f.key, ['old database'], { updatedAt: Date.now() - 15_000 });
    const view = renderHook(
      () => {
        useWebSocketBridge();
        useQuery({ queryKey: f.key, queryFn: fetchRows, staleTime: Infinity });
        useQuery({ queryKey: badgeKey, queryFn: fetchBadge });
        useSummaryLive(true, undefined, 0);
      },
      { wrapper: f.wrapper },
    );

    try {
      act(() => f.sockets[0].dispatchEvent(new Event('open')));
      await f.advance(250);
      expect(fetchRows).toHaveBeenCalledOnce();
      expect(fetchBadge).toHaveBeenCalledOnce();
      act(() => {
        if (transition === 'logout') endPanelSession();
        else if (transition === 'pagehide') window.dispatchEvent(new Event('pagehide'));
        else f.sockets[0].dispatchEvent(new CloseEvent('close', { code: 1006 }));
      });
      expect(summarySignal?.aborted).toBe(true);
      expect(badgeSignal?.aborted).toBe(true);
      expect(f.queryClient.getQueryData(f.key)).toEqual(
        transition === 'disconnect' ? ['old database'] : undefined,
      );
      await f.advance(1500);
      if (transition === 'pagehide') act(() => window.dispatchEvent(new Event('pageshow')));
      if (transition === 'disconnect') {
        expect(f.sockets).toHaveLength(2);
        act(() => f.sockets[1].dispatchEvent(new Event('open')));
      }
      await f.advance(15_000);
      await act(async () => {
        oldSummary.resolve(['late summary']);
        oldBadge.resolve(['late badge']);
      });
      expect(f.queryClient.getQueryData(badgeKey)).toBeUndefined();
      expect(f.queryClient.getQueryData(f.key)).toEqual(
        transition === 'logout' ? undefined : ['same inbound ID, new database'],
      );
      expect(fetchRows).toHaveBeenCalledTimes(transition === 'logout' ? 1 : 2);
    } finally {
      view.unmount();
      f.cleanup();
    }
  },
);

it('keeps an idle expiry pending offline and ignores refreshes in legacy mode', async () => {
  const f = summaryFixture();
  const now = Date.now();
  const rows = [{ observedAt: now, nextRefreshAt: now + 1000 }] as InboundSummaryRow[];
  const fetchRows = vi.fn(async () => ['after expiry']);
  f.queryClient.setQueryData(f.key, ['before expiry'], { updatedAt: now - 15_000 });
  const view = renderHook(
    ({ enabled }) => {
      useWebSocketBridge();
      useQuery({ queryKey: f.key, queryFn: fetchRows, staleTime: Infinity, enabled });
      useSummaryLive(enabled, rows, now);
    },
    { wrapper: f.wrapper, initialProps: { enabled: true } },
  );

  try {
    act(() => onlineManager.setOnline(false));
    await f.advance(2000);
    expect(fetchRows).not.toHaveBeenCalled();
    act(() => onlineManager.setOnline(true));
    await f.advance(250);
    expect(f.queryClient.getQueryData(f.key)).toEqual(['after expiry']);
    view.rerender({ enabled: false });
    act(() => {
      f.emit('inbounds', []);
      focusManager.setFocused(true);
      void invalidateInboundQueries(f.queryClient);
    });
    await f.advance(65_000);
    expect(fetchRows).toHaveBeenCalledOnce();
  } finally {
    view.unmount();
    f.cleanup();
  }
});
