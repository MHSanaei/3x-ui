import { screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import ClientsPage from '@/pages/clients/ClientsPage';
import { HttpUtil, Msg } from '@/utils';

import { captureHandlers, live, push, settle } from './live-rerender-utils';
import { renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/hooks/useMediaQuery', () => ({ useMediaQuery: () => ({ isMobile: live.isMobile }) }));
vi.mock('@/hooks/useWebSocket', () => ({
  useWebSocket: (handlers: typeof live.handlers) => captureHandlers(handlers),
}));
vi.mock('antd', async (importOriginal) => {
  const { countRenders } = await import('./live-rerender-utils');
  return countRenders(await importOriginal<typeof import('antd')>(), ['Table', 'Switch']);
});

const clients = [1, 2, 3].map((id) => ({
  id,
  email: `user-${id}`,
  enable: true,
  totalGB: 0,
  inboundIds: [],
  traffic: { up: 1, down: 1, enable: true, total: 0, expiryTime: 0 },
}));

beforeEach(() => {
  live.handlers = {};
  localStorage.clear();
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
    url.includes('/list/paged?')
      ? new Msg(true, '', {
          items: clients,
          page: 1,
          pageSize: 25,
          total: 3,
          filtered: 3,
          groups: [],
        })
      : new Msg(true, '', []),
  );
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) =>
    url.endsWith('/defaultSettings')
      ? new Msg(true, '', { pageSize: 25 })
      : new Msg(
          true,
          '',
          clients.map((client) => client.email),
        ),
  );
});

afterEach(() => {
  vi.restoreAllMocks();
});

async function renderPage(isMobile: boolean) {
  live.isMobile = isMobile;
  renderWithProviders(
    <MemoryRouter>
      <ClientsPage />
    </MemoryRouter>,
  );
  await screen.findByText('user-3');
  await settle();
  live.renders = {};
}

function pushTraffic(clientTraffics: { email: string; up: number; down: number }[]) {
  return push('traffic', { onlineClients: clients.map((client) => client.email), clientTraffics });
}

function rowText(email: string) {
  return screen.getByText(email).closest('tr, .client-card')?.textContent;
}

describe('clients page live speed', () => {
  it.each([
    ['desktop table', false],
    ['mobile cards', true],
  ])('updates the speed on screen without re-rendering the %s', async (_name, isMobile) => {
    await renderPage(isMobile);

    await pushTraffic([{ email: 'user-1', up: 5 * 1024, down: 10 * 1024 }]);
    expect(rowText('user-1')).toMatch(/↑ 1\.00 KB\/s.*↓ 2\.00 KB\/s/);
    expect(rowText('user-2')).not.toContain('↑');

    await pushTraffic([{ email: 'user-1', up: 15 * 1024, down: 10 * 1024 }]);
    expect(rowText('user-1')).toMatch(/↑ 3\.00 KB\/s.*↓ 2\.00 KB\/s/);

    await pushTraffic([]);
    expect(rowText('user-1')).not.toContain('↑');

    expect(live.renders).toEqual({});
  });

  it('re-renders only the mobile card whose traffic totals moved', async () => {
    await renderPage(true);

    await push('client_stats', {
      clients: clients.map((client) => ({
        ...client.traffic,
        email: client.email,
        up: client.id === 2 ? 5 * 1024 : 1,
      })),
    });

    expect(rowText('user-2')).toContain('5.00 KB');
    expect(live.renders).toEqual({ Switch: 1 });
  });
});
