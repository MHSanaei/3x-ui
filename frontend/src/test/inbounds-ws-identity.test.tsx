import type { ReactNode } from 'react';
import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';
import { useInbounds } from '@/pages/inbounds/useInbounds';

import { makeTestQueryClient } from './test-utils';

function seedInbounds() {
  const rows = [1, 2].map((id) => ({
    id,
    protocol: 'vless',
    tag: `in-${id}`,
    enable: true,
    up: 10,
    down: 20,
    total: 0,
    expiryTime: 0,
    settings: JSON.stringify({ clients: [{ email: `c${id}@x`, enable: true }] }),
    clientStats: [
      { email: `c${id}@x`, up: 1, down: 2, total: 0, expiryTime: 0, enable: true, inboundId: id },
    ],
  }));
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.inbounds.slim(), rows);
  queryClient.setQueryData(keys.clients.onlines(), []);
  queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
  queryClient.setQueryData(keys.clients.activeInbounds(), {});
  queryClient.setQueryData(keys.clients.lastOnline(), {});
  queryClient.setQueryData(keys.settings.defaults(), {});
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return { queryClient, rows, wrapper };
}

async function renderInbounds() {
  const { rows, wrapper } = seedInbounds();
  const hook = renderHook(() => useInbounds(), { wrapper });
  await waitFor(() => expect(hook.result.current.dbInbounds).toHaveLength(2));
  return { rows, result: hook.result };
}

// Every client_stats push carries all inbounds' totals, so rebuilding a row whether or
// not its numbers moved re-ran the client rollup and the whole table on each push.
describe('inbound websocket merges keep unchanged state', () => {
  it('keeps rows and the client rollup when a client_stats push changes nothing', async () => {
    const { rows, result } = await renderInbounds();
    const before = result.current.dbInbounds;
    const rollup = result.current.clientCount;

    act(() =>
      result.current.applyClientStatsEvent({
        inbounds: rows.map((r) => ({
          id: r.id,
          up: r.up,
          down: r.down,
          total: r.total,
          enable: r.enable,
        })),
        clients: [{ email: 'c1@x', up: 1, down: 2, total: 0, expiryTime: 0, enable: true }],
      }),
    );

    expect(result.current.dbInbounds).toBe(before);
    expect(result.current.clientCount).toBe(rollup);
  });

  it('still rebuilds exactly the rows whose numbers moved', async () => {
    const { result } = await renderInbounds();
    const before = result.current.dbInbounds;

    act(() =>
      result.current.applyClientStatsEvent({
        inbounds: [
          { id: 1, up: 99, down: 20, total: 0, enable: true },
          { id: 2, up: 10, down: 20, total: 0, enable: true },
        ],
        clients: [{ email: 'c2@x', up: 5, down: 2, total: 0, expiryTime: 0, enable: true }],
      }),
    );

    const [first, second] = result.current.dbInbounds;
    expect(first).not.toBe(before[0]);
    expect(first.up).toBe(99);
    expect(second).not.toBe(before[1]);
    expect(second.clientStats?.[0]?.up).toBe(5);
  });

  it('keeps the client rollup when a traffic push repeats the same online sets', async () => {
    const { result } = await renderInbounds();
    const push = () =>
      result.current.applyTrafficEvent({
        onlineClients: ['c1@x'],
        onlineByGuid: { 'node:1': ['c1@x'] },
        activeInbounds: { 'node:1': ['in-1'] },
      });
    act(push);
    const rollup = result.current.clientCount;

    act(push);

    expect(result.current.clientCount).toBe(rollup);
  });
});

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

