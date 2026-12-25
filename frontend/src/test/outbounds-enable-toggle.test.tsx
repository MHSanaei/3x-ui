import { useEffect } from 'react';
import { ConfigProvider } from 'antd';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import type { ExternalOutbounds } from '@/lib/xray/outbound-availability';
import { useXraySetting, type SetTemplate, type XraySettingsValue } from '@/hooks/useXraySetting';
import XrayPage from '@/pages/xray/XrayPage';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import RoutingBasic from '@/pages/xray/routing/RoutingBasic';
import RoutingTab from '@/pages/xray/routing/RoutingTab';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

const socks = (tag: string, extra: object = {}) => ({
  tag,
  protocol: 'socks',
  settings: { servers: [{ address: '127.0.0.1', port: 1080 }] },
  ...extra,
});
const through = (tag: string) => ({ streamSettings: { sockopt: { dialerProxy: tag } } });

const panel = {} as {
  template: XraySettingsValue | null;
  setTemplate: SetTemplate;
  save: () => Promise<void>;
  reload: () => Promise<void>;
  dirty: boolean;
};
const probes: Array<{ tested: string[]; all: string[] }> = [];

function mockPanel(xraySetting: object, more: object = {}) {
  probes.length = 0;
  const tags = (json: string) => (JSON.parse(json) as Array<{ tag: string }>).map((o) => o.tag);
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, data) => {
    if (url === '/panel/api/xray/') {
      return new Msg(true, '', JSON.stringify({ xraySetting, inboundTags: [], ...more }));
    }
    if (url === '/panel/api/xray/testOutbounds') {
      const body = data as { outbounds: string; allOutbounds: string };
      probes.push({ tested: tags(body.outbounds), all: tags(body.allOutbounds) });
      return new Msg(
        true,
        '',
        tags(body.outbounds).map(() => ({ success: true, delay: 5, mode: 'tcp' })),
      );
    }
    return new Msg(true, '');
  });
}

function Panel({ isMobile = false, tab = 'outbounds' }: { isMobile?: boolean; tab?: string }) {
  const xs = useXraySetting();
  useEffect(() => {
    panel.template = xs.templateSettings;
    panel.setTemplate = xs.setTemplateSettings;
    panel.save = xs.saveAll;
    panel.reload = xs.fetchAll;
    panel.dirty = !xs.saveDisabled;
  });
  if (!xs.templateSettings) return null;
  if (tab === 'routing') {
    return (
      <RoutingTab
        templateSettings={xs.templateSettings}
        setTemplateSettings={xs.setTemplateSettings}
        inboundTags={[]}
        clientReverseTags={[]}
        isMobile={isMobile}
      />
    );
  }
  return (
    <OutboundsTab
      templateSettings={xs.templateSettings}
      setTemplateSettings={xs.setTemplateSettings}
      outboundsTraffic={[]}
      outboundTestStates={xs.outboundTestStates}
      testingAll={xs.testingAll}
      inboundTags={[]}
      externalOutbounds={xs.externalOutbounds}
      subscriptionOutbounds={xs.subscriptionOutbounds}
      subscriptionOutboundItems={xs.subscriptionOutboundItems}
      subscriptionUnlistedItems={xs.subscriptionUnlistedItems}
      pendingSubscriptionSwitches={xs.pendingSubscriptionSwitches}
      onToggleSubscriptionOutbound={xs.setSubscriptionOutboundEnabled}
      subscriptionOutboundTags={xs.subscriptionOutboundTags}
      isMobile={isMobile}
      onResetTraffic={vi.fn()}
      onTest={xs.testOutbound}
      onTestAll={xs.testAllOutbounds}
      onShowWarp={vi.fn()}
      onShowNord={vi.fn()}
      onShowPia={vi.fn()}
    />
  );
}

const toggle = (tag: string) => screen.findByRole('switch', { name: `Enabled ${tag}` });
const enabledOf = (tag: string) => panel.template?.outbounds?.find((o) => o.tag === tag)?.enabled;
const container = async (tag: string) =>
  (await toggle(tag)).closest<HTMLElement>('tr, .outbound-card')!;

afterEach(() => {
  vi.restoreAllMocks();
});

