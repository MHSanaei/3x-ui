import { useLayoutEffect, type ReactNode } from 'react';
import { act, fireEvent, renderHook, screen, waitFor, within } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router';

import { keys } from '@/api/queryKeys';
import { getSharedWebSocketClient } from '@/api/websocket';
import { useWebSocket } from '@/hooks/useWebSocket';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil, Msg } from '@/utils';
import { useInbounds } from '@/pages/inbounds/useInbounds';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/pages/inbounds/form/InboundFormModal', () => ({ default: () => null }));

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

it('finishes a large rollup during live pushes and coalesces updates in the background', () => {
  vi.useFakeTimers();
  let now = 0;
  const clock = vi.spyOn(performance, 'now').mockImplementation(() => (now += 10));
  const { queryClient, rows, wrapper } = seedInbounds();
  const settings = JSON.stringify({
    clients: [{ email: 'c1@x', enable: true, comment: 'x'.repeat(35_000) }],
  });
  const currentRows = Array.from({ length: 12 }, (_, i) => ({
    ...rows[0],
    id: i + 1,
    tag: `large-${i}`,
    originNodeGuid: 'node-a',
    settings,
  }));
  queryClient.setQueryData(keys.inbounds.slim(), currentRows);
  queryClient.setQueryData(keys.clients.activeInbounds(), {
    'node-a': currentRows.map((row) => row.tag),
  });
  const { result, unmount } = renderHook(() => useInbounds(), { wrapper });
  try {
    expect(result.current.clientCountsPending).toBe(true);
    for (let i = 0; i < 15; i++) {
      act(() => {
        result.current.applyTrafficEvent({ onlineByGuid: { 'node-a': [`noise-${i}`] } });
        result.current.applyClientStatsEvent({ inbounds: [{ id: 1, up: 11 + i }] });
      });
      act(() => vi.advanceTimersByTime(1));
    }
    expect(result.current.clientCountsPending).toBe(false);
    expect(result.current.clientCount[12].clients).toBe(1);

    act(() => result.current.applyTrafficEvent({ onlineByGuid: { 'node-a': ['c1@x'] } }));
    expect(result.current.clientCountsPending).toBe(false);
    for (let i = 0; i < 30; i++) act(() => vi.advanceTimersByTime(1));
    expect(result.current.clientCount[12].online).toEqual(['c1@x']);
  } finally {
    unmount();
    clock.mockRestore();
    vi.useRealTimers();
  }
});

it('withholds large inbound rollups until they match the refetched or hydrated structure', async () => {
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
  const displayed: { remark: string; fetched: boolean; pending: boolean; count?: number }[] = [];
  const { result } = renderHook(
    () => {
      const data = useInbounds();
      useLayoutEffect(() => {
        const row = data.dbInbounds[0];
        if (row)
          displayed.push({
            remark: row.remark,
            fetched: data.fetched,
            pending: data.clientCountsPending,
            count: data.clientCount[row.id]?.clients,
          });
      });
      return data;
    },
    { wrapper },
  );
  await waitFor(() => expect(result.current.clientCount[seed.id]?.clients).toBe(7000));
  const expectSnapshot = async (count: number, remark: string, large: boolean) => {
    await waitFor(() => expect(result.current.clientCount[seed.id]?.clients).toBe(count));
    const views = displayed.filter((view) => view.remark === remark);
    expect(views).toContainEqual({ remark, fetched: true, pending: false, count });
    if (large)
      expect(views).toContainEqual({ remark, fetched: true, pending: true, count: undefined });
    for (const view of views) {
      expect(view.fetched).toBe(true);
      expect(view.count).toBe(view.pending ? undefined : count);
    }
  };
  for (const [count, remark, large] of [
    [8000, 'large refetch', true],
    [1, 'small refetch', false],
    [9000, 'large again', true],
  ] as const) {
    act(() => queryClient.setQueryData(keys.inbounds.slim(), [withClients(count, remark)]));
    await expectSnapshot(count, remark, large);
  }
  vi.mocked(HttpUtil.get).mockResolvedValueOnce(new Msg(true, '', withClients(10000, 'hydrated')));
  await act(async () => {
    expect(await result.current.hydrateInbound(seed.id)).not.toBeNull();
  });
  await expectSnapshot(10000, 'hydrated', true);
});