it('distinguishes delayed online attribution, failure and a successful empty retry', async () => {
  const { queryClient, wrapper } = seedInbounds();
  queryClient.removeQueries({ queryKey: keys.clients.onlinesByGuid() });
  queryClient.removeQueries({ queryKey: keys.clients.activeInbounds() });
  type Response = Awaited<ReturnType<typeof HttpUtil.post>>;
  const active = deferred<Response>();
  const online = deferred<Response>();
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url.endsWith('/onlinesByGuid')) return online.promise;
    if (url.endsWith('/activeInbounds')) return active.promise;
    throw new Error(String(url));
  });
  try {
    const { result } = renderHook(() => useInbounds(), { wrapper });
    await waitFor(() => expect(result.current.dbInbounds).toHaveLength(2));
    expect(result.current.onlineStatus).toBe('loading');
    await act(async () => online.resolve({ success: true, msg: '', obj: {} }));
    expect(result.current.onlineStatus).toBe('loading');
    await act(async () => active.resolve({ success: false, msg: 'node poll failed', obj: null }));
    await waitFor(() => expect(result.current.onlineStatus).toBe('error'));
    post.mockResolvedValue({ success: true, msg: '', obj: {} });
    await act(async () => result.current.retryOnline());
    await waitFor(() => expect(result.current.onlineStatus).toBe('ready'));
    expect(result.current.clientCount[1].online).toEqual([]);
  } finally {
    post.mockRestore();
  }
});

it('keeps large client rollups pending until the scheduled work finishes', async () => {
  const { queryClient, rows, wrapper } = seedInbounds();
  const settings = {
    clients: Array.from({ length: 5_000 }, (_, i) => ({
      email: 'client-' + i + '@example.test',
      enable: true,
    })),
  };
  queryClient.setQueryData(
    keys.inbounds.slim(),
    rows.map((row) => ({ ...row, settings })),
  );
  const { result } = renderHook(() => useInbounds(), { wrapper });
  expect(result.current.fetched).toBe(true);
  expect(result.current.rollupPending).toBe(true);
  expect(result.current.clientCount[1]).toBeUndefined();

  await waitFor(() => expect(result.current.rollupPending).toBe(false));
  expect(result.current.clientCount[1].clients).toBe(5_000);
  expect(result.current.clientCount[2].active).toHaveLength(5_000);
});

it('loads inbounds whose clientStats is null in the slim response', () => {
  const { rows, queryClient, wrapper } = seedInbounds();
  queryClient.setQueryData(keys.inbounds.slim(), [
    { ...rows[0], protocol: 'mixed', settings: '{}', clientStats: null },
    { ...rows[1], settings: '{"clients":[]}', clientStats: null },
  ]);
  const { result } = renderHook(() => useInbounds(), { wrapper });
  expect(result.current.fetched).toBe(true);
  expect(result.current.dbInbounds.map((row) => row.id)).toEqual([1, 2]);
  expect(result.current.clientCount[1]).toBeUndefined();
  expect(result.current.clientCount[2].clients).toBe(0);
});

it('finishes the first large rollup during live pushes and keeps later refreshes in the background', () => {
  vi.useFakeTimers();
  let now = 0;
  const clock = vi.spyOn(performance, 'now').mockImplementation(() => (now += 10));
  try {
    const { queryClient, rows, wrapper } = seedInbounds();
    const settings = JSON.stringify({
      clients: [{ email: 'c1@x', enable: true, comment: 'x'.repeat(35_000) }],
    });
    queryClient.setQueryData(
      keys.inbounds.slim(),
      Array.from({ length: 12 }, (_, i) => ({
        ...rows[0],
        id: i + 1,
        tag: 'large-' + i,
        settings,
        originNodeGuid: 'node-a',
      })),
    );
    const { result, unmount } = renderHook(() => useInbounds(), { wrapper });
    expect(result.current.rollupPending).toBe(true);
    for (let i = 0; i < 15; i++) {
      act(() => {
        result.current.applyTrafficEvent({ onlineByGuid: { 'node-a': ['noise-' + i] } });
        result.current.applyClientStatsEvent({ inbounds: [{ id: 1, up: 11 + i }] });
      });
      act(() => vi.advanceTimersByTime(1));
    }
    expect(result.current.rollupPending).toBe(false);
    expect(result.current.clientCount[12].clients).toBe(1);

    act(() => {
      result.current.applyTrafficEvent({ onlineByGuid: { 'node-a': ['c1@x'] } });
    });
    expect(result.current.rollupPending).toBe(false);
    for (let i = 0; i < 30; i++) act(() => vi.advanceTimersByTime(1));
    expect(result.current.clientCount[12].online).toEqual(['c1@x']);
    unmount();
  } finally {
    clock.mockRestore();
    vi.useRealTimers();
  }
});