describe('outbound enable switch', () => {
  it.each([false, true])(
    'switches the outbound of its own row past a hidden loopback (mobile: %s)',
    async (isMobile) => {
      mockPanel({
        outbounds: [socks('a'), { tag: '_bl_pool', protocol: 'loopback' }, socks('b'), socks('c')],
      });
      renderWithProviders(<Panel isMobile={isMobile} />);

      fireEvent.click(await toggle('b'));
      await waitFor(() => expect(enabledOf('b')).toBe(false));
      expect(panel.template?.outbounds?.map((o) => o.enabled)).toEqual([
        undefined,
        undefined,
        false,
        undefined,
      ]);
      expect(within(await container('b')).getByText('Disabled')).toBeTruthy();

      fireEvent.click(await toggle('b'));
      await waitFor(() => expect(panel.template?.outbounds?.[2]).toEqual(socks('b')));
    },
  );

  it('asks before cutting off what depends on it, and leaves those entries stored', async () => {
    const routing = {
      rules: [{ type: 'field', ruleTag: 'streaming', balancerTag: 'pool' }],
      balancers: [{ tag: 'pool', selector: ['b'] }],
    };
    mockPanel({ outbounds: [socks('a'), socks('b'), socks('c', through('b'))], routing });
    renderWithProviders(<Panel />);

    fireEvent.click(await toggle('b'));
    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog)
        .getAllByRole('listitem')
        .map((li) => li.textContent),
    ).toEqual([
      'Rule streaming is skipped',
      'Balancer pool is out of use (no targets left)',
      'Outbound c is out of use (it connects through this one)',
    ]);
    expect(enabledOf('b')).toBeUndefined();

    fireEvent.click(within(dialog).getByRole('button', { name: 'Disable' }));
    await waitFor(() => expect(enabledOf('b')).toBe(false));
    expect(panel.template?.routing).toEqual(routing);
    expect(panel.template?.outbounds?.[2]).toEqual(socks('c', through('b')));

    const chained = await container('c');
    expect(within(chained).getByText('Unavailable')).toBeTruthy();
    expect(within(chained).getByRole('button', { name: 'Check' })).toHaveProperty('disabled', true);
  });

  it('asks before the default becomes an untagged outbound, and cancelling keeps the draft', async () => {
    mockPanel({ outbounds: [socks('a'), { protocol: 'freedom' }] });
    renderWithProviders(<Panel />);

    fireEvent.click(await toggle('a'));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByRole('listitem').textContent).toBe(
      'The default outbound becomes an untagged freedom outbound',
    );
    const draft = panel.template;
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(dialog.className).toMatch(/leave/));
    expect(panel.template).toBe(draft);
  });

  it('keeps the last enabled outbound on', async () => {
    mockPanel({ outbounds: [socks('a'), socks('b', { enabled: false })] });
    renderWithProviders(<Panel />);

    fireEvent.click(await toggle('a'));
    expect(await screen.findByText('At least one outbound must stay enabled.')).toBeTruthy();
    expect(enabledOf('a')).toBeUndefined();
  });

  it('stays off through an edit of the outbound', async () => {
    mockPanel({ outbounds: [socks('a'), socks('b', { enabled: false })] });
    renderWithProviders(<Panel />);

    fireEvent.click(within(await container('b')).getByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByDisplayValue('b'), { target: { value: 'renamed' } });
    fireEvent.click(dialog.querySelector('.ant-modal-footer .ant-btn-primary')!);

    await waitFor(() => expect(panel.template?.outbounds?.[1]?.tag).toBe('renamed'));
    expect(enabledOf('renamed')).toBe(false);
  });

  it('leaves disabled outbounds and chains through them out of Test all', async () => {
    mockPanel({
      outbounds: [socks('a'), socks('b', { enabled: false }), socks('c', through('b'))],
    });
    renderWithProviders(<Panel />);
    await toggle('a');

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: /Test all/ }));
    });
    await waitFor(() => expect(probes).toHaveLength(1));
    expect(probes).toEqual([{ tested: ['a'], all: ['a'] }]);
  });

  it('neither tests a subscription outbound chained through a disabled one nor offers to', async () => {
    const subscriptionOutbounds = [socks('sub-1', through('b')), socks('sub-2')];
    mockPanel(
      { outbounds: [socks('a'), socks('b', { enabled: false })] },
      { subscriptionOutbounds, subscriptionOutboundTags: ['sub-1', 'sub-2'] },
    );
    renderWithProviders(<Panel />);
    await toggle('a');

    const row = (tag: string) => screen.getByText(tag).closest<HTMLElement>('tr')!;
    expect(within(row('sub-1')).getByText('Unavailable')).toBeTruthy();
    expect(within(row('sub-1')).getByRole('button', { name: 'Check' })).toHaveProperty(
      'disabled',
      true,
    );
    expect(within(row('sub-2')).getByRole('button', { name: 'Check' })).toHaveProperty(
      'disabled',
      false,
    );
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: /Test all/ }));
    });
    await waitFor(() => expect(probes.flatMap((probe) => probe.tested)).toEqual(['a', 'sub-2']));
  });
});

