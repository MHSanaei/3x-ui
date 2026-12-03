import { act, screen, within } from '@testing-library/react';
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

it('keeps the selected inbound info tab and loaded IPs across live counter updates', async () => {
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
  queryClient.setQueryData(keys.settings.defaults(), { ipLimitEnable: true });
  queryClient.setQueryData(keys.hosts.list(), []);
  queryClient.setQueryData(keys.nodes.list(), []);
  queryClient.setQueryData(keys.clients.onlines(), []);
  queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
  queryClient.setQueryData(keys.clients.activeInbounds(), {});
  queryClient.setQueryData(keys.clients.lastOnline(), {});
  vi.mocked(HttpUtil.get).mockResolvedValue(
    new Msg(true, '', { inbound, totalPeers: 0, peerOffset: 0 }),
  );
  const clientIp = '192.0.2.5';
  const post = vi
    .mocked(HttpUtil.post)
    .mockImplementation(
      async (url) => new Msg(true, '', url.startsWith('/panel/api/clients/ips/') ? [clientIp] : {}),
    );

  const user = userEvent.setup();
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage />
    </MemoryRouter>,
    { queryClient },
  );
  await user.click(await screen.findByRole('button', { name: /^more$/i }));
  await user.click(await screen.findByRole('menuitem', { name: 'Inbound Information' }));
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
  expect(post.mock.calls.filter(([url]) => url.startsWith('/panel/api/clients/ips/'))).toHaveLength(
    1,
  );
});
