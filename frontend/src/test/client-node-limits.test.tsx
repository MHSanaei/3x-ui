import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';

import '@/pages/clients/ClientFormModal';
import ClientsPage from '@/pages/clients/ClientsPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const API = '/panel/api/clients';
const EMAIL = 'alice@example.test';
const GB = 1024 ** 3;
const NODES = [
  { id: 7, name: 'cdn', address: 'cdn.example.com', enable: true },
  { id: 8, name: 'berlin', address: 'de.example.com', enable: true },
  { id: 0, name: 'below', address: '', enable: true, transitive: true },
];
// Not a round number of GB: showing it must not change it.
const LIMIT = { clientId: 1, nodeId: 7, total: 50 * GB + 12_345, up: 2 * GB, down: 10 * GB };

function renderPage(nodeLimits: object[], nodes: object[] = NODES) {
  localStorage.removeItem('clientsFilterState');
  const row = { id: 1, email: EMAIL, enable: true, totalGB: 0 };
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.startsWith(API + '/list/paged?'))
      return new Msg(true, '', { items: [row], page: 1, pageSize: 25, total: 1, filtered: 1 });
    if (url.startsWith(API + '/get/'))
      return new Msg(true, '', { client: row, inboundIds: [4], externalLinks: [], nodeLimits });
    if (url === '/panel/api/nodes/list') return new Msg(true, '', nodes);
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    if (url === '/panel/api/inbounds/options')
      return new Msg(true, '', [
        { id: 4, port: 443, tag: 'vless-4', protocol: 'vless', enable: true },
      ]);
    return new Msg(true, '', []);
  });
  const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', { pageSize: 25 });
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    return new Msg(true, '', []);
  });
  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientsPage />
      </ConfigProvider>
    </MemoryRouter>,
  );
  const sent = () =>
    post.mock.calls
      .filter(([url]) => url.endsWith('/nodeLimits'))
      .map(([url, body]) => [url, body]);
  return { post, sent };
}

async function openForm(action: 'Edit' | 'Clone') {
  const row = await screen.findByRole('row', { name: new RegExp(EMAIL) });
  fireEvent.click(within(row).getByRole('button', { name: action }));
  return screen.findByRole('dialog');
}

async function submit(dialog: HTMLElement, name: 'Save' | 'Create') {
  fireEvent.click(within(dialog).getByRole('button', { name }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('node limits in the client form', () => {
  it('shows the usage and keeps an untouched limit to the byte', async () => {
    const { sent } = renderPage([LIMIT]);
    const dialog = await openForm('Edit');
    await within(dialog).findByText('12.00 GB / 50.00 GB');
    const node = within(dialog).getByRole<HTMLInputElement>('combobox', { name: 'cdn: Node' });
    expect(node.disabled).toBe(true);
    await submit(dialog, 'Save');
    expect(sent()).toEqual([
      [
        `${API}/${encodeURIComponent(EMAIL)}/nodeLimits`,
        { nodeLimits: [{ nodeId: 7, total: LIMIT.total }] },
      ],
    ]);
  });

  it('adds a limit for a node that has none yet and wants it above 0', async () => {
    const { sent, post } = renderPage([LIMIT]);
    const dialog = await openForm('Edit');
    fireEvent.click(await within(dialog).findByRole('button', { name: 'Add node limit' }));
    expect(within(dialog).getByRole('combobox', { name: 'berlin: Node' })).toBeTruthy();
    // Both nodes have a limit now, and the one below another node cannot get one here.
    const add = within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Add node limit' });
    expect(add.disabled).toBe(true);

    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await within(dialog).findByText('Enter a limit above 0 GB.');
    expect(post).not.toHaveBeenCalledWith(
      expect.stringContaining('/update/'),
      expect.anything(),
      expect.anything(),
    );

    fireEvent.change(
      within(dialog).getByRole('spinbutton', { name: 'berlin: Traffic Limit (GB)' }),
      {
        target: { value: '1.5' },
      },
    );
    await waitFor(() => expect(within(dialog).queryByText('Enter a limit above 0 GB.')).toBeNull());
    await submit(dialog, 'Save');
    expect(sent()[0]![1]).toEqual({
      nodeLimits: [
        { nodeId: 7, total: LIMIT.total },
        { nodeId: 8, total: 1.5 * GB },
      ],
    });
  });

  it('removes the last limit', async () => {
    const { sent } = renderPage([LIMIT]);
    const dialog = await openForm('Edit');
    fireEvent.click(await within(dialog).findByRole('button', { name: 'cdn: Delete' }));
    await submit(dialog, 'Save');
    expect(sent()[0]![1]).toEqual({ nodeLimits: [] });
  });

  it('gives a clone the limits without their usage', async () => {
    const { sent } = renderPage([LIMIT]);
    const dialog = await openForm('Clone');
    await within(dialog).findByText('0 B / 50.00 GB');
    await submit(dialog, 'Create');
    expect(sent()[0]![0]).not.toContain(encodeURIComponent(EMAIL));
    expect(sent()[0]![1]).toEqual({ nodeLimits: [{ nodeId: 7, total: LIMIT.total }] });
  });

  it('stays out of the way of a panel without nodes', async () => {
    const { sent } = renderPage([], []);
    const dialog = await openForm('Edit');
    expect(within(dialog).queryByRole('button', { name: 'Add node limit' })).toBeNull();
    await submit(dialog, 'Save');
    expect(sent()).toEqual([]);
  });
});