describe('switch of an imported outbound', () => {
  const item = (key?: string, issue?: string) => ({ subscriptionId: 7, key, issue });
  const imported = (outbounds: object[], items: object[], more: object = {}) => ({
    subscriptionOutbounds: outbounds,
    subscriptionOutboundItems: items,
    subscriptionOutboundTags: outbounds.map((o) => (o as { tag: string }).tag),
    ...more,
  });
  const checked = async (tag: string) => (await toggle(tag)).getAttribute('aria-checked');
  const saved = () =>
    vi
      .mocked(HttpUtil.post)
      .mock.calls.filter(([url]) => url === '/panel/api/xray/update')
      .map(([, data]) => (data as { subscriptionSwitches?: string }).subscriptionSwitches);

  it.each([false, true])(
    'saves the switch of its own row and leaves the template alone (mobile: %s)',
    async (isMobile) => {
      const template = { outbounds: [socks('a')] };
      const items = [item('k1'), item('k2')];
      mockPanel(template, imported([socks('sub-1'), socks('sub-2')], items));
      renderWithProviders(<Panel isMobile={isMobile} />);

      fireEvent.click(await toggle('sub-2'));
      await waitFor(() => expect(panel.dirty).toBe(true));
      expect(await checked('sub-2')).toBe('false');
      expect(within(await container('sub-2')).getByText('Disabled')).toBeTruthy();
      expect(within(await container('sub-1')).queryByText('Disabled')).toBeNull();
      expect(panel.template).toEqual(template);

      const off = socks('sub-2', { enabled: false });
      mockPanel(template, imported([socks('sub-1'), off], items));
      await act(() => panel.save());
      expect(saved()).toEqual([JSON.stringify([{ subscriptionId: 7, key: 'k2', enabled: false }])]);
      await waitFor(() => expect(panel.dirty).toBe(false));
      expect(await checked('sub-2')).toBe('false');

      // Someone else turns it on: the saved draft must not turn it off again.
      mockPanel(template, imported([socks('sub-1'), socks('sub-2')], items));
      await act(() => panel.reload());
      await waitFor(async () => expect(await checked('sub-2')).toBe('true'));
      expect(panel.dirty).toBe(false);
      await act(() => panel.save());
      expect(saved().slice(1)).toEqual([undefined]);
    },
  );

  it('follows an outbound that a refresh moved, and forgets one that is gone', async () => {
    const template = { outbounds: [socks('a')] };
    mockPanel(template, imported([socks('sub-1'), socks('sub-2')], [item('k1'), item('k2')]));
    renderWithProviders(<Panel />);
    fireEvent.click(await toggle('sub-2'));
    await waitFor(() => expect(panel.dirty).toBe(true));

    mockPanel(template, imported([socks('sub-2'), socks('sub-1')], [item('k2'), item('k1')]));
    await act(() => panel.reload());
    await waitFor(() => expect(screen.getAllByRole('switch')).toHaveLength(3));
    expect([await checked('sub-1'), await checked('sub-2')]).toEqual(['true', 'false']);

    mockPanel(template, imported([socks('sub-1')], [item('k1')]));
    await act(() => panel.reload());
    await waitFor(() => expect(screen.queryByText('sub-2')).toBeNull());
    expect(panel.dirty).toBe(false);
  });

  it('asks before cutting off what depends on it', async () => {
    const routing = {
      rules: [{ type: 'field', ruleTag: 'streaming', outboundTag: 'sub-1' }],
      balancers: [{ tag: 'pool', selector: ['sub-'] }],
    };
    mockPanel(
      { outbounds: [socks('a'), socks('c', through('sub-1'))], routing },
      imported([socks('sub-1')], [item('k1')], { subscriptionPrependCount: 1 }),
    );
    renderWithProviders(<Panel />);

    fireEvent.click(await toggle('sub-1'));
    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog)
        .getAllByRole('listitem')
        .map((li) => li.textContent),
    ).toEqual([
      'Rule streaming is skipped',
      'Balancer pool is out of use (no targets left)',
      'Outbound c is out of use (it connects through this one)',
      'The default outbound becomes a',
    ]);
    expect(panel.dirty).toBe(false);

    fireEvent.click(within(dialog).getByRole('button', { name: 'Disable' }));
    await waitFor(() => expect(panel.dirty).toBe(true));
    expect(within(await container('c')).getByText('Unavailable')).toBeTruthy();

    fireEvent.click(await toggle('sub-1'));
    await waitFor(() => expect(panel.dirty).toBe(false));
    expect(within(await container('c')).queryByText('Unavailable')).toBeNull();
  });

  it('keeps the last running outbound on', async () => {
    mockPanel(
      { outbounds: [socks('a', { enabled: false })] },
      imported([socks('sub-1')], [item('k1')]),
    );
    renderWithProviders(<Panel />);
    fireEvent.click(await toggle('sub-1'));
    expect(await screen.findByText('At least one outbound must stay enabled.')).toBeTruthy();
    expect(panel.dirty).toBe(false);
  });

  it('is locked for an ambiguous outbound, unless that is off and can be enabled', async () => {
    mockPanel(
      { outbounds: [socks('a')] },
      imported(
        [socks('twin'), socks('legacy'), socks('held', { enabled: false })],
        [item('k1', 'repeated'), item(undefined, 'unknown'), item('k3', 'repeated')],
      ),
    );
    renderWithProviders(<Panel />);
    expect(await toggle('twin')).toHaveProperty('disabled', true);
    expect(await toggle('legacy')).toHaveProperty('disabled', true);
    expect(await toggle('held')).toHaveProperty('disabled', false);

    // The lock guards what is stored, so an unsaved switch can still be taken back.
    fireEvent.click(await toggle('held'));
    await waitFor(() => expect(panel.dirty).toBe(true));
    expect(await toggle('held')).toHaveProperty('disabled', false);
    fireEvent.click(await toggle('held'));
    await waitFor(() => expect(panel.dirty).toBe(false));

    fireEvent.mouseEnter((await toggle('twin')).parentElement!);
    expect(await screen.findByText(/lists this server more than once/)).toBeTruthy();
    fireEvent.mouseEnter((await toggle('legacy')).parentElement!);
    expect(await screen.findByText(/has no stored identity yet/)).toBeTruthy();
  });
});

