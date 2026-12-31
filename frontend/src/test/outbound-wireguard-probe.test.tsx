import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { useXraySetting } from '@/hooks/useXraySetting';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

const through = (tag: string) => ({ streamSettings: { sockopt: { dialerProxy: tag } } });
const socks = (tag: string, extra: object = {}) => ({
  tag,
  protocol: 'socks',
  settings: { address: '127.0.0.1', port: 1080 },
  ...extra,
});
const wireguard = (tag: string, protocol = 'wireguard') => ({
  tag,
  protocol,
  settings: { secretKey: 'key', peers: [{ endpoint: '203.0.113.1:51820' }] },
});

const template = [
  socks('plain'),
  wireguard('warp', 'WireGuard'),
  socks('hop', through('warp')),
  socks('chained', through('hop')),
  wireguard('awg', 'amneziawg'),
];
const subscribed = [socks('sub-plain'), wireguard('sub-wg'), socks('sub-hop', through('sub-wg'))];

let probed: string[] = [];

function mockPanel() {
  probed = [];
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, data) => {
    if (url === '/panel/api/xray/') {
      return new Msg(
        true,
        '',
        JSON.stringify({
          xraySetting: { outbounds: template },
          inboundTags: [],
          subscriptionOutbounds: subscribed,
          subscriptionOutboundTags: subscribed.map((o) => o.tag),
        }),
      );
    }
    if (url === '/panel/api/xray/testOutbounds') {
      const tested = JSON.parse((data as { outbounds: string }).outbounds) as { tag: string }[];
      probed.push(...tested.map((o) => o.tag));
      return new Msg(
        true,
        '',
        tested.map(() => ({ success: true, delay: 5, mode: 'http' })),
      );
    }
    return new Msg(true, '');
  });
}

function Panel({ isMobile = false }: { isMobile?: boolean }) {
  const xs = useXraySetting();
  if (!xs.templateSettings) return null;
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

async function openPanel(mode: 'TCP' | 'HTTP' | 'Real delay', isMobile = false) {
  renderWithProviders(<Panel isMobile={isMobile} />);
  await screen.findByText('sub-hop');
  fireEvent.click(screen.getByRole('radio', { name: mode }));
}

const testRow = (tag: string) => {
  const row = screen.getByText(tag, { selector: '.tag-name' });
  const container = row.closest<HTMLElement>('tr, .outbound-card')!;
  fireEvent.click(within(container).getByRole('button', { name: 'Check' }));
};

beforeEach(mockPanel);

afterEach(() => {
  vi.restoreAllMocks();
});

// The probe is a second WireGuard device with the live key, and the server answers only the latest.
describe('testing an outbound that needs a WireGuard tunnel', () => {
  it.each([
    ['HTTP', ['plain', 'awg', 'sub-plain'], 'warp, hop, chained, sub-wg, sub-hop'],
    ['Real delay', ['plain', 'awg', 'sub-plain'], 'warp, hop, chained, sub-wg, sub-hop'],
    ['TCP', ['plain', 'hop', 'chained', 'awg', 'sub-plain', 'sub-hop'], 'warp, sub-wg'],
  ] as const)('is left out of "Test all" in %s mode, by name', async (mode, tested, left) => {
    await openPanel(mode);
    fireEvent.click(screen.getByRole('button', { name: 'Test all' }));

    await waitFor(() => expect([...probed].sort()).toEqual([...tested].sort()));
    expect(await screen.findByText(left)).toBeTruthy();
  });

  it.each([
    ['its own', 'warp', 'TCP', false],
    ['a chained one', 'chained', 'HTTP', false],
    ['a chained one', 'chained', 'HTTP', true],
    ["a subscription's", 'sub-wg', 'HTTP', false],
  ] as const)(
    'asks before a single test of %s tunnel (%s, %s, mobile: %s)',
    async (_name, tag, mode, isMobile) => {
      await openPanel(mode, isMobile);

      testRow(tag);
      const dialog = await screen.findByRole('dialog');
      expect(dialog.textContent).toContain(`Test ${tag}?`);
      expect(probed).toEqual([]);

      fireEvent.click(within(dialog).getByRole('button', { name: 'Check' }));
      await waitFor(() => expect(probed).toEqual([tag]));
    },
  );

  it('sends nothing for a single test that is cancelled', async () => {
    await openPanel('HTTP');
    testRow('warp');
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    testRow('plain');

    await waitFor(() => expect(probed).toEqual(['plain']));
  });

  it.each([
    ['plain', 'HTTP'],
    ['chained', 'TCP'],
    ['awg', 'HTTP'],
    ['sub-plain', 'HTTP'],
  ] as const)('tests %s at once in %s mode', async (tag, mode) => {
    await openPanel(mode);
    testRow(tag);

    await waitFor(() => expect(probed).toEqual([tag]));
    expect(screen.queryByRole('dialog')).toBeNull();
  });
});
