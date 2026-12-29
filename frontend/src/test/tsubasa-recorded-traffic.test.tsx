import '@testing-library/jest-dom/vitest';
import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router';
import { describe, expect, it, vi } from 'vitest';

import TsubasaRecordedTraffic from '@/components/utility/TsubasaRecordedTraffic';
import ClientsPage from '@/pages/clients/ClientsPage';
import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import InboundStatsModal from '@/pages/inbounds/list/InboundStatsModal';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { keys } from '@/api/queryKeys';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg, SizeFormatter } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const viewport = vi.hoisted(() => ({ mobile: false }));
vi.mock('@/hooks/useMediaQuery', () => ({
  useMediaQuery: () => ({ isMobile: viewport.mobile }),
}));

const traffic = { up: 1024, down: 2048 };
const recorded = `Recorded: ${SizeFormatter.sizeFormat(3072)}`;
const clients = [
  { id: 1, email: 'tsubasa@example.test', enable: true, inboundIds: [4], traffic, totalGB: 2048 },
  { id: 2, email: 'vless@example.test', enable: true, inboundIds: [5], traffic, totalGB: 4096 },
];
const inboundOptions = {
  4: { id: 4, tag: 'tsubasa-4', port: 15300, protocol: 'tsubasa', enable: true },
  5: { id: 5, tag: 'vless-5', port: 443, protocol: 'vless', enable: true },
};