describe('a disabled outbound the provider no longer lists', () => {
  const routing = { rules: [{ type: 'field', outboundTag: 'sub-old' }], balancers: [] };
  const template = { outbounds: [socks('a'), socks('c', through('sub-old'))], routing };
  const subscriptionUnlistedItems = [{ subscriptionId: 7, key: 'k9', tag: 'sub-old' }];

  it.each([false, true])('can be enabled, which frees its tag (mobile: %s)', async (isMobile) => {
    mockPanel(template, { subscriptionUnlistedItems });
    renderWithProviders(<Panel isMobile={isMobile} />);
    const row = await container('sub-old');
    expect(within(row).getByText('Disabled')).toBeTruthy();
    expect(within(row).getByText('Not in the subscription')).toBeTruthy();
    expect(within(row).queryByRole('button', { name: 'Check' })).toBeNull();
    expect(within(await container('c')).getByText('Unavailable')).toBeTruthy();

    fireEvent.click(await toggle('sub-old'));
    await waitFor(() => expect(panel.dirty).toBe(true));
    expect((await toggle('sub-old')).getAttribute('aria-checked')).toBe('true');
    expect(within(await container('c')).queryByText('Unavailable')).toBeNull();

    fireEvent.click(await toggle('sub-old'));
    await waitFor(() => expect(panel.dirty).toBe(false));
    fireEvent.click(await toggle('sub-old'));
    await waitFor(() => expect(panel.dirty).toBe(true));
    mockPanel(template);
    await act(() => panel.save());
    expect(HttpUtil.post).toHaveBeenCalledWith(
      '/panel/api/xray/update',
      expect.objectContaining({
        subscriptionSwitches: JSON.stringify([{ subscriptionId: 7, key: 'k9', enabled: true }]),
      }),
    );
    await waitFor(() => expect(screen.queryByText('sub-old')).toBeNull());
    expect(panel.dirty).toBe(false);
  });
});

