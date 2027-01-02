import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import ClientsPage from '@/pages/clients/ClientsPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const SERVER_PAGE_LIMIT = 200;
let emails: string[];
let listFails: boolean;

const clientNumber = (n: number) => `client-${String(n).padStart(3, '0')}@example.test`;

// Pages as ClientService.ListPaged does, its limit included.
function listPage(url: string) {
  const params = new URL(url, 'http://panel.test').searchParams;
  const page = Number(params.get('page'));
  const pageSize = Math.min(Number(params.get('pageSize')), SERVER_PAGE_LIMIT);
  const items = emails
    .slice((page - 1) * pageSize, page * pageSize)
    .map((email) => ({ id: emails.indexOf(email) + 1, email, enable: true }));
  return new Msg(true, '', {
    items,
    page,
    pageSize,
    total: emails.length,
    filtered: emails.length,
  });
}

function renderPage(pageSize: number) {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.startsWith('/panel/api/clients/list/paged?')) {
      return listFails ? new Msg(false, 'list failed') : listPage(url);
    }
    return new Msg(true, '', url === '/panel/api/setting/all' ? {} : []);
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', { pageSize });
    const deleted = /\/clients\/del\/([^?]+)/.exec(url)?.[1];
    if (deleted) emails = emails.filter((email) => email !== decodeURIComponent(deleted));
    return new Msg(true, '', []);
  });
  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientsPage />
      </ConfigProvider>
    </MemoryRouter>,
  );
}

const shown = () =>
  [...document.querySelectorAll('tr[data-row-key]')].map((row) => row.getAttribute('data-row-key'));

const goToPage = (n: number) =>
  fireEvent.click(within(screen.getByTitle(String(n))).getByRole('button'));

async function deleteClient(email: string) {
  const row = screen.getByRole('row', { name: new RegExp(email) });
  fireEvent.click(within(row).getByRole('button', { name: 'Delete' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));
}

describe('Clients page paging', () => {
  beforeEach(() => {
    localStorage.clear();
    listFails = false;
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('goes to the last page there is when the open one is emptied', async () => {
    emails = [1, 2, 3].map(clientNumber);
    renderPage(2);
    await screen.findByText(clientNumber(1));
    goToPage(2);
    await waitFor(() => expect(shown()).toEqual([clientNumber(3)]));

    await deleteClient(clientNumber(3));
    await waitFor(() => expect(shown()).toEqual([clientNumber(1), clientNumber(2)]));
  });

  it('pages by what the server returns when the configured size is larger', async () => {
    emails = Array.from({ length: SERVER_PAGE_LIMIT + 1 }, (_, i) => clientNumber(i + 1));
    renderPage(500);
    await screen.findByText(clientNumber(1));
    goToPage(2);
    await waitFor(() => expect(shown()).toEqual([clientNumber(SERVER_PAGE_LIMIT + 1)]));
  });

  it('keeps the list when reading it again fails, and says so', async () => {
    emails = [1, 2].map(clientNumber);
    renderPage(25);
    await screen.findByText(clientNumber(1));
    listFails = true;
    act(() => {
      window.dispatchEvent(new Event('visibilitychange'));
    });
    expect(await screen.findByText('list failed')).toBeTruthy();
    expect(shown()).toEqual([clientNumber(1), clientNumber(2)]);

    listFails = false;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(screen.queryByText('list failed')).toBeNull());
  });
});
