import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { beforeAll, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

const socket = vi.hoisted(() => ({
  handlers: {} as Record<string, (payload: unknown) => void>,
  summaryHandlers: new Map<string, (payload: unknown) => void>(),
}));
vi.mock('@/hooks/useWebSocket', () => ({
  useWebSocket: (handlers: typeof socket.handlers) => {
    socket.handlers = handlers;
  },
}));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/api/websocket', () => ({
  getSharedWebSocketClient: () => ({
    isConnected: false,
    on: (event: string, handler: (payload: unknown) => void) =>
      socket.summaryHandlers.set(event, handler),
    off: (event: string) => socket.summaryHandlers.delete(event),
  }),
}));

beforeAll(async () => {
  await import('@/pages/inbounds/info/PagedInboundInfoModal');
});

it.each([false, true])(
  'keeps the info tab and loaded IPs across traffic (summary: %s)',
  async (summaryMode) => {
    const client = { email: 'edge@example.test', enable: true, limitIp: 1 };
    const stats = { email: client.email, up: 0, down: 0, total: 0, expiryTime: 0, enable: true };
    const inbound = {
      id: 7,
      protocol: 'socks',
      remark: 'Edge',
      tag: 'inbound-7000',
      port: 7000,
      enable: true,
      settings: { clients: [client] },
      streamSettings: { network: 'tcp', security: 'none' },
      clientStats: [stats],
    };
    const queryClient = makeTestQueryClient();
    queryClient.setDefaultOptions({ queries: { retry: false, staleTime: Infinity } });
    queryClient.setQueryData(keys.inbounds.slim(), [inbound]);
    const summary = {
      id: inbound.id,
      protocol: inbound.protocol,
      remark: inbound.remark,
      tag: inbound.tag,
      port: inbound.port,
      enable: inbound.enable,
      listen: '',
      subSortIndex: 0,
      trafficReset: 'never',
      trafficResetDay: 0,
      lastTrafficResetTime: 0,
      excludeFromSub: false,
      shareAddrStrategy: 'node',
      shareAddr: '',
      network: 'tcp',
      security: 'none',
      udpSupported: false,
      nodeId: null,
      originNodeGuid: '',
      up: 0,
      down: 0,
      total: 0,
      expiryTime: 0,
      counts: { total: 0, active: 0, disabled: 0, depleted: 0, expiring: 0 },
      online: null,
      onlineAttribution: 'unsupported',
    };
    queryClient.setQueryData(keys.settings.defaults(), { ipLimitEnable: true });
    queryClient.setQueryData(keys.hosts.list(), []);
    queryClient.setQueryData(keys.nodes.list(), []);
    queryClient.setQueryData(keys.clients.onlines(), []);
    queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
    queryClient.setQueryData(keys.clients.activeInbounds(), {});
    queryClient.setQueryData(keys.clients.lastOnline(), {});
    let summaryUp = 0;
    const get = vi
      .mocked(HttpUtil.get)
      .mockClear()
      .mockImplementation(async (url) => {
        if (url === '/panel/api/inbounds/summary')
          return new Msg(true, '', [{ ...summary, up: summaryUp }]);
        if (url === '/panel/api/inbounds/7/info')
          return new Msg(true, '', { inbound, totalPeers: 0, peerOffset: 0 });
        throw new Error('Unexpected GET ' + url);
      });
    const clientIp = '192.0.2.5';
    const post = vi
      .mocked(HttpUtil.post)
      .mockImplementation(
        async (url) =>
          new Msg(true, '', url.startsWith('/panel/api/clients/ips/') ? [clientIp] : {}),
      );

    const user = userEvent.setup();
    renderWithProviders(
      <MemoryRouter>
        <InboundsPage summaryMode={summaryMode} />
      </MemoryRouter>,
      { queryClient },
    );
    const row = await screen.findByRole('row', { name: /Edge/ });
    if (!summaryMode) {
      expect(within(row).getAllByText('1', { selector: '.client-count-tag' })).toHaveLength(2);
    }
    await user.click(within(row).getByRole('button', { name: /^more$/i }));
    await user.click(await screen.findByRole('menuitem', { name: 'Inbound Information' }));
    expect(get.mock.calls.some(([url]) => url === '/panel/api/inbounds/summary')).toBe(summaryMode);
    const dialog = within(await screen.findByRole('dialog', { name: 'Inbound Information' }));
    await dialog.findByText(clientIp);
    const inboundTab = dialog.getByRole('tab', { name: 'Inbound' });
    await user.click(inboundTab);

    const traffic = {
      inbounds: [{ id: inbound.id, up: 1024, down: 0, total: 0, enable: true }],
      clients: [{ ...stats, up: 1024 }],
    };
    if (summaryMode) {
      summaryUp = 1024;
      const now = vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 15_000);
      try {
        act(() => socket.summaryHandlers.get('client_stats')?.(traffic));
        await waitFor(() =>
          expect(queryClient.getQueryData(keys.inbounds.summary())).toMatchObject([{ up: 1024 }]),
        );
      } finally {
        now.mockRestore();
      }
    } else {
      act(() => socket.handlers.client_stats(traffic));
    }

    expect(inboundTab.getAttribute('aria-selected')).toBe('true');
    await user.click(dialog.getByRole('tab', { name: 'Client' }));
    expect(dialog.getByText(clientIp)).toBeTruthy();
    expect(
      post.mock.calls.filter(([url]) => url.startsWith('/panel/api/clients/ips/')),
    ).toHaveLength(1);
  },
);