describe('routing rules of a disabled outbound', () => {
  it('marks only the rules whose target is out of use', async () => {
    mockPanel({
      outbounds: [socks('a'), socks('b', { enabled: false })],
      routing: {
        rules: [
          { type: 'field', port: '1', outboundTag: 'a' },
          { type: 'field', port: '2', outboundTag: 'b' },
          { type: 'field', port: '3', balancerTag: 'pool' },
        ],
        balancers: [{ tag: 'pool', selector: ['b'] }],
      },
    });
    renderWithProviders(<Panel tab="routing" />);

    fireEvent.click(await screen.findByRole('tab', { name: /Rules|Routing Rules/ }));
    await screen.findByText('pool');
    const marked = Array.from(document.querySelectorAll<HTMLElement>('tr.ant-table-row')).map(
      (row) => within(row).queryAllByText('Unavailable').length,
    );
    expect(marked).toEqual([0, 1, 1]);
  });

  it('counts the rules a master panel pushed among what stops', async () => {
    mockPanel({ outbounds: [socks('a'), socks('b')] });
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
      url === '/panel/api/xray/masterRouting'
        ? new Msg(true, '', [
            {
              masterGuid: 'master-1',
              rules: JSON.stringify([{ ip: ['geoip:cn'], outboundTag: 'b' }]),
              hash: 'h',
              updatedAt: 1,
            },
          ])
        : new Msg(true, '', []),
    );
    const queryClient = makeTestQueryClient();
    renderWithProviders(<Panel />, { queryClient });
    await toggle('b');
    await waitFor(() =>
      expect(queryClient.getQueryData(keys.xray.masterRouting())).toHaveLength(1),
    );
    // The cache notifies its observers on the next timer, so let the tab render the rules.
    await act(() => new Promise((resolve) => setTimeout(resolve)));

    fireEvent.click(await toggle('b'));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByRole('listitem').textContent).toBe(
      'Rules from a master panel skipped: 1',
    );
  });
});

describe('basic routing over a disabled outbound', () => {
  const template = (enabled?: boolean) =>
    ({
      outbounds: [socks('direct'), { tag: 'blocked', protocol: 'blackhole', enabled }],
      routing: {
        rules: [{ type: 'field', outboundTag: 'blocked', protocol: ['bittorrent'] }],
      },
    }) as unknown as XraySettingsValue;
  const renderBasic = (enabled?: boolean) => {
    renderWithProviders(
      <RoutingBasic templateSettings={template(enabled)} setTemplateSettings={vi.fn()} />,
    );
    return {
      torrent: screen.getByRole('switch', { name: /BitTorrent/ }),
      blockedIps: screen.getByRole('combobox', { name: 'Block IPs' }),
      directIps: screen.getByRole('combobox', { name: 'Direct IPs' }),
      notes: screen.queryAllByText('Skipped while blocked is disabled or unavailable.').length,
    };
  };

  it('does not show blocking as active, nor take entries that would be skipped', () => {
    const { torrent, blockedIps, directIps, notes } = renderBasic(false);
    expect(torrent.getAttribute('aria-checked')).toBe('false');
    expect(torrent).toHaveProperty('disabled', true);
    expect(blockedIps).toHaveProperty('disabled', true);
    expect(directIps).toHaveProperty('disabled', false);
    expect(notes).toBe(3);
  });

  it('shows it as active while the outbound runs', () => {
    const { torrent, blockedIps, notes } = renderBasic();
    expect(torrent.getAttribute('aria-checked')).toBe('true');
    expect(blockedIps).toHaveProperty('disabled', false);
    expect(notes).toBe(0);
  });
});

