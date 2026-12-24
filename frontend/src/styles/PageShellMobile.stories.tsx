import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { Card, Layout } from 'antd';
import { expect, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import AppSidebar from '@/layouts/AppSidebar';
import HostsPage from '@/pages/hosts/HostsPage';
import { FullbleedHost, MOBILE_VIEWPORTS } from '@/test/storybook-mobile';
import '@/styles/page-shell.css';
import '@/styles/page-cards.css';
import '@/pages/clients/ClientsPage.css';

const PAGE_SHELL_ROUTES = [
  { className: 'clients-page', expectedSidePadding: '8px' },
  { className: 'inbounds-page', expectedSidePadding: '8px' },
  { className: 'nodes-page', expectedSidePadding: '8px' },
  { className: 'groups-page', expectedSidePadding: '8px' },
  { className: 'hosts-page', expectedSidePadding: '8px' },
  { className: 'xray-page', expectedSidePadding: '12px' },
  { className: 'settings-page', expectedSidePadding: '12px' },
] as const;

function HostsFixture({ rtl = false }: { rtl?: boolean }) {
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  return (
    <FullbleedHost rtl={rtl}>
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/panel/hosts']}>
          <ThemeProvider>
            <HostsPage />
          </ThemeProvider>
        </MemoryRouter>
      </QueryClientProvider>
    </FullbleedHost>
  );
}

function AllShellsFixture({ rtl = false }: { rtl?: boolean }) {
  const [pageClass, setPageClass] = useState<string>(PAGE_SHELL_ROUTES[0].className);
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  return (
    <FullbleedHost rtl={rtl}>
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/panel/clients']}>
          <ThemeProvider>
            <Layout className={pageClass} data-testid="shell-layout">
              <AppSidebar />
              <Layout className="content-shell">
                <Layout.Content className="content-area" data-testid="shell-content">
                  <Card size="small" className="summary-card" data-testid="shell-first-card">
                    <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4 }}>
                      {PAGE_SHELL_ROUTES.map((route) => (
                        <button
                          key={route.className}
                          type="button"
                          onClick={() => setPageClass(route.className)}
                        >
                          {route.className}
                        </button>
                      ))}
                    </div>
                  </Card>
                  {pageClass === 'clients-page' && (
                    <Card size="small" style={{ marginTop: 8 }}>
                      <div className="filter-bar mobile" data-testid="clients-sticky-filter">
                        <span>Filters</span>
                      </div>
                    </Card>
                  )}
                </Layout.Content>
              </Layout>
            </Layout>
          </ThemeProvider>
        </MemoryRouter>
      </QueryClientProvider>
    </FullbleedHost>
  );
}

function response(obj: unknown) {
  return Promise.resolve(Response.json({ success: true, msg: '', obj }));
}

function mockPanelApi() {
  const original = window.fetch;
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, window.location.href);
    const path = url.pathname;
    if (path === '/panel/api/hosts/list') {
      return response([
        {
          groupId: 'h1',
          remark: 'Edge EU Primary',
          serverDescription: 'Frankfurt',
          sortOrder: 0,
          isDisabled: false,
          inboundIds: [1],
          hosts: ['edge-eu.example.test'],
          security: 'tls',
          tags: ['eu'],
        },
      ]);
    }
    if (path === '/panel/api/inbounds/options') {
      return response([{ id: 1, remark: 'VLESS Main', tag: 'inbound-1', protocol: 'vless' }]);
    }
    if (path === '/panel/api/setting/defaultSettings' || path === '/panel/api/setting/all') {
      return response({});
    }
    if (path.startsWith('/panel/api/') || path.startsWith('/panel/')) return response([]);
    return original(input, init);
  };
  return () => {
    window.fetch = original;
  };
}

