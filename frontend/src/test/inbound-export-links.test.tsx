import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeAll, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/hooks/useWebSocket', () => ({ useWebSocket: () => {} }));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

beforeAll(async () => {
  await import('@/components/feedback/TextModal');
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const ALL_LINKS = '/panel/api/inbounds/allLinks';
const BACKEND_LINKS = [
  'vless://11111111-2222-4333-8444-555555555555@edge.example.com:443?type=tcp&security=tls#Edge-alice',
  'vless://11111111-2222-4333-8444-555555555555@backup.example.com:8443?type=tcp&security=tls#Edge-backup-alice',
];

// The export goes through the real HttpUtil and fetch, so the shared error
// handling decides how many toasts a failure shows.
async function exportLinks(status: number, body: unknown) {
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
  queryClient.setQueryData(keys.clients.onlines(), []);
  queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
  queryClient.setQueryData(keys.clients.activeInbounds(), {});
  queryClient.setQueryData(keys.clients.lastOnline(), {});
  const fetch = vi.fn(
    async () =>
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      }),
  );
  vi.stubGlobal('fetch', fetch);
  const get = vi.mocked(HttpUtil.get);
  get.mockRestore();
  const realGet = HttpUtil.get.bind(HttpUtil);
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url, params, options) => {
    if (url === ALL_LINKS) return realGet(url, params, options);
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
  await waitFor(() => expect(fetch).toHaveBeenCalledTimes(1));
  expect(fetch.mock.calls[0]).toEqual([
    expect.stringMatching(/\/panel\/api\/inbounds\/allLinks\?inboundId=7$/),
    expect.anything(),
  ]);
  expect(vi.mocked(HttpUtil.get)).not.toHaveBeenCalledWith('/panel/api/inbounds/get/7');
}

const toasts = () =>
  [...document.querySelectorAll('.ant-message-notice')].map((notice) => notice.textContent);

async function exportedText() {
  const dialog = within(await screen.findByRole('dialog', { name: 'Export inbound links' }));
  return dialog.getByRole<HTMLTextAreaElement>('textbox', { name: 'Export inbound links' }).value;
}

it('exports the inbound links the subscription renders without loading hosts or the full inbound', async () => {
  await exportLinks(200, { success: true, msg: '', obj: BACKEND_LINKS });
  expect((await exportedText()).split(/\r?\n/)).toEqual(BACKEND_LINKS);
});

it('opens an empty export, without an error, when the inbound has no links', async () => {
  await exportLinks(200, { success: true, msg: '', obj: null });
  expect(await exportedText()).toBe('');
  expect(toasts()).toEqual([]);
});

it.each([
  [
    'a refused request',
    400,
    { success: false, msg: 'Failed to obtain (invalid inboundId "x")' },
    'Failed to obtain (invalid inboundId "x")',
  ],
  [
    'a response it cannot read',
    200,
    { success: true, msg: '', obj: { links: BACKEND_LINKS } },
    '/panel/api/inbounds/allLinks response failed validation',
  ],
])('reports %s once and opens no export', async (_case, status, body, message) => {
  vi.spyOn(console, 'warn').mockImplementation(() => {});
  await exportLinks(status, body);
  await waitFor(() => expect(toasts()).toEqual([message]));
  expect(screen.queryByRole('dialog', { name: 'Export inbound links' })).toBeNull();
});
