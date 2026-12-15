import { screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { beforeAll, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/hooks/useWebSocket', () => ({ useWebSocket: () => {} }));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

beforeAll(async () => {
  await import('@/components/feedback/TextModal');
});

const BACKEND_LINKS = [
  'vless://11111111-2222-4333-8444-555555555555@edge.example.com:443?type=tcp&security=tls#Edge-alice',
  'vless://11111111-2222-4333-8444-555555555555@backup.example.com:8443?type=tcp&security=tls#Edge-backup-alice',
];

it('exports the inbound links the subscription renders', async () => {
  const inbound = {
    id: 7,
    protocol: 'vless',
    remark: 'Edge',
    tag: 'inbound-7000',
    port: 7000,
    enable: true,
    listen: '',
    settings: {
      decryption: 'none',
      clients: [{ id: '11111111-2222-4333-8444-555555555555', email: 'alice', enable: true }],
    },
    streamSettings: { network: 'tcp', security: 'none' },
    sniffing: {},
    clientStats: [],
  };
  const queryClient = makeTestQueryClient();
  queryClient.setDefaultOptions({ queries: { retry: false, staleTime: Infinity } });
  queryClient.setQueryData(keys.inbounds.slim(), [inbound]);
  queryClient.setQueryData(keys.settings.defaults(), {});
  queryClient.setQueryData(keys.hosts.list(), []);
  queryClient.setQueryData(keys.nodes.list(), []);
  queryClient.setQueryData(keys.clients.onlines(), []);
  queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
  queryClient.setQueryData(keys.clients.activeInbounds(), {});
  queryClient.setQueryData(keys.clients.lastOnline(), {});
  vi.mocked(HttpUtil.get)
    .mockClear()
    .mockImplementation(async (url, params) => {
      if (url === '/panel/api/inbounds/get/7') return new Msg(true, '', inbound);
      if (
        url === '/panel/api/inbounds/allLinks' &&
        (params as { inboundId?: number })?.inboundId === 7
      )
        return new Msg(true, '', BACKEND_LINKS);
      throw new Error('Unexpected GET ' + url);
    });

  const user = userEvent.setup();
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage />
    </MemoryRouter>,
    { queryClient },
  );
  const row = await screen.findByRole('row', { name: /Edge/ });
  await user.click(within(row).getByRole('button', { name: /^more$/i }));
  await user.click(await screen.findByRole('menuitem', { name: 'Export All URLs' }));

  const dialog = within(await screen.findByRole('dialog', { name: 'Export inbound links' }));
  const text = dialog.getByRole<HTMLTextAreaElement>('textbox', { name: 'Export inbound links' });
  expect(text.value.split(/\r?\n/)).toEqual(BACKEND_LINKS);
});
