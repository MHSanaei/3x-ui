import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import XrayPage from '@/pages/xray/XrayPage';
import { HttpUtil, Msg } from '@/utils';

import { live, settle } from './live-rerender-utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/hooks/useMediaQuery', () => ({ useMediaQuery: () => ({ isMobile: live.isMobile }) }));
vi.mock('antd', async (importOriginal) => {
  const { countRenders } = await import('./live-rerender-utils');
  return countRenders(await importOriginal<typeof import('antd')>(), ['Table', 'Dropdown', 'Tag']);
});

const outbound = (tag: string) => ({
  tag,
  protocol: 'vless',
  settings: { address: `${tag}.test`, port: 443 },
  streamSettings: { network: 'tcp', security: 'tls' },
});
const template = ['out-1', 'out-2'].map(outbound);
const subscription = ['sub-1', 'sub-2'].map(outbound);
const config = {
  xraySetting: {
    outbounds: template,
    routing: { rules: [{ type: 'field', outboundTag: 'out-1', domain: ['example.test'] }] },
  },
  inboundTags: [],
  clientReverseTags: [],
  outboundTestUrl: 'https://example.test',
  subscriptionOutbounds: subscription,
  subscriptionOutboundTags: subscription.map((o) => o.tag),
};
const KB = 1024;
const traffic = (moved: Record<string, number>) =>
  [...template, ...subscription].map(({ tag }) => ({ tag, up: moved[tag] ?? KB, down: KB }));

async function openPage(path: string) {
  const queryClient = makeTestQueryClient();
  const router = createMemoryRouter([{ path: '*', element: <XrayPage /> }], {
    initialEntries: [path],
  });
  renderWithProviders(<RouterProvider router={router} />, { queryClient });
  const push = (rows: ReturnType<typeof traffic>) =>
    settle(() => queryClient.setQueryData(keys.xray.outboundsTraffic(), rows));
  return push;
}

const uploads = () =>
  Array.from(document.querySelectorAll('.traffic-up'), (cell) => cell.textContent);

describe('Xray page on an outbound traffic push', () => {
  beforeEach(() => {
    live.renders = {};
    vi.spyOn(HttpUtil, 'get').mockImplementation(async () => new Msg(true, '', traffic({})));
    vi.spyOn(HttpUtil, 'post').mockImplementation(
      async (url) => new Msg(true, '', url === '/panel/api/xray/' ? JSON.stringify(config) : {}),
    );
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it.each([
    ['desktop', false],
    ['mobile', true],
  ])('%s: updates only the traffic of the moved outbounds', async (_layout, isMobile) => {
    live.isMobile = isMobile;
    const push = await openPage('/outbound');
    await waitFor(() =>
      expect(uploads()).toEqual(['↑ 1.00 KB', '↑ 1.00 KB', '↑ 1.00 KB', '↑ 1.00 KB']),
    );
    await settle();

    live.renders = {};
    await push(traffic({ 'out-1': 5 * KB, 'sub-2': 7 * KB }));

    expect(uploads()).toEqual(['↑ 5.00 KB', '↑ 1.00 KB', '↑ 1.00 KB', '↑ 7.00 KB']);
    expect(live.renders).toEqual({});
  });

  it.each([
    ['desktop', false],
    ['mobile', true],
  ])('%s: leaves the routing rules alone', async (_layout, isMobile) => {
    live.isMobile = isMobile;
    const push = await openPage('/routing');
    await waitFor(() =>
      fireEvent.click(document.querySelector('[data-node-key="rules"]') as HTMLElement),
    );
    await screen.findByText(/example\.test/);
    await settle();

    live.renders = {};
    await push(traffic({ 'out-1': 5 * KB }));

    expect(live.renders).toEqual({});
  });

  it.each([
    ['nothing was cached', false],
    ['a push on another page had cached it', true],
  ])('keeps the traffic while another section stays open: %s', async (_case, pushedBefore) => {
    live.isMobile = false;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    const queryClient = makeTestQueryClient();
    if (pushedBefore) queryClient.setQueryData(keys.xray.outboundsTraffic(), traffic({}));
    const router = createMemoryRouter([{ path: '*', element: <XrayPage /> }], {
      initialEntries: ['/routing'],
    });
    renderWithProviders(<RouterProvider router={router} />, { queryClient });
    await act(() => vi.advanceTimersByTimeAsync(10));
    const cached = () => queryClient.getQueryData(keys.xray.outboundsTraffic());
    expect(cached()).toHaveLength(4);

    await act(() => vi.advanceTimersByTimeAsync(10 * 60_000));

    expect(cached()).toHaveLength(4);
  });

  it('counts an outbound without a traffic row as zero', async () => {
    live.isMobile = false;
    const push = await openPage('/outbound');
    await waitFor(() => expect(uploads()).toContain('↑ 1.00 KB'));

    await push(traffic({}).slice(1));

    expect(uploads()).toEqual(['↑ 0 B', '↑ 1.00 KB', '↑ 1.00 KB', '↑ 1.00 KB']);
  });
});