it('keeps rows while defaults and cached Hosts fail, and re-enables info only after retry', async () => {
  const queryClient = makeTestQueryClient();
  queryClient.setDefaultOptions({ queries: { retry: false, staleTime: Infinity } });
  queryClient.setQueryData(keys.inbounds.summary(), [
    {
      id: 7,
      remark: 'Edge',
      enable: true,
      port: 7000,
      protocol: 'socks',
      tag: 'inbound-7000',
      listen: '',
      subSortIndex: 0,
      trafficReset: 'never',
      trafficResetDay: 0,
      lastTrafficResetTime: 0,
      excludeFromSub: false,
      shareAddrStrategy: 'node',
      shareAddr: '',
      network: 'tcp',
      security: 'none',
      udpSupported: false,
      nodeId: null,
      originNodeGuid: '',
      up: 0,
      down: 0,
      total: 0,
      expiryTime: 0,
      counts: { total: 0, active: 0, disabled: 0, depleted: 0, expiring: 0 },
      online: null,
      onlineAttribution: 'unsupported' as const,
    },
  ]);
  queryClient.setQueryData(keys.hosts.list(), [{ id: 1, remark: 'Old host' }]);
  queryClient.setQueryData(keys.nodes.list(), []);
  queryClient.setQueryData(keys.clients.onlines(), []);
  queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
  queryClient.setQueryData(keys.clients.activeInbounds(), {});
  queryClient.setQueryData(keys.clients.lastOnline(), {});

  let defaultsAvailable = false;
  let hostsAvailable = false;
  vi.mocked(HttpUtil.post).mockImplementation(async () =>
    defaultsAvailable ? new Msg(true, '', {}) : new Msg(false, 'Defaults unavailable'),
  );
  const get = vi
    .mocked(HttpUtil.get)
    .mockClear()
    .mockImplementation(async (url) => {
      if (url === '/panel/api/hosts/list')
        return hostsAvailable ? new Msg(true, '', []) : new Msg(false, 'Hosts unavailable');
      if (url === '/panel/api/inbounds/7/info')
        return new Msg(true, '', {
          inbound: { id: 7, protocol: 'socks' },
          totalPeers: 0,
          peerOffset: 0,
        });
      throw new Error('Unexpected GET ' + url);
    });

  const user = userEvent.setup();
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage summaryMode />
    </MemoryRouter>,
    { queryClient },
  );
  const defaults = await screen.findByText(/Defaults unavailable/);
  const row = screen.getByRole('row', { name: /Edge/ });
  const openInfo = async () => {
    await user.click(within(row).getByRole('button', { name: /^more$/i }));
    await user.click(await screen.findByRole('menuitem', { name: 'Inbound Information' }));
  };
  await openInfo();
  expect(get.mock.calls.some(([url]) => url === '/panel/api/inbounds/7/info')).toBe(false);

  await act(() => queryClient.invalidateQueries({ queryKey: keys.hosts.list() }));
  const hosts = await screen.findByText(/Hosts unavailable/);
  defaultsAvailable = true;
  await user.click(within(defaults.closest('[role="alert"]') as HTMLElement).getByRole('button'));
  await waitFor(() => expect(defaults.isConnected).toBe(false));
  await openInfo();
  expect(get.mock.calls.some(([url]) => url === '/panel/api/inbounds/7/info')).toBe(false);

  hostsAvailable = true;
  await user.click(within(hosts.closest('[role="alert"]') as HTMLElement).getByRole('button'));
  await waitFor(() => expect(hosts.isConnected).toBe(false));
  await openInfo();
  await waitFor(() =>
    expect(get.mock.calls.some(([url]) => url === '/panel/api/inbounds/7/info')).toBe(true),
  );
});