it('keeps the search, node filter and selection through large-list refetch and detail hydration', async () => {
  const { queryClient, rows } = seedInbounds();
  const clients = (count: number) =>
    JSON.stringify({
      clients: Array.from({ length: count }, (_, i) => ({
        email: `member-${i}@example.test`,
        enable: true,
      })),
    });
  const local = { ...rows[0], remark: 'Kept local', settings: clients(7000) };
  const remote = { ...rows[1], remark: 'Kept remote', nodeId: 7 };
  queryClient.setQueryData(keys.inbounds.slim(), [local, remote]);
  queryClient.setQueryDefaults(keys.nodes.list(), { staleTime: Infinity });
  queryClient.setQueryData(keys.nodes.list(), [
    { id: 7, name: 'Remote', enable: true, status: 'online' },
  ]);
  queryClient.setQueryData(keys.hosts.list(), []);
  const get = vi.mocked(HttpUtil.get);
  const fallback = get.getMockImplementation();
  get.mockImplementation(async (url, ...args) =>
    url === '/panel/api/inbounds/get/1'
      ? new Msg(true, '', { ...local, remark: 'Kept hydrated', settings: clients(9000) })
      : ((await fallback?.(url, ...args)) ?? new Msg(true, '', [])),
  );

  const view = renderWithProviders(
    <MemoryRouter>
      <InboundsPage />
    </MemoryRouter>,
    { queryClient },
  );
  try {
    await screen.findAllByText('7000');
    const search = screen.getByRole('textbox', { name: 'Search' });
    fireEvent.change(search, { target: { value: 'Kept' } });
    fireEvent.mouseDown(screen.getByRole('combobox', { name: 'Nodes' }));
    fireEvent.click(await screen.findByText('Local (this panel)'));
    const row = () => screen.getByRole('row', { name: /Kept (local|refetched|hydrated)/ });
    fireEvent.click(within(row()).getByRole('checkbox'));
    const expectContext = () => {
      expect(screen.getByRole('textbox', { name: 'Search' })).toBe(search);
      expect((search as HTMLInputElement).value).toBe('Kept');
      expect(screen.queryByText('Kept remote')).toBeNull();
      expect((within(row()).getByRole('checkbox') as HTMLInputElement).checked).toBe(true);
    };
    expectContext();

    act(() =>
      queryClient.setQueryData(keys.inbounds.slim(), [
        { ...local, remark: 'Kept refetched', settings: clients(8000) },
        remote,
      ]),
    );
    await screen.findAllByText('8000');
    expectContext();

    fireEvent.click(within(row()).getByRole('button', { name: 'Edit' }));
    await screen.findAllByText('9000');
    expectContext();
  } finally {
    view.unmount();
    getSharedWebSocketClient().disconnect();
    if (fallback) get.mockImplementation(fallback);
  }
});

it('reuses the current rollup cache for subscribed websocket updates after defaults change', async () => {
  const { queryClient, wrapper } = seedInbounds();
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
  const socketClient = getSharedWebSocketClient();
  socketClient.disconnect();
  vi.stubGlobal('WebSocket', FixtureSocket);
  const { result, unmount } = renderHook(
    () => {
      const data = useInbounds();
      useWebSocket({ client_stats: data.applyClientStatsEvent });
      return data;
    },
    { wrapper },
  );

  try {
    await waitFor(() => expect(result.current.clientCount[1]?.clients).toBe(1));
    act(() => queryClient.setQueryData(keys.settings.defaults(), { expireDiff: 3 }));
    await waitFor(() => expect(result.current.expireDiff).toBe(3 * 86400000));
    const afterDefaults = result.current.clientCount[1];
    const [socket] = sockets;
    if (!socket) throw new Error('WebSocket was not connected');
    act(() =>
      socket.dispatchEvent(
        new MessageEvent('message', {
          data: JSON.stringify({
            type: 'client_stats',
            payload: { inbounds: [{ id: 1, up: 99 }] },
          }),
        }),
      ),
    );
    expect(result.current.dbInbounds[0].up).toBe(99);
    expect(result.current.clientCount[1]).toBe(afterDefaults);
  } finally {
    unmount();
    socketClient.disconnect();
    vi.unstubAllGlobals();
  }
});

