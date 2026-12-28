import { useLayoutEffect, useRef, useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { ConfigProvider } from 'antd';
import { expect, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import GroupsPage from './GroupsPage';
import '@/styles/page-shell.css';
import '@/styles/page-cards.css';

const VIEWPORTS = {
  mobile320: { name: 'Mobile 320', styles: { width: '320px', height: '720px' } },
  mobile390: { name: 'Mobile 390', styles: { width: '390px', height: '844px' } },
  mobile768: { name: 'Mobile 768', styles: { width: '768px', height: '900px' } },
  desktop769: { name: 'Desktop 769', styles: { width: '769px', height: '900px' } },
  tablet960: { name: 'Tablet 960', styles: { width: '960px', height: '900px' } },
} as const;

const LONG_GROUP_NAME = 'enterprise-unbroken-group-identifier-region-eu-central-01';
const GROUPS = [
  {
    id: 1,
    name: LONG_GROUP_NAME,
    clientCount: 42,
    hostGroupIds: ['h1', 'h2'],
    up: 1024 * 1024 * 150,
    down: 1024 * 1024 * 820,
    trafficUsed: 1024 * 1024 * 970,
  },
  {
    id: 2,
    name: 'trial-users',
    clientCount: 0,
    hostGroupIds: [],
    up: 0,
    down: 0,
    trafficUsed: 0,
  },
];

function GroupsResponsiveFixture({ rtl = false }: { rtl?: boolean }) {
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

  const body = (
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={['/panel/groups']}>
        <ThemeProvider>
          <GroupsPage />
        </ThemeProvider>
      </MemoryRouter>
    </QueryClientProvider>
  );

  return (
    <div ref={ref} dir={rtl ? 'rtl' : 'ltr'} style={{ width: '100%' }}>
      {rtl ? <ConfigProvider direction="rtl">{body}</ConfigProvider> : body}
    </div>
  );
}

function response(obj: unknown) {
  return Promise.resolve(Response.json({ success: true, msg: '', obj }));
}

function setupGroupsStory(theme: 'light' | 'dark' | 'ultra' = 'light') {
  const prevMode = localStorage.getItem('theme-mode');
  const prevDark = localStorage.getItem('dark-mode');
  const prevUltra = localStorage.getItem('isUltraDarkThemeEnabled');
  localStorage.setItem('theme-mode', theme === 'light' ? 'light' : 'dark');
  localStorage.setItem('dark-mode', String(theme !== 'light'));
  localStorage.setItem('isUltraDarkThemeEnabled', String(theme === 'ultra'));

  const original = window.fetch;
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, window.location.href);
    const path = url.pathname;
    if (path === '/panel/api/clients/groups') return response(GROUPS);
    if (path === '/panel/api/hosts/list') {
      return response([
        { groupId: 'h1', remark: 'Primary EU', sortOrder: 0, inboundIds: [1], hosts: ['eu.test'] },
        { groupId: 'h2', remark: 'Backup US', sortOrder: 1, inboundIds: [1], hosts: ['us.test'] },
      ]);
    }
    if (path === '/panel/api/setting/defaultSettings' || path === '/panel/api/setting/all') {
      return response({});
    }
    if (path.startsWith('/panel/api/') || path.startsWith('/panel/')) return response([]);
    return original(input, init);
  };
  return () => {
    window.fetch = original;
    if (prevMode === null) localStorage.removeItem('theme-mode');
    else localStorage.setItem('theme-mode', prevMode);
    if (prevDark === null) localStorage.removeItem('dark-mode');
    else localStorage.setItem('dark-mode', prevDark);
    if (prevUltra === null) localStorage.removeItem('isUltraDarkThemeEnabled');
    else localStorage.setItem('isUltraDarkThemeEnabled', prevUltra);
  };
}

const meta = {
  title: 'Pages/Groups/Responsive Layout',
  component: GroupsResponsiveFixture,
  parameters: {
    a11y: { disable: true },
    viewport: { options: VIEWPORTS },
  },
} satisfies Meta<typeof GroupsResponsiveFixture>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Mobile320LongLabelsAndActions: Story = {
  globals: { viewport: { value: 'mobile320', isRotated: false } },
  beforeEach: () => setupGroupsStory('light'),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(LONG_GROUP_NAME);

    expect(canvasElement.querySelector('table')).toBeNull();
    const cards = Array.from(canvasElement.querySelectorAll<HTMLElement>('.group-card'));
    expect(cards).toHaveLength(2);

    // No page-level or card-level horizontal overflow at 320px.
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
    for (const card of cards) {
      expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    }

    // Long unbroken group name wraps cleanly without clipping its suffix.
    const nameTag = cards[0]!.querySelector<HTMLElement>('.group-card-name')!;
    expect(nameTag.scrollWidth).toBeLessThanOrEqual(nameTag.clientWidth + 1);

    // Host rules count link opens the host rules modal.
    const hostRuleButtons = within(cards[0]!).getAllByRole('button', {
      name: `Host rules: ${LONG_GROUP_NAME}`,
    });
    expect(hostRuleButtons.length).toBeGreaterThanOrEqual(2);
    await userEvent.click(hostRuleButtons[1]!);
    const rulesDialog = await within(document.body).findByRole('dialog');
    await userEvent.click(within(rulesDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(within(document.body).queryByRole('dialog')).toBeNull());

    // Row-scoped More menu works and exposes group actions.
    await userEvent.click(canvas.getByRole('button', { name: `more: ${LONG_GROUP_NAME}` }));
    await within(document.body).findByRole('menuitem', { name: /Edit group/i });
    await userEvent.keyboard('{Escape}');
  },
};

export const Mobile390RTLUltraDark: Story = {
  args: { rtl: true },
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  beforeEach: () => setupGroupsStory('ultra'),
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText(LONG_GROUP_NAME);
    expect(canvasElement.querySelector('.groups-page.is-dark.is-ultra')).not.toBeNull();
    expect(canvasElement.querySelector('table')).toBeNull();
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
    const cards = Array.from(canvasElement.querySelectorAll<HTMLElement>('.group-card'));
    expect(cards).toHaveLength(2);
    for (const card of cards) {
      expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    }
  },
};

export const Mobile768Breakpoint: Story = {
  globals: { viewport: { value: 'mobile768', isRotated: false } },
  beforeEach: () => setupGroupsStory('dark'),
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText(LONG_GROUP_NAME);
    expect(canvasElement.querySelector('.groups-page.is-dark')).not.toBeNull();
    expect(canvasElement.querySelector('table')).toBeNull();
    expect(canvasElement.querySelectorAll('.group-card')).toHaveLength(2);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
  },
};

export const NarrowDesktop769LocalScroll: Story = {
  globals: { viewport: { value: 'desktop769', isRotated: false } },
  beforeEach: () => setupGroupsStory('light'),
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText(LONG_GROUP_NAME);
    expect(canvasElement.querySelector('.group-card')).toBeNull();
    const card = canvasElement.querySelector<HTMLElement>('.groups-card')!;
    const tableScroll = card.querySelector<HTMLElement>('.ant-table-content')!;
    expect(tableScroll).not.toBeNull();
    await waitFor(() => {
      expect(tableScroll.scrollWidth).toBeGreaterThan(tableScroll.clientWidth);
    });
    expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
  },
};