describe('the default outbound basic routing shows', () => {
  const via = (tag: string) => socks('', through(tag));
  const untagged = { protocol: 'freedom', settings: {} };
  const off = socks('proxy', { enabled: false });

  it.each<{
    name: string;
    own: object[];
    external?: ExternalOutbounds;
    shown: string;
    readOnly: boolean;
  }>([
    {
      name: 'a subscription placed before the template',
      own: [socks('proxy')],
      external: { before: [socks('sub-eu')] },
      shown: 'sub-eu',
      readOnly: true,
    },
    {
      name: 'a subscription placed after a template that is all disabled',
      own: [off],
      external: { after: [socks('sub-eu')] },
      shown: 'sub-eu',
      readOnly: true,
    },
    {
      name: 'the template once the subscription before it is lost with its chain',
      own: [off, socks('spare')],
      external: { before: [socks('sub-eu', through('proxy'))] },
      shown: 'spare',
      readOnly: false,
    },
    {
      name: 'an untagged outbound',
      own: [untagged, socks('proxy')],
      shown: 'Untagged · freedom',
      readOnly: false,
    },
    {
      name: 'the next one after a disabled and an untagged chained one',
      own: [off, via('proxy'), socks('spare')],
      shown: 'spare',
      readOnly: false,
    },
  ])('is $name', async ({ own, external, shown, readOnly }) => {
    const setTemplate = vi.fn();
    const settings = { outbounds: own, routing: { rules: [] } } as unknown as XraySettingsValue;
    renderWithProviders(
      <RoutingBasic
        templateSettings={settings}
        setTemplateSettings={setTemplate}
        externalOutbounds={external}
      />,
    );
    const select = screen.getByRole('combobox', { name: 'Default Outbound' });
    expect(select.closest('.ant-select')?.textContent).toBe(shown);
    expect(select).toHaveProperty('disabled', readOnly);
    expect(screen.queryAllByText(/The default comes from a subscription/)).toHaveLength(
      readOnly ? 1 : 0,
    );
    if (readOnly) return;

    fireEvent.mouseDown(select);
    fireEvent.click(await screen.findByTitle('blocked'));
    const [update] = setTemplate.mock.calls[0] as [(prev: XraySettingsValue) => XraySettingsValue];
    expect(update(settings).outbounds?.map((o) => o?.tag)).toEqual([
      'blocked',
      ...own.map((o) => (o as { tag?: string }).tag),
    ]);
  });
});

describe('clearing a basic routing list', () => {
  const clearDirectIps = (outbounds: object[]) => {
    const setTemplate = vi.fn();
    const settings = {
      outbounds,
      routing: { rules: [{ type: 'field', outboundTag: 'direct', ip: ['geoip:private'] }] },
    } as unknown as XraySettingsValue;
    renderWithProviders(
      <RoutingBasic templateSettings={settings} setTemplateSettings={setTemplate} />,
    );
    const select = screen.getByRole('combobox', { name: 'Direct IPs' }).closest('.ant-select');
    fireEvent.click(select?.querySelector('.select-tag-remove') as Element);
    const [update] = setTemplate.mock.calls[0] as [(prev: XraySettingsValue) => XraySettingsValue];
    return update(settings).outbounds?.map((o) => o?.tag);
  };
  const direct = { tag: 'direct', protocol: 'freedom' };
  const blocked = { tag: 'blocked', protocol: 'blackhole' };

  it('keeps the outbound the core falls back on behind a disabled first one', () => {
    expect(clearDirectIps([socks('proxy', { enabled: false }), direct, blocked])).toEqual([
      'proxy',
      'direct',
      'blocked',
    ]);
  });

  it('drops the outbound nothing uses any more', () => {
    expect(clearDirectIps([socks('proxy'), direct, blocked])).toEqual(['proxy', 'blocked']);
  });
});

describe('resetting a disabled provider outbound', () => {
  it('renews its keys and leaves it off', async () => {
    const masque = { tag: 'warp-masque', protocol: 'masque', enabled: false, settings: {} };
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') {
        const xraySetting = { outbounds: [socks('a'), masque], routing: { rules: [] } };
        return new Msg(true, '', JSON.stringify({ xraySetting, inboundTags: [] }));
      }
      if (url === '/panel/api/xray/warp/regMasque') {
        const key = { privateKey: 'p', publicKey: 'q', address: ['172.16.0.2'] };
        return new Msg(true, '', JSON.stringify({ ...key, endpoint: '162.159.198.1' }));
      }
      return new Msg(true, '', url.includes('/warp/') ? '' : {});
    });
    const router = createMemoryRouter([{ path: '/outbound', element: <XrayPage /> }], {
      initialEntries: ['/outbound'],
    });
    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );
    expect((await toggle('warp-masque')).getAttribute('aria-checked')).toBe('false');

    fireEvent.click(screen.getAllByRole('button', { name: /more/i })[0]);
    fireEvent.click(await screen.findByText('WARP'));
    const add = await screen.findByRole('button', { name: /Add WARP over MASQUE outbound/ });
    await waitFor(() => expect(add.className).not.toContain('ant-btn-loading'));
    fireEvent.click(add);

    await screen.findByText('162.159.198.1:443');
    expect((await toggle('warp-masque')).getAttribute('aria-checked')).toBe('false');
  });
});
