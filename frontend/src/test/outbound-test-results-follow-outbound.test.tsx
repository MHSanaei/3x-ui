import { useEffect } from 'react';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { useXraySetting, type SetTemplate } from '@/hooks/useXraySetting';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

const socks = (tag: string, port: number) => ({
  tag,
  protocol: 'socks',
  settings: { servers: [{ address: '127.0.0.1', port }] },
});

// Each probe reports its own port as the delay, so a result on the wrong row is visible.
function mockPanel() {
  const config = {
    xraySetting: {
      outbounds: [socks('proxy-a', 1001), socks('proxy-b', 1002), socks('proxy-c', 1003)],
    },
    inboundTags: [],
    clientReverseTags: [],
    outboundTestUrl: 'https://test.example',
    subscriptionOutbounds: [],
    subscriptionOutboundTags: [],
  };
  vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, data) => {
    if (url === '/panel/api/xray/') return new Msg(true, '', JSON.stringify(config));
    if (url === '/panel/api/xray/testOutbounds') {
      const probed = JSON.parse((data as { outbounds: string }).outbounds) as Array<
        ReturnType<typeof socks>
      >;
      return new Msg(
        true,
        '',
        probed.map((o) => {
          const port = o.settings.servers[0].port;
          return {
            success: true,
            delay: port,
            mode: 'tcp',
            egress: { ipv4: `198.51.100.${port % 1000}` },
          };
        }),
      );
    }
    return new Msg(true, '');
  });
}

const panel = {} as { setTemplate: SetTemplate };

function Panel({ isMobile }: { isMobile: boolean }) {
  const xs = useXraySetting();
  useEffect(() => {
    panel.setTemplate = xs.setTemplateSettings;
  });
  if (!xs.templateSettings) return null;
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

function rowOf(tag: string): HTMLElement {
  const row = Array.from(document.querySelectorAll<HTMLElement>('tr.ant-table-row')).find(
    (candidate) => within(candidate).queryByText(tag),
  );
  if (!row) throw new Error(`row ${tag} not found`);
  return row;
}

function cardOf(tag: string): HTMLElement {
  const card = Array.from(document.querySelectorAll<HTMLElement>('.outbound-card')).find(
    (candidate) => within(candidate).queryByText(tag),
  );
  if (!card) throw new Error(`card ${tag} not found`);
  return card;
}

function latencyOf(container: HTMLElement): string | undefined {
  return container.querySelector('.pill-ok')?.textContent?.replace(/\s/g, ' ');
}

// On mobile the Test all button shows only its icon.
async function testAll() {
  fireEvent.click(document.querySelector('.anticon-play-circle')!.closest('button')!);
  await waitFor(() => expect(document.querySelectorAll('.pill-ok')).toHaveLength(3));
}

async function deleteOutbound(container: HTMLElement) {
  fireEvent.click(within(container).getByRole('button', { name: /more/i }));
  fireEvent.click(await screen.findByRole('menuitem', { name: /Delete/ }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));
  await waitFor(() => expect(screen.queryByText('proxy-a')).toBeNull());
}

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  mockPanel();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('outbound test results follow the outbound they tested', () => {
  it('keeps each latency on its outbound after the one above it is deleted', async () => {
    renderWithProviders(<Panel isMobile={false} />);
    await screen.findByText('proxy-c');
    await testAll();

    await deleteOutbound(rowOf('proxy-a'));

    expect(latencyOf(rowOf('proxy-b'))).toBe('1002 ms');
    expect(latencyOf(rowOf('proxy-c'))).toBe('1003 ms');
  });

  it('drops the result of an outbound once its settings change', async () => {
    renderWithProviders(<Panel isMobile={false} />);
    await screen.findByText('proxy-c');
    await testAll();

    act(() =>
      panel.setTemplate((prev) => ({
        ...prev,
        outbounds: [socks('proxy-a', 1001), socks('proxy-b', 2002), socks('proxy-c', 1003)],
      })),
    );

    await waitFor(() => expect(within(rowOf('proxy-b')).getByText('127.0.0.1:2002')).toBeTruthy());
    expect(latencyOf(rowOf('proxy-b'))).toBeUndefined();
    expect(latencyOf(rowOf('proxy-c'))).toBe('1003 ms');
  });

  it('keeps a revealed egress IP on its card after the card above it is deleted', async () => {
    renderWithProviders(<Panel isMobile />);
    await screen.findByText('proxy-c');
    await testAll();
    fireEvent.click(
      within(cardOf('proxy-b')).getByRole('button', { name: 'Toggle visibility of the IP' }),
    );

    await deleteOutbound(cardOf('proxy-a'));

    expect(cardOf('proxy-c').querySelector('.address-visible')).toBeNull();
    expect(cardOf('proxy-b').querySelector('.address-visible')?.textContent).toBe('198.51.100.2');
  });
});