function renderInbounds(rows: object[], defaults: object = {}, summaryMode = false) {
  const queryClient = makeTestQueryClient();
  queryClient.setDefaultOptions({ queries: { retry: false, staleTime: Infinity } });
  queryClient.setQueryData(summaryMode ? keys.inbounds.summary() : keys.inbounds.slim(), rows);
  queryClient.setQueryData(keys.settings.defaults(), defaults);
  queryClient.setQueryData(keys.hosts.list(), []);
  queryClient.setQueryData(keys.nodes.list(), []);
  queryClient.setQueryData(keys.clients.onlines(), []);
  queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
  queryClient.setQueryData(keys.clients.activeInbounds(), {});
  queryClient.setQueryData(keys.clients.lastOnline(), {});
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage summaryMode={summaryMode} />
    </MemoryRouter>,
    { queryClient },
  );
}

it.each([
  { summaryMode: false, annotated: false },
  { summaryMode: false, annotated: true },
  { summaryMode: true, annotated: false },
  { summaryMode: true, annotated: true },
])(
  'projects the correct fallback parent (summary: $summaryMode, annotated: $annotated)',
  async ({ summaryMode, annotated }) => {
    const unrelated = {
      id: 1,
      protocol: 'vless',
      remark: 'Unrelated',
      port: 443,
      settings: {
        clients: [{ email: 'slim@example.test', enable: true }],
        fallbacks: [{ dest: '@other' }],
      },
      streamSettings: { network: 'tcp', security: 'tls' },
    };
    const master = {
      ...unrelated,
      id: 2,
      remark: 'Matching parent',
      port: 8444,
      settings: { fallbacks: [{ dest: '@child' }] },
    };
    const child = {
      id: 7,
      protocol: 'socks',
      remark: 'Fallback child',
      listen: '@child',
      port: 7000,
      fallbackParent: annotated ? { masterId: 2, path: '' } : null,
    };
    const get = vi
      .mocked(HttpUtil.get)
      .mockClear()
      .mockImplementation(async (url) => {
        if (url === '/panel/api/inbounds/7/info')
          return new Msg(true, '', { inbound: child, totalPeers: 0, peerOffset: 0 });
        if (url === '/panel/api/inbounds/get/2') return new Msg(true, '', master);
        return new Msg(false, 'Unrelated inbound unavailable');
      });
    if (summaryMode) {
      const summary = [unrelated, master, child].map((inbound) => ({
        id: inbound.id,
        remark: inbound.remark,
        protocol: inbound.protocol,
        port: inbound.port,
        listen: inbound === child ? child.listen : '',
        network: 'tcp',
        security: 'none',
        counts: { total: 0, active: 0, disabled: 0, depleted: 0, expiring: 0 },
        online: null,
        onlineAttribution: 'unsupported',
        fallbackParent: inbound === child ? child.fallbackParent : null,
        legacyFallbackMasterId: inbound === child && !annotated ? master.id : undefined,
      }));
      renderInbounds(summary, {}, true);
    } else {
      renderInbounds([unrelated, master, child]);
    }
    const user = userEvent.setup();
    const row = await screen.findByRole('row', { name: /Fallback child/ });
    await user.click(within(row).getByRole('button', { name: /^more$/i }));
    await user.click(await screen.findByRole('menuitem', { name: 'Inbound Information' }));
    const dialog = within(await screen.findByRole('dialog', { name: 'Inbound Information' }));
    await dialog.findByText('8444');
    const requests = get.mock.calls
      .map(([url]) => url)
      .filter((url) => url.includes('/inbounds/get/'));
    expect(requests).toEqual(summaryMode || annotated ? ['/panel/api/inbounds/get/2'] : []);
  },
);

