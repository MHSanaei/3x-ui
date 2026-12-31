import '@testing-library/jest-dom/vitest';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';

import ClientsPage from '@/pages/clients/ClientsPage';
import { keys } from '@/api/queryKeys';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const API = '/panel/api/clients';

type Client = { id: number; email: string; enable: boolean; totalGB: number };

function renderPage(pageSize: number, initial: Client[]) {
  localStorage.removeItem('clientsFilterState');
  const clients = [...initial];
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.settings.defaults(), { pageSize });

  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.startsWith(API + '/list/paged?')) {
      const params = new URL(url, 'http://localhost').searchParams;
      const page = Number(params.get('page') ?? 1);
      const size = Number(params.get('pageSize') ?? pageSize);
      const items = clients.slice((page - 1) * size, page * size);
      return new Msg(true, '', {
        items,
        page,
        pageSize: size,
        total: clients.length,
        filtered: clients.length,
      });
    }
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', { pageSize });
    if (url === '/panel/api/inbounds/options') return new Msg(true, '', []);
    if (url.startsWith(API + '/get/'))
      return new Msg(true, '', { client: clients[0]!, inboundIds: [] });
    return new Msg(true, '', []);
  });

  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url.startsWith(API + '/del/')) {
      const email = decodeURIComponent(url.split('/').at(-1)!);
      const index = clients.findIndex((c) => c.email === email);
      if (index >= 0) clients.splice(index, 1);
      return new Msg(true, '', {});
    }
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', {});
    return new Msg(true, '', []);
  });

  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientsPage />
      </ConfigProvider>
    </MemoryRouter>,
    { queryClient },
  );
}

async function deleteRow(email: string) {
  const row = await screen.findByRole('row', { name: new RegExp(email) });
  fireEvent.click(within(row).getByRole('button', { name: /^delete$/i }));
  fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
  await waitFor(() => expect(screen.queryByText(email)).toBeNull());
}

describe('Clients page pagination after deletion', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.removeItem('clientsFilterState');
  });

  it('returns to page one when the deleted rows empty the final page', async () => {
    const initial = Array.from({ length: 7 }, (_, i) => ({
      id: i + 1,
      email: `user${i + 1}@example.test`,
      enable: true,
      totalGB: 0,
    }));

    renderPage(5, initial);

    expect(await screen.findByText('user1@example.test')).toBeVisible();

    const user = userEvent.setup();
    await user.click(document.querySelector('.ant-pagination-item-2 a, button')!);

    expect(await screen.findByText('user6@example.test')).toBeVisible();

    await deleteRow('user6@example.test');
    await deleteRow('user7@example.test');

    await waitFor(() => expect(screen.getByText('user1@example.test')).toBeVisible());
    expect(screen.getByText('user2@example.test')).toBeVisible();
    expect(screen.getByText('user5@example.test')).toBeVisible();
    expect(screen.queryByText('user6@example.test')).toBeNull();
    expect(screen.queryByText('user7@example.test')).toBeNull();
    expect(screen.queryByText('Nothing here yet')).toBeNull();
  });
});
