import { act, fireEvent, renderHook, screen, waitFor, within } from '@testing-library/react';
import type { ReactNode } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import { DBInbound } from '@/models/dbinbound';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { useInbounds } from '@/pages/inbounds/useInbounds';
import { HttpUtil, Msg } from '@/utils';

import { captureHandlers, live, push, settle } from './live-rerender-utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/hooks/useMediaQuery', () => ({ useMediaQuery: () => ({ isMobile: live.isMobile }) }));
vi.mock('@/hooks/useWebSocket', () => ({
  useWebSocket: (handlers: typeof live.handlers) => captureHandlers(handlers),
}));

const row = (id: number, enable = true) => ({
  id,
  remark: `edge-${id}`,
  port: 7000 + id,
  protocol: 'vless',
  tag: `in-${id}`,
  enable,
  up: 1,
  down: 1,
  total: 0,
  expiryTime: 0,
  settings: { clients: [{ email: `c${id}`, enable: true }] },
  streamSettings: { network: 'tcp', security: 'none' },
  clientStats: [],
});

const stats = (enable: boolean, up = 1) => ({ inbounds: [{ id: 1, up, down: 1, enable }] });

type Reply = { url: string; enable: string; ok: () => Promise<void>; fail: () => Promise<void> };
let replies: Reply[] = [];
let slimReads: Array<(rows: unknown[]) => Promise<void>> = [];

