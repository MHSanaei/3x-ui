import { useEffect } from 'react';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { useXraySetting, type SetTemplate, type XraySettingsValue } from '@/hooks/useXraySetting';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import RoutingTab from '@/pages/xray/routing/RoutingTab';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

const socks = (tag: string, extra: object = {}) => ({
  tag,
  protocol: 'socks',
  settings: { servers: [{ address: '127.0.0.1', port: 1080 }] },
  ...extra,
});
const through = (tag: string) => ({ streamSettings: { sockopt: { dialerProxy: tag } } });

const panel = {} as { template: XraySettingsValue | null; setTemplate: SetTemplate };
const probes: Array<{ tested: string[]; all: string[] }> = [];

function mockPanel(xraySetting: object) {
  probes.length = 0;
  const tags = (json: string) => (JSON.parse(json) as Array<{ tag: string }>).map((o) => o.tag);
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, data) => {
    if (url === '/panel/api/xray/') {
      return new Msg(true, '', JSON.stringify({ xraySetting, inboundTags: [] }));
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
});
