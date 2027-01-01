import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import '@/pages/hosts/HostFormModal';
import HostsPage from '@/pages/hosts/HostsPage';
import { renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

const host = (groupId: string) => ({
  groupId,
  remark: `Host ${groupId}`,
  inboundIds: [5],
  hosts: [`${groupId}.example.com`],
});

let stored: ReturnType<typeof host>[];
let answer: { success: boolean; msg: string };
let listFails: boolean;
let inboundsFail: boolean;
let posts: { url: string; body: unknown }[];

const toasts = () =>
  [...document.querySelectorAll('.ant-message-notice')].map((notice) => notice.textContent);

async function openHosts() {
  renderWithProviders(
    <MemoryRouter>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <HostsPage />
      </ConfigProvider>
    </MemoryRouter>,
  );
  await screen.findByText('Host a');
}

const row = (groupId: string) => screen.getByRole('row', { name: new RegExp(`Host ${groupId}`) });

async function deleteHost(groupId: string) {
  fireEvent.click(within(row(groupId)).getByRole('button', { name: 'Delete' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));
}

async function click(groupId: string, name: string) {
  fireEvent.click(within(row(groupId)).getByRole('button', { name }));
}

async function saveForm() {
  await click('a', 'Edit');
  fireEvent.click(await screen.findByRole('button', { name: 'Save' }));
}

describe('Hosts page', () => {
  beforeEach(() => {
    // The components setup replaces HttpUtil, which is what shows the server's message here.
    vi.restoreAllMocks();
    stored = ['a', 'b', 'c'].map(host);
    answer = { success: true, msg: 'server message' };
    listFails = false;
    inboundsFail = false;
    posts = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(input instanceof Request ? input.url : input, location.href).pathname;
      if (init?.method !== 'POST') {
        if (listFails && url.includes('/hosts/')) {
          return Response.json({ success: false, msg: 'list failed' });
        }
        if (inboundsFail && url.endsWith('/inbounds/options')) {
          return Response.json({ success: false, msg: 'inbounds failed' });
        }
        return Response.json({
          success: true,
          msg: '',
          obj: url.includes('/hosts/') ? stored : [],
        });
      }
      posts.push({ url, body: init.body });
      const deleted = /\/hosts\/del\/(.+)$/.exec(url)?.[1];
      if (deleted && answer.success) stored = stored.filter((h) => h.groupId !== deleted);
      return Response.json(answer);
    });
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('no longer counts a deleted host as selected', async () => {
    await openHosts();
    fireEvent.click(within(row('a')).getByRole('checkbox'));
    fireEvent.click(within(row('b')).getByRole('checkbox'));
    await deleteHost('a');
    await waitFor(() => expect(screen.queryByText('Host a')).toBeNull());

    fireEvent.click(screen.getByRole('button', { name: /disable/i }));
    await waitFor(() => expect(posts).toHaveLength(2));
    expect(posts[1]).toEqual({
      url: '/panel/api/hosts/bulk/setEnable',
      body: JSON.stringify({ ids: ['b'], enable: false }),
    });
  });

  // Without them the form offers no inbound to put a host on.
  it('says that the inbounds did not load', async () => {
    inboundsFail = true;
    const page = openHosts();
    expect(await screen.findByText('inbounds failed')).toBeTruthy();

    inboundsFail = false;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await page;
    expect(screen.queryByText('inbounds failed')).toBeNull();
  });

  it('keeps the list when reading it again fails, and says so', async () => {
    await openHosts();
    listFails = true;
    await click('a', 'Move down');
    expect(await screen.findByText('list failed')).toBeTruthy();
    expect(row('c')).toBeTruthy();

    listFails = false;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(screen.queryByText('list failed')).toBeNull());
  });

  // The server answers each of these with a message of its own, which every request already shows.
  it.each([
    ['a delete', true, () => deleteHost('b')],
    ['a move', true, () => click('a', 'Move down')],
    ['a refused move', false, () => click('a', 'Move down')],
    ['a refused save', false, saveForm],
  ] as const)('shows one message for %s', async (_, success, run) => {
    answer = { success, msg: 'server message' };
    await openHosts();
    await run();
    await waitFor(() => expect(toasts()).not.toEqual([]));
    await act(async () => {});
    expect(toasts()).toEqual(['server message']);
  });
});