it('does not attribute shared online clients without matching inbound activity', async () => {
  const { rows, queryClient, wrapper } = seedInbounds();
  queryClient.setQueryData(
    keys.inbounds.slim(),
    rows.map((row) => ({
      ...row,
      originNodeGuid: 'shared-node',
      settings: JSON.stringify({ clients: [{ email: 'c1@x', enable: true }] }),
    })),
  );
  const { result } = renderHook(() => useInbounds(), { wrapper });
  await waitFor(() => expect(result.current.dbInbounds).toHaveLength(2));
  const publish = (
    onlineByGuid: Record<string, string[]>,
    activeInbounds: Record<string, string[] | null>,
  ) => act(() => result.current.applyTrafficEvent({ onlineByGuid, activeInbounds }));
  publish({ 'shared-node': ['c1@x'] }, {});
  expect(result.current.clientCount[1].online).toEqual([]);
  expect(result.current.clientCount[1].onlineAttribution).toBe('unavailable');
  expect(result.current.clientCount[2].onlineAttribution).toBe('unavailable');
  publish({ 'shared-node': ['c1@x'] }, { 'shared-node': ['in-2', '\0'] });
  expect(result.current.clientCount[1].onlineAttribution).toBe('unavailable');
  expect(result.current.clientCount[2].onlineAttribution).toBe('inbound');
  expect(result.current.clientCount[2].online).toEqual(['c1@x']);
  publish({ 'shared-node': ['c1@x'] }, { 'shared-node': [] });
  expect(result.current.clientCount[1].online).toEqual([]);
  expect(result.current.clientCount[1].onlineAttribution).toBe('inbound');
  publish({ 'shared-node': ['c1@x'] }, { 'shared-node': ['in-2'] });
  expect(result.current.clientCount[1].online).toEqual([]);
  expect(result.current.clientCount[2].online).toEqual(['c1@x']);
  publish({}, {});
  expect(result.current.clientCount[2].onlineAttribution).toBe('unavailable');
  publish({ 'shared-node': ['c1@x'] }, { 'shared-node': null });
  expect(result.current.clientCount[2].onlineAttribution).toBe('node');
  expect(result.current.clientCount[2].online).toEqual(['c1@x']);
  publish({ 'shared-node': [] }, { 'shared-node': [] });
  expect(result.current.clientCount[2].onlineAttribution).toBe('inbound');
  expect(result.current.clientCount[2].online).toEqual([]);
});

it('keeps online status pending while the activity query is unresolved', async () => {
  const { queryClient, wrapper } = seedInbounds();
  queryClient.removeQueries({ queryKey: keys.clients.activeInbounds() });
  const post = vi.mocked(HttpUtil.post);
  const fallback = post.getMockImplementation();
  post.mockImplementation(() => new Promise(() => {}));
  try {
    const { result } = renderHook(() => useInbounds(), { wrapper });
    await waitFor(() => expect(result.current.clientCount[1].onlineAttribution).toBe('pending'));
    expect(result.current.clientCount[1].online).toEqual([]);
  } finally {
    if (fallback) post.mockImplementation(fallback);
  }
});

it.each(['onlinesByGuid', 'activeInbounds'] as const)(
  'retries failed %s attribution without reloading successful queries',
  async (source) => {
    const { queryClient, rows } = seedInbounds();
    queryClient.setQueryData(keys.inbounds.slim(), [{ ...rows[0], remark: 'Retry inbound' }]);
    queryClient.setQueryDefaults(keys.nodes.list(), { staleTime: Infinity });
    queryClient.setQueryData(keys.nodes.list(), []);
    queryClient.setQueryData(keys.hosts.list(), []);
    queryClient.setQueryData(keys.clients.onlinesByGuid(), { 'node-1': [] });
    queryClient.setQueryData(keys.clients.activeInbounds(), { 'node-1': [] });
    queryClient.removeQueries({ queryKey: keys.clients[source](), exact: true });

    let finishRetry!: (message: Msg) => void;
    const pending = new Promise<Msg>((resolve) => (finishRetry = resolve));
    const post = vi.mocked(HttpUtil.post);
    const fallback = post.getMockImplementation();
    const retryEndpoint = `/panel/api/clients/${source}`;
    const request = vi
      .fn()
      .mockResolvedValueOnce(new Msg(false, 'Unavailable'))
      .mockReturnValueOnce(pending);
    const otherRequests = vi.fn(fallback);
    post.mockImplementation((url, ...args) =>
      url === retryEndpoint ? request() : otherRequests(url, ...args),
    );
    const view = renderWithProviders(
      <MemoryRouter>
        <InboundsPage />
      </MemoryRouter>,
      { queryClient },
    );
    try {
      const alert = await screen.findByRole('alert');
      const row = () => screen.getByRole('row', { name: /Retry inbound/ });
      expect(within(row()).queryByText(/^Online: 0$/i)).toBeNull();
      fireEvent.click(within(alert).getByRole('button', { name: 'Refresh' }));
      await waitFor(() => expect(request).toHaveBeenCalledTimes(2));
      expect(screen.getByRole('alert')).toBe(alert);
      await act(async () => finishRetry(new Msg(true, '', { 'node-1': [] })));
      await within(row()).findByText(/^Online: 0$/i);
      expect(screen.queryByRole('alert')).toBeNull();
      expect(otherRequests).not.toHaveBeenCalled();
    } finally {
      view.unmount();
      getSharedWebSocketClient().disconnect();
      if (fallback) post.mockImplementation(fallback);
    }
  },
);