describe('recorded Tsubasa traffic', () => {
  it('distinguishes zero recorded from absent counters and explains sampled wire bytes', async () => {
    renderWithProviders(
      <>
        <TsubasaRecordedTraffic up={0} down={0} />
        <TsubasaRecordedTraffic up={1024} />
        <TsubasaRecordedTraffic {...traffic} />
      </>,
    );
    const user = userEvent.setup();
    expect(
      screen.getByRole('button', { name: `Recorded: ${SizeFormatter.sizeFormat(0)}` }),
    ).toBeVisible();
    expect(screen.getByRole('button', { name: 'Recorded traffic unavailable' })).toBeVisible();
    await user.click(screen.getByRole('button', { name: recorded }));
    expect(await screen.findByText(/Sampled and possibly stale/)).toBeVisible();
    expect(
      screen.getByText(`↑ ${SizeFormatter.sizeFormat(1024)} / ↓ ${SizeFormatter.sizeFormat(2048)}`),
    ).toBeVisible();
    expect(screen.queryByRole('progressbar')).toBeNull();
  });

  it('shows sampled cap and recorded exhaustion even when the operator remains enabled', () => {
    renderWithProviders(
      <>
        <TsubasaRecordedTraffic up={1024} down={2048} cap={2048} />
        <TsubasaRecordedTraffic up={1024} cap={512} />
        <TsubasaRecordedTraffic up={0} down={0} cap={0} />
      </>,
    );
    expect(screen.getAllByText('Recorded cap reached')).toHaveLength(1);
    expect(screen.getByText(`Sampled cap: ${SizeFormatter.sizeFormat(2048)}`)).toBeVisible();
    expect(screen.queryByRole('progressbar')).toBeNull();
  });
  it('renders recorded inbound totals with directions and no speed or online indicators', () => {
    renderWithProviders(
      <InboundStatsModal
        open
        record={new DBInbound({ id: 4, protocol: 'tsubasa', ...traffic })}
        hasActiveNode={false}
        nodesById={new Map()}
        clientCount={{}}
        inboundSpeed={{ 4: { up: 100, down: 100 } }}
        trafficDiff={0}
        expireDiff={0}
        onClose={() => {}}
      />,
    );
    expect(screen.getByRole('button', { name: /^Recorded:/ })).toHaveTextContent(
      `↑ ${SizeFormatter.sizeFormat(1024)} / ↓ ${SizeFormatter.sizeFormat(2048)}`,
    );
    expect(screen.queryByText('Online')).toBeNull();
    expect(screen.queryByText('Speed')).toBeNull();
  });

  it('shows recorded totals and managed guidance in client info, with no IP or HWID log', async () => {
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <ClientInfoModal
          open
          client={clients[0]}
          inboundsById={inboundOptions}
          isOnline
          onOpenChange={() => {}}
        />
      </ConfigProvider>,
    );
    expect(screen.getByRole('button', { name: /^Recorded:/ })).toHaveTextContent(
      `↑ ${SizeFormatter.sizeFormat(1024)} / ↓ ${SizeFormatter.sizeFormat(2048)}`,
    );
    await waitFor(() =>
      expect(screen.getByText('Manage this client in the Tsubasa inbound.')).toBeVisible(),
    );
    expect(screen.queryByRole('button', { name: /IP Log/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /HWID Log/i })).toBeNull();
    expect(screen.queryByText('Online')).toBeNull();
    const get = vi
      .mocked(HttpUtil.get)
      .mockClear()
      .mockImplementation(
        async (url) =>
          new Msg(
            true,
            '',
            url.includes('/usageHistory/')
              ? {
                  lifetimeUp: 4096,
                  lifetimeDown: 8192,
                  currentUp: 1024,
                  currentDown: 2048,
                  windows: [
                    { id: 1, at: 1_800_000_000_000, up: 3072, down: 6144, reason: 'reset' },
                  ],
                  nodes: [],
                  changes: [],
                }
              : null,
          ),
      );
    await userEvent.click(screen.getByRole('button', { name: 'Recorded usage history' }));
    expect(await screen.findByText('Recorded lifetime traffic')).toBeVisible();
    expect(screen.getByText('Archived recorded windows')).toBeVisible();
    expect(screen.queryByText('Usage by node')).toBeNull();
    expect(get).toHaveBeenCalledWith(
      '/panel/api/clients/usageHistory/tsubasa%40example.test',
      undefined,
      expect.anything(),
    );
  });

  it.each([false, true])(
    'shows recorded Tsubasa totals, targeted reset and ordinary traffic (mobile: %s)',
    async (mobile) => {
      viewport.mobile = mobile;
      localStorage.removeItem('clientsFilterState');
      vi.mocked(HttpUtil.get).mockImplementation(async (url) => {
        if (url.includes('/clients/list/paged'))
          return new Msg(true, '', {
            items: clients,
            total: 2,
            filtered: 2,
            page: 1,
            pageSize: 25,
          });
        if (url.includes('/inbounds/options'))
          return new Msg(true, '', Object.values(inboundOptions));
        if (url.includes('/setting/all')) return new Msg(true, '', {});
        return new Msg(true, '', []);
      });
      const post = vi
        .mocked(HttpUtil.post)
        .mockClear()
        .mockImplementation(
          async (url) =>
            new Msg(true, '', url.includes('/setting/defaultSettings') ? { pageSize: 25 } : []),
        );
      renderWithProviders(
        <MemoryRouter initialEntries={['/panel/clients']}>
          <ConfigProvider theme={{ token: { motion: false } }}>
            <ClientsPage />
          </ConfigProvider>
        </MemoryRouter>,
      );
      expect(await screen.findByRole('button', { name: recorded })).toBeVisible();
      const ordinaryTraffic = screen.getAllByRole('progressbar');
      expect(ordinaryTraffic).toHaveLength(1);
      if (!mobile) {
        const managed = screen.getByRole('row', { name: /tsubasa@example.test/ });
        const ordinary = screen.getByRole('row', { name: /vless@example.test/ });
        expect(within(managed).queryByRole('button', { name: /^Reset Traffic$/i })).toBeNull();
        expect(within(ordinary).getByRole('button', { name: /Reset Traffic/i })).toBeVisible();
        await userEvent.click(
          within(managed).getByRole('button', { name: 'Reset recorded client traffic' }),
        );
      } else {
        const managed = screen.getByText('tsubasa@example.test').closest('.client-card')!;
        await userEvent.click(
          within(managed as HTMLElement).getByRole('button', { name: /^more$/i }),
        );
        await userEvent.click(
          await screen.findByRole('menuitem', { name: 'Reset recorded client traffic' }),
        );
      }
      await waitFor(() =>
        expect(screen.getByText(/Archive and reset only this client/)).toBeVisible(),
      );
      expect(post.mock.calls.some(([url]) => url.includes('/resetTraffic/'))).toBe(false);
      await userEvent.click(screen.getByRole('button', { name: /^Reset$/i }));
      await waitFor(() =>
        expect(
          post.mock.calls.some(
            ([url]) => url === '/panel/api/clients/resetTraffic/tsubasa%40example.test',
          ),
        ).toBe(true),
      );
      expect(post.mock.calls.some(([url]) => url.includes('/resetAllTraffics'))).toBe(false);
    },
  );
  it('confirms and resets only the chosen inbound window via its existing endpoint', async () => {
    viewport.mobile = false;
    const summary = {
      id: 4,
      protocol: 'tsubasa',
      remark: 'Tsubasa local',
      tag: 'in-15300-udp',
      port: 15300,
      enable: false,
      listen: '',
      subSortIndex: 1,
      trafficReset: 'never',
      trafficResetDay: 1,
      lastTrafficResetTime: 0,
      excludeFromSub: false,
      shareAddrStrategy: 'node',
      shareAddr: '',
      network: 'udp',
      security: 'none',
      udpSupported: true,
      nodeId: null,
      originNodeGuid: '',
      up: 1024,
      down: 2048,
      total: 4096,
      expiryTime: 0,
      counts: { total: 0, active: 0, disabled: 0, depleted: 0, expiring: 0 },
      online: null,
      onlineAttribution: 'unsupported',
    };
    const queryClient = makeTestQueryClient();
    queryClient.setDefaultOptions({ queries: { retry: false, staleTime: Infinity } });
    queryClient.setQueryData(keys.settings.defaults(), {});
    queryClient.setQueryData(keys.hosts.list(), []);
    queryClient.setQueryData(keys.nodes.list(), []);
    queryClient.setQueryData(keys.clients.onlines(), []);
    queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
    queryClient.setQueryData(keys.clients.activeInbounds(), {});
    queryClient.setQueryData(keys.clients.lastOnline(), {});
    vi.mocked(HttpUtil.get).mockImplementation(
      async (url) => new Msg(true, '', url === '/panel/api/inbounds/summary' ? [summary] : []),
    );
    const post = vi
      .mocked(HttpUtil.post)
      .mockClear()
      .mockResolvedValue(new Msg(true, '', {}));
    renderWithProviders(
      <MemoryRouter>
        <ConfigProvider theme={{ token: { motion: false } }}>
          <InboundsPage summaryMode />
        </ConfigProvider>
      </MemoryRouter>,
      { queryClient },
    );
    const row = await screen.findByRole('row', { name: /Tsubasa local/ });
    expect(within(row).getByRole('switch', { name: /enable/i })).not.toBeChecked();
    await userEvent.click(within(row).getByRole('button', { name: /^more$/i }));
    await userEvent.click(
      await screen.findByRole('menuitem', { name: 'Reset recorded inbound traffic' }),
    );
    expect(
      await screen.findByText(/Reset only this local inbound counter window/),
    ).toBeInTheDocument();
    expect(post.mock.calls.some(([url]) => url.includes('/resetTraffic'))).toBe(false);
    await userEvent.click(screen.getByRole('button', { name: /^Reset$/i }));
    await waitFor(() =>
      expect(post.mock.calls.some(([url]) => url === '/panel/api/inbounds/4/resetTraffic')).toBe(
        true,
      ),
    );
    expect(post.mock.calls.some(([url]) => url.includes('/resetAllTraffics'))).toBe(false);
  });
});
