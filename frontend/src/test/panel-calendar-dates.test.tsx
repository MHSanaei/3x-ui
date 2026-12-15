import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import GeoBrowserModal from '@/components/geodata/GeoBrowserModal';
import { setDatepicker } from '@/hooks/useDatepicker';
import type { XraySettingsValue } from '@/hooks/useXraySetting';
import type { AllSetting } from '@/models/setting';
import XrayMetricsModal from '@/pages/index/XrayMetricsModal';
import SecurityTab from '@/pages/settings/SecurityTab';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('uplot', () => ({
  default: class {
    static paths = { spline: () => undefined };
    setData() {}
    setSize() {}
    redraw() {}
    destroy() {}
  },
}));

// 2025-01-01 00:00 UTC falls in Dey 1403 in every time zone.
const NEW_YEAR_2025 = 1735689600;
const JALALI_YEAR = /۱۴۰۳/;

function mockGet(responses: Record<string, unknown>) {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) => {
    const match = Object.keys(responses).find((path) => url.includes(path));
    return new Msg(true, '', match ? responses[match] : null);
  });
}

describe('dates follow the panel calendar', () => {
  beforeEach(() => act(() => setDatepicker('jalalian')));
  afterEach(() => {
    act(() => setDatepicker('gregorian'));
    vi.restoreAllMocks();
  });

  it('shows when an outbound subscription was last fetched', async () => {
    mockGet({
      '/xray/outbound-subs': [
        { id: 1, remark: 'hk', url: 'https://example.com/sub', lastUpdated: NEW_YEAR_2025 },
      ],
    });
    renderWithProviders(
      <QueryClientProvider client={makeTestQueryClient()}>
        <OutboundsTab
          templateSettings={{ outbounds: [] } as unknown as XraySettingsValue}
          setTemplateSettings={vi.fn()}
          outboundsTraffic={[]}
          outboundTestStates={{}}
          subscriptionTestStates={{}}
          testingAll={false}
          inboundTags={[]}
          isMobile={false}
          onResetTraffic={vi.fn()}
          onTest={vi.fn()}
          onTestSubscription={vi.fn()}
          onTestAll={vi.fn()}
          onShowWarp={vi.fn()}
          onShowNord={vi.fn()}
          onShowPia={vi.fn()}
        />
      </QueryClientProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: /Subscriptions/ }));

    const row = (await screen.findByText('hk')).closest('tr') as HTMLElement;
    expect(within(row).getByText(JALALI_YEAR)).toBeTruthy();
  });

  it('shows when a geodata file was modified', async () => {
    mockGet({
      '/geodata/files': [
        {
          name: 'geosite.dat',
          kind: 'site',
          size: 1024,
          modifiedAt: NEW_YEAR_2025 * 1000,
          categories: 1,
        },
      ],
      '/geodata/categories': { total: 0, items: [] },
      '/geodata/entries': { total: 0, items: [] },
    });
    render(
      <QueryClientProvider client={makeTestQueryClient()}>
        <GeoBrowserModal open kind="site" value="" onApply={vi.fn()} onClose={vi.fn()} />
      </QueryClientProvider>,
    );

    expect((await screen.findByText(/updated/)).textContent).toMatch(JALALI_YEAR);
  });

  it('shows when the observatory last saw and probed an outbound', async () => {
    mockGet({
      '/server/xrayMetricsState': { enabled: true, listen: '127.0.0.1:11111', reason: '' },
      '/server/xrayObservatory': [
        {
          tag: 'proxy',
          alive: true,
          delay: 42,
          lastSeenTime: NEW_YEAR_2025,
          lastTryTime: NEW_YEAR_2025,
        },
      ],
    });
    renderWithProviders(<XrayMetricsModal open onClose={vi.fn()} />);

    fireEvent.click(screen.getByRole('tab', { name: 'Observatory' }));

    expect((await screen.findByText(/Last seen/)).textContent).toMatch(JALALI_YEAR);
    expect(screen.getByText(/Last try/).textContent).toMatch(JALALI_YEAR);
  });

  it('shows when an API token was created', async () => {
    mockGet({
      '/setting/apiTokens': [
        {
          id: 1,
          name: 'central',
          enabled: true,
          createdAt: NEW_YEAR_2025,
          scope: 'admin',
          expiresAt: 0,
        },
      ],
    });
    render(
      <SecurityTab allSetting={{} as AllSetting} updateSetting={vi.fn()} saveSetting={vi.fn()} />,
    );
    fireEvent.click(screen.getByRole('tab', { name: /API Token/ }));

    const row = (await screen.findByText('central')).closest('.api-token-row') as HTMLElement;
    expect(within(row).getByText(JALALI_YEAR)).toBeTruthy();
  });
});