beforeEach(() => {
  live.handlers = {};
  replies = [];
  slimReads = [];
  localStorage.clear();
  vi.spyOn(HttpUtil, 'get').mockImplementation((url) => {
    if (!url.endsWith('/list/slim')) return Promise.resolve(new Msg(true, '', []));
    return new Promise((resolve) => {
      slimReads.push((rows) => settle(() => resolve(new Msg(true, '', rows))));
    });
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation((url, data) => {
    if (!url.includes('/setEnable/')) {
      return Promise.resolve(new Msg(true, '', url.endsWith('/onlines') ? [] : {}));
    }
    return new Promise((resolve, reject) => {
      replies.push({
        url,
        enable: String((data as FormData).get('enable')),
        ok: () => settle(() => resolve(new Msg(true, '', null))),
        fail: () => settle(() => reject(new Error('offline'))),
      });
    });
  });
});

afterEach(() => vi.restoreAllMocks());

function seededClient() {
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.inbounds.slim(), [row(1), row(2)]);
  return queryClient;
}

describe.each([
  ['desktop', false],
  ['mobile', true],
])('inbound switch on %s', (_layout, isMobile) => {
  async function openPage() {
    live.isMobile = isMobile;
    renderWithProviders(
      <MemoryRouter>
        <InboundsPage />
      </MemoryRouter>,
      { queryClient: seededClient() },
    );
    await screen.findByText('edge-1');
    await settle();
  }
  const card = () =>
    screen.getByText('edge-1').closest<HTMLElement>(isMobile ? '.inbound-card' : 'tr')!;
  const shown = () => within(card()).getByRole('switch').getAttribute('aria-checked');
  const toggle = () => settle(() => fireEvent.click(within(card()).getByRole('switch')));
  const select = () => settle(() => fireEvent.click(within(card()).getByRole('checkbox')));

  it('returns to the server value when the request fails after a re-render', async () => {
    await openPage();
    await toggle();
    await select();
    expect(shown()).toBe('false');

    await replies[0].fail();
    expect(shown()).toBe('true');

    await push('client_stats', stats(true, 9));
    expect(shown()).toBe('true');
  });

  it('keeps the new value after a success while the refetch is still running', async () => {
    await openPage();
    await toggle();
    await replies[0].ok();
    expect(shown()).toBe('false');

    await select();
    expect(shown()).toBe('false');
  });

  it('shows the new value while a slow request is still running', async () => {
    await openPage();
    await toggle();
    expect(shown()).toBe('false');

    await push('client_stats', stats(true, 9));
    expect(shown()).toBe('false');
    expect(replies).toMatchObject([{ url: '/panel/api/inbounds/setEnable/1', enable: 'false' }]);
  });
});

describe('setInboundEnable', () => {
  async function mount() {
    const queryClient = seededClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useInbounds(), { wrapper });
    await waitFor(() => expect(result.current.dbInbounds).toHaveLength(2));
    await settle();
    return {
      queryClient,
      result,
      enabled: () => result.current.dbInbounds[0].enable,
      toggle: (enable: boolean) =>
        settle(() => void result.current.setInboundEnable({ id: 1 }, enable)),
      stats: (enable: boolean, up?: number) =>
        act(() => result.current.applyClientStatsEvent(stats(enable, up))),
    };
  }

  it('replaces only the toggled row and recounts its clients', async () => {
    const { result, toggle } = await mount();
    const [before, neighbour] = result.current.dbInbounds;

    await toggle(false);

    const [after, sameNeighbour] = result.current.dbInbounds;
    expect(before.enable).toBe(true);
    expect(after).toBeInstanceOf(DBInbound);
    expect(after).toMatchObject({ enable: false, remark: 'edge-1' });
    expect(sameNeighbour).toBe(neighbour);
    expect(result.current.clientCount[1]).toMatchObject({ active: [], deactive: ['c1'] });
  });

  it('ignores an older response that arrives after a newer one', async () => {
    const { enabled, toggle } = await mount();
    await toggle(false);
    await toggle(true);

    await replies[1].ok();
    await replies[0].ok();

    expect(enabled()).toBe(true);
  });

  it('settles on the older toggle when only the newer one fails', async () => {
    const { enabled, toggle } = await mount();
    await toggle(false);
    await toggle(true);

    await replies[0].ok();
    expect(enabled()).toBe(true);
    await replies[1].fail();

    expect(enabled()).toBe(false);
  });

  it('keeps a value the server reported while the failed request was running', async () => {
    const { enabled, toggle, stats: tick } = await mount();
    await toggle(false);
    tick(false, 9);

    await replies[0].fail();

    expect(enabled()).toBe(false);
  });

  it('keeps the toggle over a refetch and takes the rest of the refetched row', async () => {
    const { queryClient, result, enabled, toggle } = await mount();
    await toggle(false);

    await settle(() =>
      queryClient.setQueryData(keys.inbounds.slim(), [{ ...row(1), remark: 'renamed' }, row(2)]),
    );
    expect(result.current.dbInbounds[0]).toMatchObject({ enable: false, remark: 'renamed' });

    await replies[0].fail();
    expect(result.current.dbInbounds[0]).toMatchObject({ enable: true, remark: 'renamed' });
    expect(enabled()).toBe(true);
  });

  it('follows a later server change after a success', async () => {
    const { enabled, toggle, stats: tick } = await mount();
    await toggle(false);
    await replies[0].ok();

    tick(true);

    expect(enabled()).toBe(true);
  });

  it('refetches the list after a success and takes what the server answers', async () => {
    const { result, toggle } = await mount();
    const before = slimReads.length;
    await toggle(false);
    await replies[0].ok();
    expect(slimReads).toHaveLength(before + 1);

    await slimReads[before]([{ ...row(1, false), remark: 'renamed' }, row(2)]);

    expect(result.current.dbInbounds[0]).toMatchObject({ enable: false, remark: 'renamed' });
  });

  it('does not refetch after a failure', async () => {
    const { toggle } = await mount();
    const before = slimReads.length;
    await toggle(false);
    await replies[0].fail();

    expect(slimReads).toHaveLength(before);
  });

  it('toggles a row in summary mode', async () => {
    const { settings: _settings, streamSettings: _stream, clientStats: _stats, ...rest } = row(1);
    const summary = {
      ...rest,
      listen: '',
      network: 'tcp',
      security: 'none',
      udpSupported: false,
      counts: { total: 1, active: 1, disabled: 0, depleted: 0, expiring: 0 },
      online: 0,
      onlineAttribution: 'inbound',
    };
    const queryClient = makeTestQueryClient();
    queryClient.setQueryData(keys.inbounds.summary(), [summary]);
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useInbounds(true), { wrapper });
    await settle();

    await settle(() => void result.current.setInboundEnable({ id: 1 }, false));
    expect(result.current.dbInbounds[0].enable).toBe(false);
    await replies[0].fail();
    expect(result.current.dbInbounds[0].enable).toBe(true);
  });
});
