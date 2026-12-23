import { act, fireEvent, renderHook, screen, waitFor, within } from '@testing-library/react';
import type { ReactNode } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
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
vi.mock('antd', async (importOriginal) => {
  const { countRenders } = await import('./live-rerender-utils');
  return countRenders(await importOriginal<typeof import('antd')>(), ['Table', 'Switch']);
});

const DAY_MS = 86_400_000;

function inbound(id: number, extra: object = {}) {
  return {
    id,
    remark: `edge-${id}`,
    port: 7000 + id,
    protocol: 'vless',
    tag: `in-${id}`,
    enable: true,
    up: 1,
    down: 1,
    total: 0,
    expiryTime: 0,
    listen: '',
    settings: { clients: [{ email: `c${id}`, enable: true }] },
    streamSettings: { network: 'tcp', security: 'none' },
    clientStats: [],
    ...extra,
  };
}

function seededClient(rows: object[]) {
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.inbounds.slim(), rows);
  return queryClient;
}

beforeEach(() => {
  live.handlers = {};
  live.isMobile = false;
  localStorage.clear();
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  vi.spyOn(HttpUtil, 'post').mockImplementation(
    async (url) => new Msg(true, '', url.endsWith('/onlines') ? [] : {}),
  );
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

async function renderPage(rows: object[] = [inbound(1), inbound(2), inbound(3)]) {
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage />
    </MemoryRouter>,
    { queryClient: seededClient(rows) },
  );
  await screen.findByText('edge-3');
  // The speed cache outlives a page, so start each test from an idle tick.
  await push('traffic', { traffics: [], nodeTraffics: [] });
  await settle();
  live.renders = {};
}

function delta(id: number, upKB: number, downKB = 0) {
  return { Tag: `in-${id}`, IsInbound: true, Up: upKB * 5 * 1024, Down: downKB * 5 * 1024 };
}

function rowText(id: number) {
  return screen.getByText(`edge-${id}`).closest('tr')?.textContent;
}

function bodyIds() {
  return screen
    .getAllByRole('row')
    .slice(1)
    .map((row) => row.getAttribute('data-row-key'));
}

describe('inbounds page live speed', () => {
  it('updates the speed column without re-rendering the table', async () => {
    await renderPage();

    await push('traffic', { traffics: [delta(1, 1, 2)], lastOnlineMap: { c1: 5 } });
    expect(rowText(1)).toMatch(/↑ 1\.00 KB\/s \/ ↓ 2\.00 KB\/s/);
    expect(rowText(2)).not.toContain('↑');

    await push('traffic', { traffics: [delta(1, 3, 2)], lastOnlineMap: { c1: 6 } });
    expect(rowText(1)).toMatch(/↑ 3\.00 KB\/s \/ ↓ 2\.00 KB\/s/);

    await push('traffic', { traffics: [] });
    expect(rowText(1)).not.toContain('↑');

    expect(live.renders).toEqual({});
  });

  it('keeps reordering the table while it is sorted by speed, with the selection intact', async () => {
    await renderPage();
    fireEvent.click(within(screen.getAllByRole('row')[2]).getByRole('checkbox'));
    fireEvent.click(screen.getByRole('columnheader', { name: 'Speed' }));
    fireEvent.click(screen.getByRole('columnheader', { name: 'Speed' }));

    await push('traffic', { traffics: [delta(1, 1), delta(2, 2), delta(3, 9)] });
    expect(bodyIds()).toEqual(['3', '2', '1']);

    await push('traffic', { traffics: [delta(1, 8), delta(2, 2), delta(3, 1)] });
    expect(bodyIds()).toEqual(['1', '2', '3']);
    expect(rowText(1)).toContain('↑ 8.00 KB/s');
    expect(screen.getByText('edge-2').closest('tr')?.className).toContain('selected');
  });

  it('updates the open mobile stats without re-rendering the cards', async () => {
    live.isMobile = true;
    await renderPage();
    fireEvent.click(screen.getAllByRole('button', { name: 'Inbound Information' })[0]);
    const dialog = await screen.findByRole('dialog');
    live.renders = {};

    await push('traffic', { traffics: [delta(1, 1), delta(2, 7)] });
    expect(dialog.textContent).toContain('↑ 1.00 KB/s');

    await push('traffic', { traffics: [delta(1, 4), delta(2, 7)] });
    expect(dialog.textContent).toContain('↑ 4.00 KB/s');

    await push('traffic', { traffics: [] });
    expect(dialog.textContent).not.toContain('KB/s');

    expect(live.renders).toEqual({});
  });

  it('re-renders only the mobile card whose inbound totals moved', async () => {
    live.isMobile = true;
    await renderPage();

    await push('client_stats', {
      inbounds: [1, 2, 3].map((id) => ({ id, up: id === 2 ? 900 : 1, down: 1, enable: true })),
    });

    expect(live.renders).toEqual({ Switch: 1 });
  });

  it('ages the expiry tag while no traffic arrives', async () => {
    const rows = [inbound(1, { expiryTime: Date.now() + DAY_MS + 30_000 }), inbound(3)];
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
    vi.mocked(HttpUtil.post).mockImplementation(
      async (url) => new Msg(true, '', url.endsWith('/defaultSettings') ? { expireDiff: 1 } : {}),
    );
    await renderPage(rows);
    const tag = () => screen.getByText('tomorrow').closest('.ant-tag')?.className;
    expect(tag()).toContain('green');

    act(() => vi.advanceTimersByTime(60_000));

    expect(tag()).toContain('orange');
  });
});

describe('inbound stats dialog', () => {
  it('colours the expiry by the time it was opened, not the time the page was', async () => {
    live.isMobile = true;
    const rows = [inbound(1, { expiryTime: Date.now() + DAY_MS + 30_000 }), inbound(3)];
    vi.mocked(HttpUtil.post).mockImplementation(
      async (url) => new Msg(true, '', url.endsWith('/defaultSettings') ? { expireDiff: 1 } : {}),
    );
    await renderPage(rows);
    const opened = Date.now() + 40_000;
    vi.spyOn(Date, 'now').mockReturnValue(opened);

    fireEvent.click(screen.getAllByRole('button', { name: 'Inbound Information' })[0]);

    const tag = (await screen.findByText('tomorrow')).closest('.ant-tag');
    expect(tag?.className).toContain('orange');
  });
});

describe('inbound live state identity', () => {
  function mountHook() {
    const queryClient = seededClient([inbound(1), inbound(2, { nodeId: 4 })]);
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    return renderHook(() => useInbounds(), { wrapper });
  }

  it('keeps the previous live state when a tick repeats it', async () => {
    const { result } = mountHook();
    await waitFor(() => expect(result.current.dbInbounds).toHaveLength(2));
    await settle();
    const tick = () =>
      act(() =>
        result.current.applyTrafficEvent({
          traffics: [delta(1, 1)],
          nodeTraffics: [delta(2, 2)],
          onlineClients: ['c1'],
          lastOnlineMap: { c1: 5 },
        }),
      );
    tick();
    const before = result.current;
    expect(before.inboundSpeed).toEqual({ 1: { up: 1024, down: 0 }, 2: { up: 2048, down: 0 } });

    tick();

    expect(result.current.inboundSpeed).toBe(before.inboundSpeed);
    expect(result.current.onlineClients).toBe(before.onlineClients);
    expect(result.current.lastOnlineMap).toBe(before.lastOnlineMap);
  });

  it('keeps the cached speed fresh across a remount while ticks repeat the same value', async () => {
    const start = Date.now();
    const clock = vi.spyOn(Date, 'now').mockReturnValue(start);
    const first = mountHook();
    await waitFor(() => expect(first.result.current.dbInbounds).toHaveLength(2));
    act(() => first.result.current.applyTrafficEvent({ traffics: [delta(1, 1)] }));
    clock.mockReturnValue(start + 12_000);
    act(() => first.result.current.applyTrafficEvent({ traffics: [delta(1, 1)] }));
    first.unmount();

    clock.mockReturnValue(start + 20_000);
    expect(mountHook().result.current.inboundSpeed[1]).toEqual({ up: 1024, down: 0 });
  });
});
