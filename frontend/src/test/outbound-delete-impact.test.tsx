import { ConfigProvider } from 'antd';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import type { XraySettingsValue } from '@/hooks/useXraySetting';
import XrayPage from '@/pages/xray/XrayPage';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

const socks = (tag: string, extra: object = {}) => ({
  tag,
  protocol: 'socks',
  settings: { servers: [{ address: '127.0.0.1', port: 1080 }] },
  ...extra,
});
const through = (tag: string) => ({ streamSettings: { sockopt: { dialerProxy: tag } } });

const posts: Array<{ url: string; body: unknown }> = [];

function mockPanel(xraySetting: object, more: object = {}) {
  posts.length = 0;
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, body) => {
    posts.push({ url, body });
    if (url === '/panel/api/xray/') {
      return new Msg(true, '', JSON.stringify({ xraySetting, inboundTags: [], ...more }));
    }
    if (url === '/panel/api/xray/warp/data') {
      return new Msg(true, '', JSON.stringify({ device_id: 'd', access_token: 'a' }));
    }
    return new Msg(true, '', url === '/panel/api/setting/all' ? {} : '');
  });
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
}

function renderPage(masterRules: object[] = []) {
  const queryClient = makeTestQueryClient();
  queryClient.setQueryDefaults(keys.xray.masterRouting(), { staleTime: Infinity });
  queryClient.setQueryData(keys.xray.masterRouting(), [
    { masterGuid: 'master-1', rules: masterRules },
  ]);
  const router = createMemoryRouter([{ path: '/outbound', element: <XrayPage /> }], {
    initialEntries: ['/outbound'],
  });
  renderWithProviders(
    <ConfigProvider theme={{ token: { motion: false } }}>
      <RouterProvider router={router} />
    </ConfigProvider>,
    { queryClient },
  );
}

async function savedTemplate(): Promise<XraySettingsValue> {
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() => expect(posts.some(({ url }) => url === '/panel/api/xray/update')).toBe(true));
  const { body } = posts.find(({ url }) => url === '/panel/api/xray/update')!;
  return JSON.parse((body as { xraySetting: string }).xraySetting) as XraySettingsValue;
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('deleting an outbound others rely on', () => {
  it('says what changes and leaves alone what a subscription still serves', async () => {
    mockPanel(
      {
        outbounds: [socks('direct'), socks('hk'), socks('chained', through('hk'))],
        routing: {
          rules: [{ type: 'field', port: '443', balancerTag: 'pool' }],
          balancers: [{ tag: 'pool', selector: ['hk'] }],
        },
      },
      { subscriptionOutbounds: [socks('hk-sub')], subscriptionPrependCount: 0 },
    );
    renderPage([{ outboundTag: 'hk' }, { outboundTag: 'direct' }]);

    const row = (await screen.findByRole('switch', { name: 'Enabled hk' })).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: /more/i }));
    fireEvent.click(await screen.findByText('Delete'));
    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog)
        .getAllByRole('listitem')
        .map((li) => li.textContent),
    ).toEqual([
      'Rules from a master panel skipped: 1',
      'Outbound chained — kept (now connects directly)',
    ]);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));

    const saved = await savedTemplate();
    expect(saved.outbounds?.map((o) => o?.tag)).toEqual(['direct', 'chained']);
    expect(saved.routing?.balancers).toEqual([{ tag: 'pool', selector: ['hk'] }]);
  });

  // Balancer "eu" falls back to balancer "us" through its loopback, and Xray does not start on a
  // rule for a balancer that is gone.
  it('takes the fallback from a balancer whose backup goes with the outbound', async () => {
    const backup = { type: 'field', inboundTag: ['_bl_us'], balancerTag: 'us' };
    const loopback = { tag: '_bl_us', protocol: 'loopback', settings: { inboundTag: '_bl_us' } };
    mockPanel({
      outbounds: [socks('direct'), socks('eu-1'), socks('us-1'), loopback],
      routing: {
        rules: [backup, { type: 'field', network: 'tcp', balancerTag: 'eu' }],
        balancers: [
          { tag: 'eu', selector: ['eu-'], fallbackTag: '_bl_us' },
          { tag: 'us', selector: ['us-'] },
        ],
      },
    });
    renderPage();

    const row = (await screen.findByRole('switch', { name: 'Enabled us-1' })).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: /more/i }));
    fireEvent.click(await screen.findByText('Delete'));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Balancer eu — kept (no fallback any more)')).toBeTruthy();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));

    const saved = await savedTemplate();
    expect(saved.outbounds?.map((o) => o?.tag)).toEqual(['direct', 'eu-1']);
    expect(saved.routing?.rules).toEqual([{ type: 'field', network: 'tcp', balancerTag: 'eu' }]);
    expect(saved.routing?.balancers).toEqual([{ tag: 'eu', selector: ['eu-'], fallbackTag: '' }]);
  });

  it('repairs what routed through WARP when its account is deleted', async () => {
    mockPanel({
      outbounds: [socks('direct'), socks('warp'), socks('chained', through('warp'))],
      routing: {
        rules: [{ type: 'field', port: '443', outboundTag: 'warp' }],
        balancers: [{ tag: 'pool', selector: ['warp', 'direct'] }],
      },
    });
    renderPage();
    await screen.findByRole('switch', { name: 'Enabled warp' });
    fireEvent.click(screen.getAllByRole('button', { name: /more/i })[0]);
    fireEvent.click(await screen.findByText('WARP'));
    const remove = await screen.findByRole('button', { name: /Delete account/ });
    await waitFor(() => expect(remove.className).not.toContain('ant-btn-loading'));
    fireEvent.click(remove);

    const notice = await screen.findByText('Rule #1 — removed (no destination left)');
    expect(posts.some(({ url }) => url === '/panel/api/xray/warp/del')).toBe(false);
    const confirm = notice.closest<HTMLElement>('[role="dialog"]')!;
    fireEvent.click(within(confirm).getByRole('button', { name: 'Delete' }));

    await waitFor(() => expect(screen.queryByRole('switch', { name: 'Enabled warp' })).toBeNull());
    expect(posts.some(({ url }) => url === '/panel/api/xray/warp/del')).toBe(true);
    const saved = await savedTemplate();
    expect(saved.routing).toEqual({
      rules: [],
      balancers: [{ tag: 'pool', selector: ['direct'] }],
    });
    expect(JSON.stringify(saved.outbounds)).not.toContain('warp');
  });
});
