import { useLayoutEffect, useRef, useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { Card } from 'antd';
import { expect, waitFor, within } from 'storybook/test';

import type { XraySettingsValue } from '@/hooks/useXraySetting';
import DnsTab from './DnsTab';
import '@/styles/page-shell.css';
import '@/styles/page-cards.css';
import '../XrayPage.css';

const VIEWPORTS = {
  mobile390: { name: 'Mobile 390', styles: { width: '390px', height: '844px' } },
} as const;

const LONG_SETTINGS = {
  dns: {
    servers: [
      {
        address:
          'https+local://very-long-dns-over-https-resolver.subdomain.example.test:8443/dns-query',
        domains: ['geosite:geolocation-!cn', 'domain:very-long-internal-service.corp.example.test'],
        expectIPs: ['geoip:!cn', '2001:db8:85a3:0:0:8a2e:370:7334/64'],
      },
      '1.1.1.1',
    ],
  },
  fakedns: [
    { ipPool: '198.18.0.0/15', poolSize: 65535 },
    { ipPool: 'fc00::/18', poolSize: 32768 },
  ],
} as unknown as XraySettingsValue;

function DnsMobileFixture() {
  const ref = useRef<HTMLDivElement>(null);
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  const [settings, setSettings] = useState<XraySettingsValue | null>(LONG_SETTINGS);

  useLayoutEffect(() => {
    const parent = ref.current?.parentElement;
    if (!parent) return;
    const prevPadding = parent.style.padding;
    const prevMinWidth = parent.style.minWidth;
    parent.style.padding = '0';
    parent.style.minWidth = '0';
    return () => {
      parent.style.padding = prevPadding;
      parent.style.minWidth = prevMinWidth;
    };
  }, []);

  return (
    <QueryClientProvider client={queryClient}>
      <div ref={ref} className="xray-page" style={{ width: '100%' }}>
        <div className="content-area">
          <Card size="small" data-testid="dns-card">
            <DnsTab templateSettings={settings} setTemplateSettings={setSettings} />
          </Card>
        </div>
      </div>
    </QueryClientProvider>
  );
}

const meta = {
  title: 'Pages/Xray/DNS Mobile Scroll',
  component: DnsMobileFixture,
  parameters: {
    a11y: { disable: true },
    viewport: { options: VIEWPORTS },
  },
} satisfies Meta<typeof DnsMobileFixture>;

export default meta;
type Story = StoryObj<typeof meta>;

export const MobileScrollAndControls: Story = {
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const card = canvas.getByTestId('dns-card');

    // DNS Servers tab: table scrolls locally without expanding card or document.
    await userEvent.click(canvas.getByRole('tab', { name: 'DNS' }));
    const dnsPanel = await canvas.findByRole('tabpanel', { name: 'DNS' });
    const dnsScroll = dnsPanel.querySelector<HTMLElement>('.ant-table-content')!;
    expect(dnsScroll).not.toBeNull();
    await waitFor(() => {
      expect(dnsScroll.scrollWidth).toBeGreaterThan(dnsScroll.clientWidth);
    });
    expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);

    dnsScroll.scrollLeft = 80;
    expect(dnsScroll.scrollLeft).toBeGreaterThan(0);

    // Reorder handle and row actions dropdown remain reachable.
    expect(dnsPanel.querySelector('.drag-handle')).not.toBeNull();
    const moreButtons = within(dnsPanel).getAllByRole('button', { name: 'more' });
    await userEvent.click(moreButtons[0]!);
    await userEvent.click(await within(document.body).findByRole('menuitem', { name: /edit/i }));
    const dialog = await within(document.body).findByRole('dialog');
    await userEvent.click(within(dialog).getAllByRole('button', { name: 'Close' }).at(-1)!);
    await waitFor(() => expect(within(document.body).queryByRole('dialog')).toBeNull());

    // Fake DNS tab: table scrolls locally without expanding card or document.
    await userEvent.click(canvas.getByRole('tab', { name: 'Fake DNS' }));
    const fakePanel = await canvas.findByRole('tabpanel', { name: 'Fake DNS' });
    const fakeScroll = fakePanel.querySelector<HTMLElement>('.ant-table-content')!;
    expect(fakeScroll).not.toBeNull();
    await waitFor(() => {
      expect(fakeScroll.scrollWidth).toBeGreaterThanOrEqual(fakeScroll.clientWidth);
    });
    expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
    expect(within(fakePanel).getByDisplayValue('198.18.0.0/15')).toBeVisible();
  },
};
