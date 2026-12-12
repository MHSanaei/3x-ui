import { useLayoutEffect, useRef, useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { ConfigProvider } from 'antd';
import { expect, fireEvent, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import HostsPage from './HostsPage';
import '@/styles/page-shell.css';
import '@/styles/page-cards.css';

const VIEWPORTS = {
  mobile320: { name: 'Mobile 320', styles: { width: '320px', height: '720px' } },
  mobile390: { name: 'Mobile 390', styles: { width: '390px', height: '844px' } },
  mobile768: { name: 'Mobile 768', styles: { width: '768px', height: '900px' } },
  desktop769: { name: 'Desktop 769', styles: { width: '769px', height: '900px' } },
} as const;

const LONG_REMARK = 'edge-frankfurt-unbroken-host-identifier-prod-eu-01';
const LONG_FQDN = 'very-long-primary-endpoint-hostname-region-eu-central-01.example.test:8443';
const IPV6_ENDPOINT = '[2001:db8:85a3:0:0:8a2e:370:7334]:443';

const INITIAL_HOSTS = [
  {
    groupId: 'h1',
    remark: LONG_REMARK,
    serverDescription: 'Primary edge node with an unbroken-description-token-suffix-alpha',
    sortOrder: 0,
    isDisabled: false,
    inboundIds: [5, 8],
    hosts: [LONG_FQDN, 'eu-secondary-02.example.test:8443'],
    security: 'tls',
    tags: ['region-eu-central-production-tag', 'fast'],
  },
  {
    groupId: 'h2',
    remark: 'Backup IPv6 Edge',
    sortOrder: 1,
    isDisabled: false,
    inboundIds: [5],
    hosts: [IPV6_ENDPOINT],
    security: 'reality',
    tags: ['ipv6'],
  },
  {
    groupId: 'h3',
    remark: 'Disabled Standby',
    sortOrder: 2,
    isDisabled: true,
    inboundIds: [],
    hosts: [],
    security: '',
    tags: [],
  },
];

const INBOUND_OPTIONS = [
  { id: 5, remark: 'VLESS Main', tag: 'inbound-5', protocol: 'vless', port: 443 },
  { id: 8, remark: 'Trojan Alt', tag: 'inbound-8', protocol: 'trojan', port: 8443 },
];

const apiCalls: { path: string; body?: Record<string, unknown> }[] = [];

function HostsResponsiveFixture({ rtl = false }: { rtl?: boolean }) {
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
      <MemoryRouter initialEntries={['/panel/hosts']}>
        <ThemeProvider>
          <HostsPage />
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

function setupHostsStory(theme: 'light' | 'dark' | 'ultra' = 'light') {
  const prevMode = localStorage.getItem('theme-mode');
  const prevDark = localStorage.getItem('dark-mode');
  const prevUltra = localStorage.getItem('isUltraDarkThemeEnabled');
  localStorage.setItem('theme-mode', theme === 'light' ? 'light' : 'dark');
  localStorage.setItem('dark-mode', String(theme !== 'light'));
  localStorage.setItem('isUltraDarkThemeEnabled', String(theme === 'ultra'));

  apiCalls.length = 0;
  let stored = INITIAL_HOSTS.map((h) => ({ ...h }));
  const original = window.fetch;
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, window.location.href);
    const path = url.pathname;
    const body =
      typeof init?.body === 'string' && init.body.startsWith('{')
        ? (JSON.parse(init.body) as Record<string, unknown>)
        : undefined;
    apiCalls.push({ path, body });

    if (path === '/panel/api/hosts/list') return response(stored);
    if (path === '/panel/api/inbounds/options') return response(INBOUND_OPTIONS);
    if (path === '/panel/api/hosts/reorder' && Array.isArray(body?.ids)) {
      const ids = body.ids as string[];
      stored = ids.map((id, sortOrder) => ({
        ...stored.find((h) => h.groupId === id)!,
        sortOrder,
      }));
      return response({});
    }
    if (path === '/panel/api/hosts/bulk/setEnable' && Array.isArray(body?.ids)) {
      const ids = new Set(body.ids as string[]);
      const disabled = !body.enable;
      stored = stored.map((h) => (ids.has(h.groupId) ? { ...h, isDisabled: disabled } : h));
      return response({});
    }
    if (path === '/panel/api/setting/defaultSettings' || path === '/panel/api/setting/all') {
      return response({});
    }
    if (path === '/csrf-token') return response('story-token');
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

function cardOrder(root: HTMLElement) {
  return Array.from(root.querySelectorAll<HTMLElement>('.host-card[data-row-key]')).map((el) =>
    el.getAttribute('data-row-key'),
  );
}

const meta = {
  title: 'Pages/Hosts/Responsive Layout',
  component: HostsResponsiveFixture,
  parameters: {
    a11y: { disable: true },
    viewport: { options: VIEWPORTS },
  },
} satisfies Meta<typeof HostsResponsiveFixture>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Mobile320LongIdentifiersAndInteractions: Story = {
  globals: { viewport: { value: 'mobile320', isRotated: false } },
  beforeEach: () => setupHostsStory('light'),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(LONG_REMARK);

    expect(canvasElement.querySelector('table')).toBeNull();
    const cards = Array.from(canvasElement.querySelectorAll<HTMLElement>('.host-card'));
    expect(cards).toHaveLength(3);

    // Zero document or card horizontal overflow at 320px with long FQDN, IPv6, and unbroken names.
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
    for (const card of cards) {
      expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    }

    // Long remark and first endpoint wrap visibly instead of being clipped by ellipsis.
    const firstEndpointTag = within(cards[0]!).getByText(LONG_FQDN);
    expect(firstEndpointTag.scrollWidth).toBeLessThanOrEqual(firstEndpointTag.clientWidth + 1);
    const ipv6Tag = within(cards[1]!).getByText(IPV6_ENDPOINT);
    expect(ipv6Tag.scrollWidth).toBeLessThanOrEqual(ipv6Tag.clientWidth + 1);

    // Keyboard-accessible +N overflow popover trigger reveals additional endpoints.
    const overflowBtn = canvas.getByRole('button', { name: `Endpoint (+1): ${LONG_REMARK}` });
    overflowBtn.focus();
    await userEvent.keyboard('{Enter}');
    await within(document.body).findByText('eu-secondary-02.example.test:8443');
    await userEvent.keyboard('{Enter}');

    // Select single card -> indeterminate Select all -> bulk enable callback clears selection.
    const selectAll = canvas.getByRole('checkbox', { name: 'Select all' }) as HTMLInputElement;
    await userEvent.click(canvas.getByRole('checkbox', { name: 'Backup IPv6 Edge' }));
    expect(selectAll.indeterminate).toBe(true);
    await userEvent.click(canvas.getByRole('button', { name: 'Disable' }));
    await waitFor(() => {
      expect(
        apiCalls.some(
          (call) =>
            call.path === '/panel/api/hosts/bulk/setEnable' &&
            call.body?.enable === false &&
            Array.isArray(call.body?.ids) &&
            call.body.ids.includes('h2'),
        ),
      ).toBe(true);
    });

    // Boundary Move up disabled on first card; Move down disabled on last card.
    await userEvent.click(canvas.getByRole('button', { name: `more: ${LONG_REMARK}` }));
    const firstUp = await within(document.body).findByRole('menuitem', { name: 'Move up' });
    expect(firstUp.getAttribute('aria-disabled')).toBe('true');
    await userEvent.keyboard('{Escape}');

    await userEvent.click(canvas.getByRole('button', { name: 'more: Disabled Standby' }));
    const lastDown = await within(document.body).findByRole('menuitem', { name: 'Move down' });
    expect(lastDown.getAttribute('aria-disabled')).toBe('true');
    await userEvent.keyboard('{Escape}');

    // Real pointer drag cancel does not persist reorder.
    const handleB = canvas.getByRole('button', { name: 'Drag to reorder Backup IPv6 Edge' });
    const cardARect = cards[0]!.getBoundingClientRect();
    const handleRect = handleB.getBoundingClientRect();
    fireEvent.pointerDown(handleB, {
      pointerId: 11,
      button: 0,
      isPrimary: true,
      pointerType: 'touch',
      clientX: handleRect.left + 4,
      clientY: handleRect.top + 4,
    });
    fireEvent.pointerMove(document, {
      pointerId: 11,
      pointerType: 'touch',
      clientX: cardARect.left + cardARect.width / 2,
      clientY: cardARect.top + 8,
    });
    fireEvent.pointerCancel(document, { pointerId: 11, pointerType: 'touch' });
    expect(apiCalls.filter((c) => c.path === '/panel/api/hosts/reorder')).toHaveLength(0);

    // Real pointer drag-and-drop onto first card persists new order.
    fireEvent.pointerDown(handleB, {
      pointerId: 12,
      button: 0,
      isPrimary: true,
      pointerType: 'touch',
      clientX: handleRect.left + 4,
      clientY: handleRect.top + 4,
    });
    fireEvent.pointerMove(document, {
      pointerId: 12,
      pointerType: 'touch',
      clientX: cardARect.left + cardARect.width / 2,
      clientY: cardARect.top + 8,
    });
    fireEvent.pointerUp(document, {
      pointerId: 12,
      pointerType: 'touch',
      clientX: cardARect.left + cardARect.width / 2,
      clientY: cardARect.top + 8,
    });
    await waitFor(() => expect(cardOrder(canvasElement)).toEqual(['h2', 'h1', 'h3']));
    expect(apiCalls.filter((c) => c.path === '/panel/api/hosts/reorder')).toHaveLength(1);
  },
};

export const Mobile390RTLUltraDark: Story = {
  args: { rtl: true },
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  beforeEach: () => setupHostsStory('ultra'),
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText(LONG_REMARK);
    expect(canvasElement.querySelector('.hosts-page.is-dark.is-ultra')).not.toBeNull();
    expect(canvasElement.querySelector('table')).toBeNull();
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
    for (const card of Array.from(canvasElement.querySelectorAll<HTMLElement>('.host-card'))) {
      expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    }
  },
};

export const Mobile768Breakpoint: Story = {
  globals: { viewport: { value: 'mobile768', isRotated: false } },
  beforeEach: () => setupHostsStory('dark'),
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText(LONG_REMARK);
    expect(canvasElement.querySelector('.hosts-page.is-dark')).not.toBeNull();
    expect(canvasElement.querySelector('table')).toBeNull();
    expect(canvasElement.querySelectorAll('.host-card')).toHaveLength(3);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
  },
};

export const Desktop769LocalTableScroll: Story = {
  globals: { viewport: { value: 'desktop769', isRotated: false } },
  beforeEach: () => setupHostsStory('light'),
  play: async ({ canvasElement }) => {
    await within(canvasElement).findByText(LONG_REMARK);
    expect(canvasElement.querySelector('.host-card')).toBeNull();
    const card = canvasElement.querySelector<HTMLElement>('.hosts-card')!;
    const tableScroll = card.querySelector<HTMLElement>('.ant-table-content')!;
    expect(tableScroll).not.toBeNull();
    await waitFor(() => {
      expect(tableScroll.scrollWidth).toBeGreaterThan(tableScroll.clientWidth);
    });
    expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth + 1);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
  },
};
