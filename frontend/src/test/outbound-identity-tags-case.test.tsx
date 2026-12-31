import type { ComponentProps } from 'react';
import { describe, it, expect, vi } from 'vitest';
import { fireEvent, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import { outboundTestKey, type XraySettingsValue } from '@/hooks/useXraySetting';

import { renderWithProviders } from './test-utils';

// The core lowercases the id, so a "VMess" row is a vmess outbound: its stream
// tags must follow the same rule its address does.
function settingsWithCapitalisedProtocol(): XraySettingsValue {
  return {
    outbounds: [
      {
        tag: 'proxy-a',
        protocol: 'VMess',
        settings: { address: 'a.example.com', port: 443 },
        streamSettings: { network: 'ws', security: 'tls' },
      },
    ],
  } as unknown as XraySettingsValue;
}

function renderTab(
  settings: XraySettingsValue,
  more: Partial<ComponentProps<typeof OutboundsTab>> = {},
) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithProviders(
    <QueryClientProvider client={queryClient}>
      <OutboundsTab
        templateSettings={settings}
        setTemplateSettings={vi.fn()}
        outboundsTraffic={[]}
        outboundTestStates={{}}
        testingAll={false}
        inboundTags={[]}
        isMobile={false}
        onResetTraffic={vi.fn()}
        onTest={vi.fn()}
        onTestAll={vi.fn()}
        onShowWarp={vi.fn()}
        onShowNord={vi.fn()}
        onShowPia={vi.fn()}
        {...more}
      />
    </QueryClientProvider>,
  );
}

describe('OutboundsTab row for a case-variant protocol id', () => {
  it('renders the stream tags and the address of a "VMess" row', () => {
    renderTab(settingsWithCapitalisedProtocol());

    const row = document.querySelector('.ant-table-tbody tr.ant-table-row');
    const tags = Array.from(row?.querySelectorAll('.protocol-line .ant-tag') ?? []).map(
      (el) => el.textContent,
    );
    expect(tags).toEqual(['VMess', 'ws', 'tls']);
    expect(row?.textContent).toContain('a.example.com:443');
  });

  it.each([
    ['a phone card', '.card-identity', { isMobile: true }],
    ['a subscription row', '.identity-cell', { templateSettings: { outbounds: [] } }],
    ['a subscription card', '.identity-cell', { templateSettings: null, isMobile: true }],
  ])('renders the stream tags on %s', (_where, cell, more) => {
    const settings = settingsWithCapitalisedProtocol();
    renderTab(settings, {
      subscriptionOutbounds: 'templateSettings' in more ? settings.outbounds : [],
      ...(more as object),
    });

    const tags = Array.from(document.querySelectorAll(`${cell} .ant-tag`), (el) => el.textContent);
    expect(tags).toEqual(['VMess', 'ws', 'tls']);
  });
});

describe('OutboundsTab country cell', () => {
  it('says on hover where the country came from', async () => {
    const settings = settingsWithCapitalisedProtocol();
    renderTab(settings, {
      outboundTestStates: {
        [outboundTestKey(settings.outbounds![0])]: {
          testing: false,
          mode: 'http',
          result: { success: true, delay: 9, mode: 'http', egress: { country: 'GB', warp: 'on' } },
        },
      },
    });

    fireEvent.mouseEnter(screen.getByText('United Kingdom').closest('.country-pill')!);
    expect(await screen.findByText('Cloudflare trace · WARP on')).toBeTruthy();
  });
});
