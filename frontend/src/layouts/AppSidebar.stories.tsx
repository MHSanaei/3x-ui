import { useLayoutEffect, useRef, useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { Layout } from 'antd';
import { expect, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import AppSidebar from '@/layouts/AppSidebar';
import '@/components/command-palette/CommandPalette.css';

const VIEWPORTS = {
  desktopShort: { name: 'Desktop Short', styles: { width: '900px', height: '480px' } },
  mobileShort: { name: 'Mobile Short', styles: { width: '390px', height: '480px' } },
} as const;

function SidebarFixture() {
  const ref = useRef<HTMLDivElement>(null);
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  useLayoutEffect(() => {
    const parent = ref.current?.parentElement;
    const prevPadding = parent?.style.padding ?? '';
    const prevMinWidth = parent?.style.minWidth ?? '';
    if (parent) {
      parent.style.padding = '0';
      parent.style.minWidth = '0';
    }
    return () => {
      if (parent) {
        parent.style.padding = prevPadding;
        parent.style.minWidth = prevMinWidth;
      }
    };
  }, []);

  return (
    <div ref={ref} style={{ width: '100%' }}>
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={['/settings#general']}>
          <ThemeProvider>
            <Layout style={{ minHeight: '100vh' }}>
              <AppSidebar />
              <Layout className="content-shell">
                <Layout.Content className="content-area">Settings</Layout.Content>
              </Layout>
            </Layout>
          </ThemeProvider>
        </MemoryRouter>
      </QueryClientProvider>
    </div>
  );
}

function setupSidebarStory(pinned: boolean) {
  return () => {
    const prevPinned = localStorage.getItem('sidebar-pinned');
    const prevVer = window.X_UI_CUR_VER;
    if (pinned) localStorage.setItem('sidebar-pinned', 'true');
    else localStorage.removeItem('sidebar-pinned');
    window.X_UI_CUR_VER = 'v3.12.0';

    const originalFetch = window.fetch;
    window.fetch = (input, init) => {
      const url = new URL(input instanceof Request ? input.url : input, window.location.href);
      if (url.pathname === '/panel/api/setting/all') {
        return Promise.resolve(
          Response.json({
            success: true,
            msg: '',
            obj: { subJsonEnable: true, subClashEnable: true },
          }),
        );
      }
      if (url.pathname.startsWith('/panel/')) {
        return Promise.resolve(Response.json({ success: true, msg: '', obj: {} }));
      }
      return originalFetch(input, init);
    };
    return () => {
      window.fetch = originalFetch;
      if (prevPinned === null) localStorage.removeItem('sidebar-pinned');
      else localStorage.setItem('sidebar-pinned', prevPinned);
      window.X_UI_CUR_VER = prevVer;
    };
  };
}

const meta = {
  title: 'Layout/AppSidebar',
  component: SidebarFixture,
  parameters: {
    a11y: { disable: true },
    viewport: { options: VIEWPORTS },
  },
} satisfies Meta<typeof SidebarFixture>;

export default meta;
type Story = StoryObj<typeof meta>;

export const ShortDesktopSettingsExpanded: Story = {
  globals: { viewport: { value: 'desktopShort', isRotated: false } },
  beforeEach: setupSidebarStory(true),
  play: async ({ canvasElement }) => {
    const brand = canvasElement.querySelector<HTMLElement>('.sider-brand');
    const search = canvasElement.querySelector<HTMLElement>('.sidebar-command-trigger');
    const nav = canvasElement.querySelector<HTMLElement>('.sider-nav');
    expect(brand).not.toBeNull();
    expect(search).not.toBeNull();
    expect(nav).not.toBeNull();

    await waitFor(() => {
      expect(nav!.scrollHeight).toBeGreaterThan(nav!.clientHeight);
    });
    expect(brand!.getBoundingClientRect().height).toBeGreaterThanOrEqual(57);
    expect(search!.getBoundingClientRect().height).toBeGreaterThanOrEqual(35);
  },
};

export const ShortMobileDrawerSettingsExpanded: Story = {
  globals: { viewport: { value: 'mobileShort', isRotated: false } },
  beforeEach: setupSidebarStory(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    await userEvent.click(canvas.getByRole('button', { name: 'Open menu' }));

    await waitFor(() => {
      const nav = document.querySelector<HTMLElement>('.drawer-nav');
      expect(nav).not.toBeNull();
      expect(nav!.scrollHeight).toBeGreaterThan(nav!.clientHeight);
    });

    const header = document.querySelector<HTMLElement>('.drawer-header')!;
    const search = document.querySelector<HTMLElement>(
      '.ant-drawer-body .sidebar-command-trigger',
    )!;
    const utility = document.querySelector<HTMLElement>('.drawer-utility')!;
    const footer = document.querySelector<HTMLElement>('.drawer-footer')!;
    expect(header.getBoundingClientRect().height).toBeGreaterThanOrEqual(50);
    expect(search.getBoundingClientRect().height).toBeGreaterThanOrEqual(35);
    expect(utility.getBoundingClientRect().height).toBeGreaterThanOrEqual(40);
    expect(footer.getBoundingClientRect().bottom).toBeLessThanOrEqual(window.innerHeight + 1);
  },
};

export const MobileDrawerKeyboard: Story = {
  globals: { viewport: { value: 'mobileShort', isRotated: false } },
  beforeEach: setupSidebarStory(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const page = within(canvasElement.ownerDocument.body);
    const openMenu = () => canvas.getByRole('button', { name: 'Open menu' });

    openMenu().focus();
    for (const dismiss of ['escape', 'close button']) {
      await userEvent.keyboard('{Enter}');
      const dialog = await page.findByRole('dialog', { name: 'Navigation' });
      const close = within(dialog).getByRole('button', { name: 'Close' });
      await waitFor(() => expect(close).toHaveFocus());

      if (dismiss === 'escape') {
        await userEvent.tab();
        await userEvent.tab();
        const overview = within(dialog).getByRole('menuitem', { name: 'Overview' });
        expect(overview.closest('[role="menu"]')).toHaveFocus();
        await userEvent.keyboard('{Escape}');
      } else {
        await userEvent.click(close);
      }

      await waitFor(() => {
        expect(page.queryByRole('dialog')).not.toBeInTheDocument();
        expect(openMenu()).toHaveFocus();
      });
    }
  },
};
