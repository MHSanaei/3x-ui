import { useLayoutEffect, type ReactNode } from 'react';
import { act, renderHook, waitFor } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it } from 'vitest';

import { keys } from '@/api/queryKeys';
import { useInbounds } from '@/pages/inbounds/useInbounds';

import { makeTestQueryClient } from './test-utils';

function seedInbounds() {
  const rows = [1, 2].map((id) => ({
    id,
    protocol: 'vless',
    tag: `in-${id}`,
    originNodeGuid: `node-${id}`,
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
    const countsBefore = result.current.clientCount;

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
    expect(result.current.clientCount[1]).toBe(countsBefore[1]);
    expect(second).not.toBe(before[1]);
    expect(second.clientStats?.[0]?.up).toBe(5);
    expect(result.current.clientCount[2]).not.toBe(countsBefore[2]);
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

it('reuses unaffected rollups and client metadata on large online updates', async () => {
  const { queryClient, rows, wrapper } = seedInbounds();
  const clients = Array.from({ length: 4000 }, (_, i) => ({
    email: `client-${i}@x`,
    enable: true,
    comment: 'shared subscription',
  }));
  const settings = JSON.stringify({ clients });
  queryClient.setQueryData(
    keys.inbounds.slim(),
    Array.from({ length: 30 }, (_, i) => ({
      ...rows[i % 2],
      id: i + 1,
      tag: `large-${i + 1}`,
      settings,
    })),
  );
  const { result } = renderHook(() => useInbounds(), { wrapper });
  await waitFor(() => expect(result.current.clientCount[30]?.clients).toBe(4000));
  const before = result.current.clientCount;
  act(() =>
    result.current.applyTrafficEvent({
      onlineByGuid: { 'node-1': [clients[0].email], 'node-2': [clients[1].email] },
      activeInbounds: { 'node-1': ['large-1'], 'node-2': ['large-2'] },
    }),
  );
  await waitFor(() => expect(result.current.clientCount[1].online).toEqual([clients[0].email]));
  const initial = result.current.clientCount;
  expect(initial[1].active).toBe(before[1].active);
  expect(initial[1].online).toEqual([clients[0].email]);

  act(() =>
    result.current.applyTrafficEvent({
      onlineByGuid: { 'node-1': [clients[2].email], 'node-2': [clients[1].email] },
      activeInbounds: { 'node-1': ['large-1'], 'node-2': ['large-2'] },
    }),
  );
  await waitFor(() => expect(result.current.clientCount[1].online).toEqual([clients[2].email]));
  expect(result.current.clientCount[1].active).toBe(initial[1].active);
  for (let id = 2; id <= 30; id++) {
    expect(result.current.clientCount[id]).toBe(initial[id]);
  }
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

it('withholds large inbound rollups until they match the refetched structure', async () => {
  const { queryClient, rows, wrapper } = seedInbounds();
  const withClients = (count: number, remark: string) => ({
    ...rows[0],
    remark,
    settings: JSON.stringify({
      clients: Array.from({ length: count }, (_, i) => ({
        email: `member-${i}@example.test`,
        enable: true,
      })),
    }),
  });
  const seed = withClients(7000, 'initial');
  queryClient.setQueryData(keys.inbounds.slim(), [seed]);
  const displayed: { remark: string; fetched: boolean; count?: number }[] = [];
  const { result } = renderHook(
    () => {
      const data = useInbounds();
      useLayoutEffect(() => {
        const row = data.dbInbounds[0];
        if (row)
          displayed.push({
            remark: row.remark,
            fetched: data.fetched,
            count: data.clientCount[row.id]?.clients,
          });
      });
      return data;
    },
    { wrapper },
  );
  await waitFor(() => expect(result.current.clientCount[seed.id]?.clients).toBe(7000));
  for (const [count, remark] of [
    [8000, 'large refetch'],
    [1, 'small refetch'],
    [9000, 'large again'],
  ] as const) {
    act(() => queryClient.setQueryData(keys.inbounds.slim(), [withClients(count, remark)]));
    await waitFor(() => expect(result.current.clientCount[seed.id]?.clients).toBe(count));
    expect(displayed.filter((view) => view.remark === remark)).toEqual(
      expect.arrayContaining([{ remark, fetched: true, count }]),
    );
    for (const view of displayed.filter((view) => view.remark === remark)) {
      expect(view.count).toBe(view.fetched ? count : undefined);
    }
  }
});
