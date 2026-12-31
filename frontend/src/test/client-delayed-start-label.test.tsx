import { afterEach, expect, it, vi } from 'vitest';
import { fireEvent, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';

import '@/pages/clients/ClientInfoModal';
import ClientsPage from '@/pages/clients/ClientsPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const API = '/panel/api/clients';

function renderPage(expiryTime: number) {
  const row = { id: 1, email: 'delayed@example.test', enable: true, totalGB: 0, expiryTime };
  localStorage.removeItem('clientsFilterState');
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.startsWith(API + '/list/paged?')) {
      return new Msg(true, '', { items: [row], page: 1, pageSize: 25, total: 1, filtered: 1 });
    }
    if (url.startsWith(API + '/get/')) return new Msg(true, '', { client: row, inboundIds: [] });
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    return new Msg(true, '', []);
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', { pageSize: 25 });
    if (url === '/panel/api/setting/all') return new Msg(true, '', {});
    return new Msg(true, '', []);
  });
  renderWithProviders(
    <MemoryRouter initialEntries={['/panel/clients']}>
      <ClientsPage />
    </MemoryRouter>,
  );
}

afterEach(() => {
  vi.restoreAllMocks();
});

it.each([
  { period: '6 hours', expiryTime: -6 * 3_600_000, label: '0.25d' },
  { period: '36 hours', expiryTime: -36 * 3_600_000, label: '1.5d' },
  { period: '30 days', expiryTime: -30 * 86_400_000, label: '30d' },
  { period: '10 minutes', expiryTime: -600_000, label: '<0.01d' },
  { period: '1 millisecond', expiryTime: -1, label: '<0.01d' },
])(
  'shows a delayed start of $period as $label in the list and the info dialog',
  async ({ expiryTime, label }) => {
    renderPage(expiryTime);
    const row = await screen.findByRole('row', { name: /delayed@example\.test/ });
    const tag = within(row).getByText(label);

    fireEvent.mouseEnter(tag);
    // Isolated, or the "<" moves behind the number in Persian and Arabic.
    const full = `Start After First Use: \u2066${label}\u2069`;
    expect((await screen.findByRole('tooltip')).textContent).toBe(full);

    fireEvent.click(within(row).getByRole('button', { name: 'Client Information' }));
    expect(within(await screen.findByRole('dialog')).getByText(full)).toBeTruthy();
  },
);
