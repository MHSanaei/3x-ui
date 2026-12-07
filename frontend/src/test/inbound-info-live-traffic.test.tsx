import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

const socket = vi.hoisted(() => ({
  handlers: {} as Record<string, (payload: unknown) => void>,
}));
vi.mock('@/hooks/useWebSocket', () => ({
  useWebSocket: (handlers: typeof socket.handlers) => {
    socket.handlers = handlers;
  },
}));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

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
    const get = vi
      .mocked(HttpUtil.get)
      .mockClear()
      .mockImplementation(async (url) => {
        if (url === '/panel/api/inbounds/summary') return new Msg(true, '', [summary]);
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
        <InboundsPage {...(summaryMode ? { summaryMode } : {})} />
      </MemoryRouter>,
      { queryClient },
    );
    if (!summaryMode) {
      const row = await screen.findByRole('row', { name: /Edge/ });
      expect(within(row).getAllByText('1', { selector: '.client-count-tag' })).toHaveLength(2);
    }
    await user.click(await screen.findByRole('button', { name: /^more$/i }));
    await user.click(await screen.findByRole('menuitem', { name: 'Inbound Information' }));
    expect(get.mock.calls.some(([url]) => url === '/panel/api/inbounds/summary')).toBe(summaryMode);
    const dialog = within(await screen.findByRole('dialog', { name: 'Inbound Information' }));
    await dialog.findByText(clientIp);
    const inboundTab = dialog.getByRole('tab', { name: 'Inbound' });
    await user.click(inboundTab);

    act(() =>
      socket.handlers.client_stats({
        inbounds: [{ id: inbound.id, up: 1024, down: 0, total: 0, enable: true }],
        clients: [{ ...stats, up: 1024 }],
      }),
    );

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
  queryClient.setQueryData(keys.inbounds.slim(), [
    { id: 7, remark: 'Edge', port: 7000, protocol: 'socks', settings: {} },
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
      <InboundsPage />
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