async function assertMobileClearance(canvasElement: HTMLElement) {
  const contentArea = canvasElement.querySelector<HTMLElement>('.content-area');
  const firstCard = canvasElement.querySelector<HTMLElement>('.summary-card');
  const drawerHandle = canvasElement.querySelector<HTMLElement>('.drawer-handle');
  expect(contentArea).not.toBeNull();
  expect(firstCard).not.toBeNull();
  expect(drawerHandle).not.toBeNull();

  const contentStyle = getComputedStyle(contentArea!);
  expect(contentStyle.paddingTop).toBe('60px');
  expect(contentStyle.paddingLeft).toBe('8px');
  expect(contentStyle.paddingRight).toBe('8px');

  const handleRect = drawerHandle!.getBoundingClientRect();
  const cardRect = firstCard!.getBoundingClientRect();
  expect(handleRect.height).toBeGreaterThan(0);
  expect(handleRect.bottom).toBeLessThanOrEqual(cardRect.top + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
}

const meta = {
  title: 'Layout/Mobile Drawer Clearance',
  component: HostsFixture,
  parameters: {
    a11y: { disable: true },
    viewport: { options: MOBILE_VIEWPORTS },
  },
} satisfies Meta<typeof HostsFixture>;

export default meta;
type Story = StoryObj<typeof meta>;

export const HostsMobile320: Story = {
  globals: { viewport: { value: 'mobile320', isRotated: false } },
  beforeEach: mockPanelApi,
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText('Edge EU Primary');
    await assertMobileClearance(canvasElement);
  },
};

export const HostsMobile390: Story = {
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  beforeEach: mockPanelApi,
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText('Edge EU Primary');
    await assertMobileClearance(canvasElement);
  },
};

export const HostsMobile390RTL: Story = {
  args: { rtl: true },
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  beforeEach: mockPanelApi,
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText('Edge EU Primary');
    await assertMobileClearance(canvasElement);
  },
};

export const HostsMobile768: Story = {
  globals: { viewport: { value: 'mobile768', isRotated: false } },
  beforeEach: mockPanelApi,
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText('Edge EU Primary');
    await assertMobileClearance(canvasElement);
  },
};

export const HostsDesktop769: Story = {
  globals: { viewport: { value: 'desktop769', isRotated: false } },
  beforeEach: mockPanelApi,
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText('Edge EU Primary');
    const contentArea = canvasElement.querySelector<HTMLElement>('.content-area');
    const drawerHandle = canvasElement.querySelector<HTMLElement>('.drawer-handle');
    expect(contentArea).not.toBeNull();
    expect(getComputedStyle(contentArea!).paddingTop).toBe('24px');
    expect(getComputedStyle(contentArea!).paddingLeft).toBe('24px');
    expect(drawerHandle).not.toBeNull();
    expect(getComputedStyle(drawerHandle!).display).toBe('none');
  },
};

export const AllSevenPagesAndStickyFilter390: Story = {
  render: () => <AllShellsFixture />,
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  beforeEach: mockPanelApi,
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const drawerHandle = canvasElement.querySelector<HTMLElement>('.drawer-handle')!;
    const contentArea = canvas.getByTestId('shell-content');
    const firstCard = canvas.getByTestId('shell-first-card');

    for (const route of PAGE_SHELL_ROUTES) {
      await userEvent.click(canvas.getByRole('button', { name: route.className }));
      await waitFor(() => {
        const style = getComputedStyle(contentArea);
        expect(style.paddingTop).toBe('60px');
        expect(style.paddingLeft).toBe(route.expectedSidePadding);
        expect(style.paddingRight).toBe(route.expectedSidePadding);
      });
      expect(drawerHandle.getBoundingClientRect().bottom).toBeLessThanOrEqual(
        firstCard.getBoundingClientRect().top + 1,
      );
      expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);

      if (route.className === 'clients-page') {
        const sticky = canvas.getByTestId('clients-sticky-filter');
        expect(getComputedStyle(sticky).position).toBe('sticky');
        expect(getComputedStyle(sticky).top).toBe('60px');
        expect(sticky.getBoundingClientRect().top).toBeGreaterThanOrEqual(
          drawerHandle.getBoundingClientRect().bottom - 1,
        );
        const cover = getComputedStyle(contentArea, '::before');
        expect(cover.content).not.toBe('none');
        expect(cover.position).toBe('fixed');
        expect(cover.height).toBe('60px');
        expect(cover.backgroundColor).not.toBe('rgba(0, 0, 0, 0)');
      } else {
        expect(getComputedStyle(contentArea, '::before').content).toBe('none');
      }
    }
  },
};
