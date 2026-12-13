import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useState } from 'react';
import { describe, expect, it, vi } from 'vitest';

import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import type { XraySettingsValue } from '@/hooks/useXraySetting';

import { renderWithProviders } from './test-utils';

const settings = {
  outbounds: [
    { tag: 'proxy-a', protocol: 'vmess' },
    { tag: '_bl_bal1', protocol: 'loopback' },
    { tag: 'proxy-b', protocol: 'vmess' },
    { tag: 'proxy-c', protocol: 'vmess' },
  ],
  routing: {
    rules: [
      { type: 'field', outboundTag: 'proxy-a' },
      { type: 'field', outboundTag: 'proxy-c' },
    ],
    balancers: [],
  },
} as unknown as XraySettingsValue;

function renderTab(setTemplateSettings: (updater: unknown) => void) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithProviders(
    <QueryClientProvider client={queryClient}>
      <OutboundsTab
        templateSettings={settings}
        setTemplateSettings={setTemplateSettings as never}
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
}

describe('OutboundsTab bulk delete', () => {
  it('deletes the selected outbounds in one edit and keeps the hidden loopback', async () => {
    const setTemplateSettings = vi.fn();
    renderTab(setTemplateSettings);

    expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull();

    const rows = document.querySelectorAll('tr.ant-table-row');
    expect(rows.length).toBe(3);
    fireEvent.click(within(rows[0] as HTMLElement).getByRole('checkbox'));
    fireEvent.click(within(rows[2] as HTMLElement).getByRole('checkbox'));
    expect(screen.getByText('2 selected')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Delete selected/ }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getAllByText('Delete 2 outbounds?').length).toBeGreaterThan(0);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));

    await waitFor(() => expect(setTemplateSettings).toHaveBeenCalledTimes(1));
    const updater = setTemplateSettings.mock.calls[0][0] as (
      prev: XraySettingsValue,
    ) => XraySettingsValue;
    const next = updater(settings);
    expect((next.outbounds as { tag: string }[]).map((o) => o.tag)).toEqual([
      '_bl_bal1',
      'proxy-b',
    ]);
    expect(next.routing!.rules).toEqual([]);
    expect(settings.outbounds).toHaveLength(4);
  });

  it('does not preselect a tag whose row disappeared and was added back', async () => {
    let updateSettings: ((updater: (prev: XraySettingsValue) => XraySettingsValue) => void) | null =
      null;
    function StatefulTab() {
      const [value, setValue] = useState<XraySettingsValue>(settings);
      updateSettings = setValue;
      return (
        <OutboundsTab
          templateSettings={value}
          setTemplateSettings={setValue as never}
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
      );
    }
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderWithProviders(
      <QueryClientProvider client={queryClient}>
        <StatefulTab />
      </QueryClientProvider>,
    );

    const rows = document.querySelectorAll('tr.ant-table-row');
    fireEvent.click(within(rows[0] as HTMLElement).getByRole('checkbox'));
    expect(screen.getByText('1 selected')).toBeTruthy();

    fireEvent.click(within(rows[0] as HTMLElement).getByRole('button', { name: 'more' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: /Delete/ }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete' }));
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull(),
    );

    act(() => {
      updateSettings?.((prev) => ({
        ...prev,
        outbounds: [...prev.outbounds!, { tag: 'proxy-a', protocol: 'vmess' }],
      }));
    });
    const readded = Array.from(document.querySelectorAll('tr.ant-table-row')).find((row) =>
      within(row as HTMLElement).queryByText('proxy-a'),
    ) as HTMLElement;
    expect((within(readded).getByRole('checkbox') as HTMLInputElement).checked).toBe(false);
    expect(screen.queryByRole('button', { name: /Delete selected/ })).toBeNull();
  });
});