it('shows a start-after-first-use period shorter than a day the way the client list does', async () => {
  const client = { email: 'trial@example.test', enable: true, expiryTime: -3_600_000 };
  const inbound = {
    id: 7,
    protocol: 'socks',
    remark: 'Trial',
    port: 7000,
    settings: { clients: [client] },
    streamSettings: { network: 'tcp', security: 'none' },
  };
  vi.mocked(HttpUtil.get)
    .mockClear()
    .mockImplementation(async () => new Msg(true, '', { inbound, totalPeers: 0, peerOffset: 0 }));
  renderInbounds([inbound]);
  const user = userEvent.setup();
  const row = await screen.findByRole('row', { name: /Trial/ });
  await user.click(within(row).getByRole('button', { name: /^more$/i }));
  await user.click(await screen.findByRole('menuitem', { name: 'Inbound Information' }));
  const dialog = within(await screen.findByRole('dialog', { name: 'Inbound Information' }));
  expect(await dialog.findByText('0.04d')).toBeTruthy();
});

it('reports a failed inbound during bulk subscription export and can retry the whole export', async () => {
  const first = { id: 1, protocol: 'vless', remark: 'First', port: 443 };
  const second = { ...first, id: 2, remark: 'Second', port: 8444 };
  const get = vi
    .mocked(HttpUtil.get)
    .mockClear()
    .mockImplementation(async (url) => {
      if (url === '/panel/api/inbounds/get/1')
        return new Msg(true, '', { ...first, settings: { clients: [{ subId: 'first' }] } });
      if (url === '/panel/api/inbounds/get/2') return new Msg(false, 'Receiver unavailable');
      throw new Error('Unexpected GET ' + url);
    });
  renderInbounds([first, second], { subEnable: true, subURI: 'https://example.test/sub/' });
  const user = userEvent.setup();
  const startExport = async () => {
    await user.click(await screen.findByRole('button', { name: 'General Actions' }));
    await user.click(
      await screen.findByRole('menuitem', { name: 'Export All URLs — Subscription' }),
    );
  };
  await startExport();
  await screen.findByText(/Second.*Receiver unavailable/);
  expect(screen.queryByRole('dialog', { name: 'Export all subscription links' })).toBeNull();

  get.mockImplementation(async (url) => {
    const inbound = url.endsWith('/1') ? first : second;
    const clients = [{ subId: 'first' }, { subId: 'second' }].slice(0, inbound.id);
    return new Msg(true, '', { ...inbound, settings: { clients } });
  });
  await startExport();
  await waitFor(() =>
    expect(
      get.mock.calls.map(([url]) => url).filter((url) => url.includes('/inbounds/get/')),
    ).toEqual([
      '/panel/api/inbounds/get/1',
      '/panel/api/inbounds/get/2',
      '/panel/api/inbounds/get/1',
      '/panel/api/inbounds/get/2',
    ]),
  );
  const dialog = within(
    await screen.findByRole('dialog', { name: 'Export all subscription links' }, { timeout: 5000 }),
  );
  const textbox = dialog.getByRole<HTMLTextAreaElement>('textbox', {
    name: 'Export all subscription links',
  });
  expect(textbox.value).toBe('https://example.test/sub/first\nhttps://example.test/sub/second');
});
