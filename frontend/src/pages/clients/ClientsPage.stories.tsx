import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { ConfigProvider } from 'antd';
import i18next from 'i18next';
import { expect, fireEvent, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import { SizeFormatter } from '@/utils';
import faIR from '../../../../internal/web/translation/fa-IR.json';
import ruRU from '../../../../internal/web/translation/ru-RU.json';
import ClientsPage from './ClientsPage';

const api = '/panel/api/clients';
const prefix = 'https://sub.example.test/plain/';
const clients = Array.from({ length: 11 }, (_, i) => ({
  id: i + 1,
  email: `client-${i + 1}@example.test`,
  subId: `s${i + 1}`,
  enable: true,
}));
let copied = '';
const lookedUp: string[][] = [];
const viewedPages: number[] = [];

function Fixture({ width, rtl = false }: { width?: number; rtl?: boolean }) {
  const [query] = useState(() => new QueryClient());
  const content = (
    <QueryClientProvider client={query}>
      <MemoryRouter initialEntries={['/panel/clients']}>
        <ThemeProvider>
          <ClientsPage />
        </ThemeProvider>
      </MemoryRouter>
    </QueryClientProvider>
  );
  return (
    <div
      data-testid="clients-layout-shell"
      dir={rtl ? 'rtl' : 'ltr'}
      style={width ? { width } : undefined}
    >
      {rtl ? <ConfigProvider direction="rtl">{content}</ConfigProvider> : content}
    </div>
  );
}

function response(obj: unknown, success = true) {
  return Promise.resolve(Response.json({ success, msg: '', obj }));
}

const meta = {
  title: 'Pages/Clients/Selected subscription links',
  component: ClientsPage,
  render: () => <Fixture />,
} satisfies Meta<typeof ClientsPage>;
export default meta;
type Story = StoryObj<typeof meta>;

export const CrossPageExport: Story = {
  parameters: { a11y: { context: '.ant-modal' } },
  beforeEach: () => {
    const originalFetch = window.fetch;
    const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
    const originalFilters = localStorage.getItem('clientsFilterState');
    localStorage.removeItem('clientsFilterState');
    copied = '';
    lookedUp.length = 0;
    viewedPages.length = 0;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: async (value: string) => {
          copied = value;
        },
      },
    });
    window.fetch = (input, init) => {
      const url = new URL(input instanceof Request ? input.url : input, location.href);
      if (url.pathname === api + '/list/paged') {
        const page = Number(url.searchParams.get('page') ?? '1');
        const pageSize = Number(url.searchParams.get('pageSize') ?? '10');
        viewedPages.push(page);
        return response({
          items: clients.slice((page - 1) * pageSize, page * pageSize),
          total: clients.length,
          filtered: clients.length,
          page,
          pageSize,
        });
      }
      if (url.pathname === api + '/subLinks/lookup') {
        const { emails } = JSON.parse(String(init?.body)) as { emails: string[] };
        lookedUp.push(emails);
        return response(
          emails.flatMap((email) => {
            const client = clients.find((record) => record.email === email);
            if (!client || client.id === 2) return [];
            return [
              {
                email: client.email,
                id: client.id === 3 ? 99 : client.id,
                subId: client.id === 1 ? 'rotated' : client.subId,
              },
            ];
          }),
        );
      }
      if (url.pathname === '/panel/api/setting/defaultSettings') {
        return response({ subEnable: true, subURI: prefix, pageSize: 10 });
      }
      if (url.pathname === '/panel/api/setting/all') return response({});
      if (url.pathname === '/csrf-token') return response('story-token');
      if (url.pathname.startsWith('/panel/api/')) return response([]);
      return originalFetch(input, init);
    };
    return () => {
      window.fetch = originalFetch;
      if (originalFilters === null) localStorage.removeItem('clientsFilterState');
      else localStorage.setItem('clientsFilterState', originalFilters);
      if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard);
      else Reflect.deleteProperty(navigator, 'clipboard');
    };
  },
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const screen = within(document.body);
    for (const id of [1, 2, 3]) {
      const row = await canvas.findByRole('row', { name: new RegExp(`client-${id}@example.test`) });
      await userEvent.click(
        row.querySelector<HTMLElement>('.ant-table-selection-column input[type="checkbox"]')!,
      );
    }
    await userEvent.click(within(canvas.getByTitle('2')).getByText('2'));
    await waitFor(() => expect(viewedPages).toContain(2));
    const last = await canvas.findByRole('row', { name: /client-11@example.test/ });
    await userEvent.click(
      last.querySelector<HTMLElement>('.ant-table-selection-column input[type="checkbox"]')!,
    );

    await userEvent.click(canvas.getByRole('button', { name: /^more$/i }));
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Sub links' }));
    const dialog = within(await screen.findByRole('dialog'));
    await waitFor(async () => {
      await expect(dialog.getByText(prefix + 'rotated')).toBeVisible();
      await expect(dialog.getByText(prefix + 's11')).toBeVisible();
    });
    await expect(dialog.queryByText(prefix + 's1')).not.toBeInTheDocument();
    await expect(dialog.queryByText(prefix + 's2')).not.toBeInTheDocument();
    await expect(dialog.queryByText(prefix + 's3')).not.toBeInTheDocument();
    await expect(dialog.getByText(/could not verify 2 selected client/i)).toBeVisible();
    await userEvent.click(dialog.getByRole('button', { name: 'Copy all' }));
    await waitFor(() => {
      expect(copied).toBe(
        `client-1@example.test\t${prefix}rotated\nclient-11@example.test\t${prefix}s11`,
      );
    });
    await expect(lookedUp.map((batch) => [...batch].sort())).toEqual([
      [1, 2, 3, 11].map((id) => clients[id - 1]!.email).sort(),
    ]);
  },
};

const NOW = Date.now();
const DAY_MS = 86_400_000;
const WORST_CASE_GROUPS = ['enterprise-production-cluster', 'standard-tier-eu'];
const WORST_CASE_INBOUNDS = [
  { id: 1, tag: 'inbound-443', remark: 'VLESS-Reality-Frankfurt-Primary-Edge', protocol: 'vless' },
  { id: 2, tag: 'inbound-8443', remark: 'Trojan-WS-TLS-Singapore-Backup', protocol: 'trojan' },
  { id: 3, tag: 'inbound-9443', remark: 'Shadowsocks-2022-Tokyo-Relay', protocol: 'shadowsocks' },
  { id: 4, tag: 'inbound-10443', remark: 'Hysteria2-Amsterdam-HighSpeed', protocol: 'hysteria2' },
];
const WORST_CASE_CLIENTS = [
  {
    id: 1,
    email: 'online-active-user.very-long-address@enterprise.example.test',
    subId: 'sub-enterprise-long-identifier-00001',
    comment: 'Primary production workstation with multi-region routing and long notes',
    enable: true,
    group: WORST_CASE_GROUPS[0],
    inboundIds: [1, 2, 3, 4],
    totalGB: 1024 * SizeFormatter.ONE_GB,
    expiryTime: NOW + 25 * DAY_MS,
    traffic: {
      up: 450 * SizeFormatter.ONE_GB,
      down: 549 * SizeFormatter.ONE_GB,
      lastOnline: NOW - 60_000,
    },
  },
  {
    id: 2,
    email: 'depleting-soon-client.account@enterprise.example.test',
    subId: 'sub-expiring-identifier-00002',
    comment: 'Approaching quota and expiry threshold',
    enable: true,
    group: WORST_CASE_GROUPS[1],
    inboundIds: [1, 2, 3],
    totalGB: 100 * SizeFormatter.ONE_GB,
    expiryTime: NOW + 2 * DAY_MS,
    traffic: {
      up: 12 * SizeFormatter.ONE_GB,
      down: 85 * SizeFormatter.ONE_GB,
      lastOnline: NOW - 300_000,
    },
  },
  {
    id: 3,
    email: 'depleted-quota-user@enterprise.example.test',
    subId: 'sub-depleted-00003',
    comment: 'Quota reached',
    enable: true,
    group: WORST_CASE_GROUPS[0],
    inboundIds: [2],
    totalGB: 50 * SizeFormatter.ONE_GB,
    expiryTime: NOW - 3 * DAY_MS,
    traffic: {
      up: 10 * SizeFormatter.ONE_GB,
      down: 40 * SizeFormatter.ONE_GB,
      lastOnline: NOW - DAY_MS,
    },
  },
  {
    id: 4,
    email: 'disabled-unlimited-user@enterprise.example.test',
    subId: 'sub-disabled-00004',
    comment: 'Temporarily paused',
    enable: false,
    group: '',
    inboundIds: [1, 4],
    totalGB: 0,
    expiryTime: 0,
    traffic: {
      up: 2 * SizeFormatter.ONE_GB,
      down: 8 * SizeFormatter.ONE_GB,
      lastOnline: 0,
    },
  },
];

function mockWorstCaseClientsApi(pinned: boolean) {
  const originalFetch = window.fetch;
  const originalFilters = localStorage.getItem('clientsFilterState');
  const originalPinned = localStorage.getItem('sidebar-pinned');
  const originalHidden = localStorage.getItem('clientsHiddenColumns');
  const originalWidths = localStorage.getItem('clientsColumnWidths');
  localStorage.removeItem('clientsFilterState');
  localStorage.removeItem('clientsHiddenColumns');
  localStorage.removeItem('clientsColumnWidths');
  localStorage.setItem('sidebar-pinned', pinned ? 'true' : 'false');

  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, location.href);
    if (url.pathname === api + '/list/paged') {
      return response({
        items: WORST_CASE_CLIENTS,
        total: WORST_CASE_CLIENTS.length,
        filtered: WORST_CASE_CLIENTS.length,
        page: 1,
        pageSize: 25,
        groups: WORST_CASE_GROUPS,
      });
    }
    if (url.pathname === '/panel/api/inbounds/options') {
      return response(WORST_CASE_INBOUNDS);
    }
    if (url.pathname === api + '/onlines') {
      return response([WORST_CASE_CLIENTS[0]!.email]);
    }
    if (url.pathname === '/panel/api/setting/defaultSettings') {
      return response({
        subEnable: true,
        subURI: prefix,
        pageSize: 25,
        expireDiff: 5,
        trafficDiff: 10,
      });
    }
    if (url.pathname === '/panel/api/setting/all') return response({});
    if (url.pathname === '/csrf-token') return response('story-token');
    if (url.pathname.startsWith('/panel/api/')) return response([]);
    return originalFetch(input, init);
  };

  return () => {
    window.fetch = originalFetch;
    if (originalFilters === null) localStorage.removeItem('clientsFilterState');
    else localStorage.setItem('clientsFilterState', originalFilters);
    if (originalPinned === null) localStorage.removeItem('sidebar-pinned');
    else localStorage.setItem('sidebar-pinned', originalPinned);
    if (originalHidden === null) localStorage.removeItem('clientsHiddenColumns');
    else localStorage.setItem('clientsHiddenColumns', originalHidden);
    if (originalWidths === null) localStorage.removeItem('clientsColumnWidths');
    else localStorage.setItem('clientsColumnWidths', originalWidths);
  };
}

async function assertTableFitsWithoutOverflow(canvasElement: HTMLElement) {
  const tableContent = canvasElement.querySelector<HTMLElement>('.ant-table-content');
  expect(tableContent).not.toBeNull();
  const contentRect = tableContent!.getBoundingClientRect();

  // Allow 1px subpixel rounding tolerance across zoom/DPR levels.
  expect(tableContent!.scrollWidth).toBeLessThanOrEqual(tableContent!.clientWidth + 1);

  const headers = Array.from(tableContent!.querySelectorAll<HTMLElement>('thead th'));
  const lastHeader = headers[headers.length - 1];
  expect(lastHeader).toBeDefined();
  const lastHeaderRect = lastHeader!.getBoundingClientRect();
  expect(lastHeaderRect.left).toBeGreaterThanOrEqual(contentRect.left - 1);
  expect(lastHeaderRect.right).toBeLessThanOrEqual(contentRect.right + 1);

  const firstRow = tableContent!.querySelector<HTMLElement>('tbody tr.ant-table-row');
  expect(firstRow).not.toBeNull();
  const actionsCell = firstRow!.querySelector<HTMLElement>('td:nth-child(2)');
  expect(actionsCell).not.toBeNull();
  const actionsCellRect = actionsCell!.getBoundingClientRect();
  const actionButtons = Array.from(
    actionsCell!.querySelectorAll<HTMLElement>('.client-actions-grid button'),
  );
  expect(actionButtons).toHaveLength(7);
  for (const btn of actionButtons) {
    const rect = btn.getBoundingClientRect();
    expect(rect.left).toBeGreaterThanOrEqual(actionsCellRect.left - 1);
    expect(rect.right).toBeLessThanOrEqual(actionsCellRect.right + 1);
  }
  const enableSwitch = actionsCell!.querySelector<HTMLElement>('button[role="switch"]');
  expect(enableSwitch).not.toBeNull();
  const switchRect = enableSwitch!.getBoundingClientRect();
  expect(switchRect.left).toBeGreaterThanOrEqual(actionsCellRect.left - 1);
  expect(switchRect.right).toBeLessThanOrEqual(actionsCellRect.right + 1);

  for (const cell of Array.from(
    firstRow!.querySelectorAll<HTMLElement>(
      'td.client-inbounds-col, td.client-nowrap-col, td.client-status-speed-col',
    ),
  )) {
    const cellRect = cell.getBoundingClientRect();
    expect(cell.scrollWidth).toBeLessThanOrEqual(cell.clientWidth + 1);
    expect(cellRect.right).toBeLessThanOrEqual(contentRect.right + 1);
  }

  for (const cell of Array.from(
    tableContent!.querySelectorAll<HTMLElement>('.client-traffic-cell'),
  )) {
    const used = cell.querySelector<HTMLElement>('.client-traffic-cell-used');
    const bar = cell.querySelector<HTMLElement>('.client-traffic-cell-bar');
    const limit = cell.querySelector<HTMLElement>('.client-traffic-cell-limit');
    expect(used && bar && limit).toBeTruthy();
    const usedRect = used!.getBoundingClientRect();
    const barRect = bar!.getBoundingClientRect();
    const limitRect = limit!.getBoundingClientRect();
    const isRtl = getComputedStyle(cell).direction === 'rtl';
    if (isRtl) {
      expect(barRect.right).toBeLessThanOrEqual(usedRect.left + 1);
      expect(limitRect.right).toBeLessThanOrEqual(barRect.left + 1);
    } else {
      expect(usedRect.right).toBeLessThanOrEqual(barRect.left + 1);
      expect(barRect.right).toBeLessThanOrEqual(limitRect.left + 1);
    }
  }
}

export const DesktopLayoutFit: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockWorstCaseClientsApi(true),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    await expect(canvas.getByText('+3')).toBeVisible();

    // 1920px with pinned 220px sidebar fits all columns including Duration.
    await assertTableFitsWithoutOverflow(canvasElement);

    // Narrow desktop retains horizontal scrolling instead of crushing columns.
    const shell = canvas.getByTestId('clients-layout-shell');
    shell.style.width = '1024px';
    await waitFor(() => {
      const tableContent = canvasElement.querySelector<HTMLElement>('.ant-table-content');
      expect(tableContent!.scrollWidth).toBeGreaterThan(tableContent!.clientWidth);
    });
  },
};

export const DesktopLayoutFitCollapsed1536: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1536} />,
  beforeEach: () => mockWorstCaseClientsApi(false),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    await expect(canvas.getByText('+3')).toBeVisible();
    const sider = canvasElement.querySelector<HTMLElement>('.ant-layout-sider');
    expect(sider?.getBoundingClientRect().width).toBeLessThanOrEqual(80);
    await assertTableFitsWithoutOverflow(canvasElement);
  },
};

// Russian carries the longest Enabled, Online and Duration labels of the panel's languages;
// the lang cookie makes the relative expiry ("через 25 дней") Russian too, as in the panel.
export const DesktopLayoutFitCollapsed1536Russian: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1536} />,
  beforeEach: async () => {
    const cleanupApi = mockWorstCaseClientsApi(false);
    const originalLng = i18next.language;
    const originalCookie = document.cookie.match(/(?:^|; )lang=([^;]*)/)?.[1];
    if (!i18next.hasResourceBundle('ru-RU', 'translation')) {
      i18next.addResourceBundle('ru-RU', 'translation', ruRU, true, true);
    }
    document.cookie = 'lang=ru-RU; path=/';
    await i18next.changeLanguage('ru-RU');
    return async () => {
      await i18next.changeLanguage(originalLng);
      document.cookie = originalCookie
        ? `lang=${originalCookie}; path=/`
        : 'lang=; path=/; max-age=0';
      cleanupApi();
    };
  },
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    await expect(canvas.getByText(/^через \d+ дн/)).toBeVisible();
    await assertTableFitsWithoutOverflow(canvasElement);
  },
};

export const DesktopLayoutFitRTL: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} rtl />,
  beforeEach: async () => {
    const cleanupApi = mockWorstCaseClientsApi(true);
    const originalLng = i18next.language;
    if (!i18next.hasResourceBundle('fa-IR', 'translation')) {
      i18next.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    }
    await i18next.changeLanguage('fa-IR');
    return async () => {
      await i18next.changeLanguage(originalLng);
      cleanupApi();
    };
  },
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    await assertTableFitsWithoutOverflow(canvasElement);
  },
};

export const DesktopColumnResizeAndReflow: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockWorstCaseClientsApi(true),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);

    const inboundsTh = canvasElement.querySelector<HTMLElement>(
      'thead th[data-col-key="inboundIds"]',
    );
    const emailTh = canvasElement.querySelector<HTMLElement>('thead th[data-col-key="email"]');
    expect(inboundsTh && emailTh).toBeTruthy();
    const initialInbounds = inboundsTh!.getBoundingClientRect().width;
    const handle = inboundsTh!.querySelector<HTMLElement>('.col-resize-handle')!;
    const handleRect = handle.getBoundingClientRect();

    handle.dispatchEvent(
      new PointerEvent('pointerdown', {
        bubbles: true,
        button: 0,
        pointerId: 1,
        clientX: handleRect.left + 4,
      }),
    );
    window.dispatchEvent(
      new PointerEvent('pointermove', {
        bubbles: true,
        pointerId: 1,
        clientX: handleRect.left + 84,
      }),
    );
    window.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, pointerId: 1 }));

    await waitFor(() => {
      const saved = JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}');
      expect(Object.keys(saved)).toEqual(['inboundIds']);
      expect(inboundsTh!.getBoundingClientRect().width).toBeGreaterThan(initialInbounds + 50);
    });

    // Narrowing to 1024px scrolls locally inside the table without overflowing the document.
    const shell = canvas.getByTestId('clients-layout-shell');
    shell.style.width = '1024px';
    await waitFor(() => {
      const tableContent = canvasElement.querySelector<HTMLElement>('.ant-table-content')!;
      expect(tableContent.scrollWidth).toBeGreaterThan(tableContent.clientWidth);
    });
    shell.style.width = '1920px';

    await userEvent.click(canvas.getByRole('button', { name: /columns/i }));
    const resetItem = await within(document.body).findByText('Reset column widths');
    await userEvent.click(resetItem);
    await waitFor(() => {
      expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
    });
  },
};

async function assertMinResizeContainment(canvasElement: HTMLElement, rtl: boolean) {
  const dragToMin = (colKey: string, pointerId: number) => {
    const th = canvasElement.querySelector<HTMLElement>(`thead th[data-col-key="${colKey}"]`);
    expect(th).not.toBeNull();
    const handle = th!.querySelector<HTMLElement>('.col-resize-handle')!;
    const rect = handle.getBoundingClientRect();
    const startX = rect.left + rect.width / 2;
    const shrinkDelta = rtl ? 500 : -500;
    handle.dispatchEvent(
      new PointerEvent('pointerdown', { bubbles: true, button: 0, pointerId, clientX: startX }),
    );
    window.dispatchEvent(
      new PointerEvent('pointermove', { bubbles: true, pointerId, clientX: startX + shrinkDelta }),
    );
    window.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, pointerId }));
  };

  dragToMin('actionsEnable', 1);
  dragToMin('traffic', 2);

  await waitFor(() => {
    const saved = JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}');
    expect(saved).toEqual({ actionsEnable: 120, traffic: 244 });
  });

  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(
    document.documentElement.clientWidth + 1,
  );

  const firstRow = canvasElement.querySelector<HTMLElement>('tbody tr.ant-table-row');
  expect(firstRow).not.toBeNull();

  const actionsCell = firstRow!.querySelector<HTMLElement>('td.client-actions-cell');
  expect(actionsCell).not.toBeNull();
  const actionsRect = actionsCell!.getBoundingClientRect();
  const actionButtons = Array.from(
    actionsCell!.querySelectorAll<HTMLElement>('.client-actions-grid button'),
  );
  expect(actionButtons).toHaveLength(7);
  for (const btn of actionButtons) {
    const r = btn.getBoundingClientRect();
    expect(r.left).toBeGreaterThanOrEqual(actionsRect.left - 1);
    expect(r.right).toBeLessThanOrEqual(actionsRect.right + 1);
  }
  const enableSwitch = actionsCell!.querySelector<HTMLElement>('button[role="switch"]');
  expect(enableSwitch).not.toBeNull();
  const switchRect = enableSwitch!.getBoundingClientRect();
  expect(switchRect.left).toBeGreaterThanOrEqual(actionsRect.left - 1);
  expect(switchRect.right).toBeLessThanOrEqual(actionsRect.right + 1);

  const trafficInner = firstRow!.querySelector<HTMLElement>('.client-traffic-cell');
  const trafficCell = trafficInner?.closest<HTMLElement>('td') ?? null;
  expect(trafficInner && trafficCell).toBeTruthy();
  const trafficRect = trafficCell!.getBoundingClientRect();
  const used = trafficInner!.querySelector<HTMLElement>('.client-traffic-cell-used')!;
  const bar = trafficInner!.querySelector<HTMLElement>('.client-traffic-cell-bar')!;
  const limit = trafficInner!.querySelector<HTMLElement>('.client-traffic-cell-limit')!;
  for (const el of [used, bar, limit]) {
    const r = el.getBoundingClientRect();
    expect(r.left).toBeGreaterThanOrEqual(trafficRect.left - 1);
    expect(r.right).toBeLessThanOrEqual(trafficRect.right + 1);
  }
  if (rtl) {
    expect(bar.getBoundingClientRect().right).toBeLessThanOrEqual(
      used.getBoundingClientRect().left + 1,
    );
    expect(limit.getBoundingClientRect().right).toBeLessThanOrEqual(
      bar.getBoundingClientRect().left + 1,
    );
  } else {
    expect(used.getBoundingClientRect().right).toBeLessThanOrEqual(
      bar.getBoundingClientRect().left + 1,
    );
    expect(bar.getBoundingClientRect().right).toBeLessThanOrEqual(
      limit.getBoundingClientRect().left + 1,
    );
  }
}

const DESKTOP_1920_VIEWPORT = {
  desktop1920: { name: 'Desktop 1920', styles: { width: '1920px', height: '960px' } },
};

export const DesktopColumnResizeMinimumContainment: Story = {
  parameters: {
    a11y: { disable: true },
    layout: 'fullscreen',
    viewport: { options: DESKTOP_1920_VIEWPORT },
  },
  globals: { viewport: { value: 'desktop1920', isRotated: false } },
  render: () => <Fixture />,
  beforeEach: () => mockWorstCaseClientsApi(true),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    await assertMinResizeContainment(canvasElement, false);
  },
};

export const DesktopColumnResizeMinimumContainmentRTL: Story = {
  parameters: {
    a11y: { disable: true },
    layout: 'fullscreen',
    viewport: { options: DESKTOP_1920_VIEWPORT },
  },
  globals: { viewport: { value: 'desktop1920', isRotated: false } },
  render: () => <Fixture rtl />,
  beforeEach: async () => {
    const cleanupApi = mockWorstCaseClientsApi(true);
    const originalLng = i18next.language;
    if (!i18next.hasResourceBundle('fa-IR', 'translation')) {
      i18next.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    }
    await i18next.changeLanguage('fa-IR');
    return async () => {
      await i18next.changeLanguage(originalLng);
      cleanupApi();
    };
  },
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    await assertMinResizeContainment(canvasElement, true);
  },
};

export const MobileCloneMenu: Story = {
  parameters: {
    a11y: { context: '.ant-dropdown-menu' },
    layout: 'fullscreen',
    viewport: {
      options: { mobile390: { name: 'Mobile 390', styles: { width: '390px', height: '844px' } } },
    },
  },
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  beforeEach: () => mockWorstCaseClientsApi(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const email = await canvas.findByText(WORST_CASE_CLIENTS[0]!.email);
    const card = email.closest<HTMLElement>('.client-card');
    expect(card).not.toBeNull();
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(window.innerWidth + 1);
    await userEvent.click(within(card!).getByRole('button', { name: /^more$/i }));
    const body = within(canvasElement.ownerDocument.body);
    const clone = await body.findByRole('menuitem', { name: 'Clone' });
    await waitFor(() => expect(clone).toBeVisible());
  },
};

const detailRequests: { email: string; release: () => void }[] = [];
const detailEmails = () => detailRequests.map((request) => request.email);
const [ACTIVE, EXPIRING, DEPLETED, DISABLED] = WORST_CASE_CLIENTS.map((client) => client.email) as [
  string,
  string,
  string,
  string,
];

// Detail requests stay pending until the play releases them, so the order the
// server answers in is the test's to choose.
function mockRowClickApi(mobile: boolean, hiddenColumns: string[] = []) {
  const cleanupApi = mockWorstCaseClientsApi(true);
  localStorage.setItem('clientsHiddenColumns', JSON.stringify(hiddenColumns));
  detailRequests.length = 0;
  const listFetch = window.fetch;
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, location.href);
    if (!url.pathname.startsWith(api + '/get/')) return listFetch(input, init);
    const email = decodeURIComponent(url.pathname.slice((api + '/get/').length));
    const client = WORST_CASE_CLIENTS.find((record) => record.email === email)!;
    return new Promise((resolve) => {
      detailRequests.push({
        email,
        release: () =>
          resolve(
            Response.json({
              success: true,
              msg: '',
              obj: { client, inboundIds: client.inboundIds, tunnelAllowedIPs: {} },
            }),
          ),
      });
    });
  };
  const originalMatchMedia = window.matchMedia;
  window.matchMedia = (query) => {
    const list = originalMatchMedia.call(window, query);
    if (query !== '(max-width: 768px)') return list;
    return Object.defineProperty(list, 'matches', { value: mobile });
  };
  return () => {
    window.matchMedia = originalMatchMedia;
    cleanupApi();
  };
}

function releaseDetail(email: string) {
  for (const request of detailRequests.filter((pending) => pending.email === email)) {
    request.release();
  }
}

// A stale answer that is wrongly applied lands within a render or two; this
// gives it that time before the play asserts it did not.
const settle = () => new Promise((resolve) => setTimeout(resolve, 200));

const dialogTitles = () =>
  Array.from(document.querySelectorAll<HTMLElement>('.ant-modal-wrap'))
    .filter((wrap) => getComputedStyle(wrap).display !== 'none')
    .map(
      (wrap) => wrap.querySelector('.ant-modal-title, .ant-modal-confirm-title')?.textContent ?? '',
    );

async function expectOnlyDialog(title: string) {
  await waitFor(() => expect(dialogTitles()).toEqual([title]));
}

async function closeDialogs() {
  for (const close of Array.from(document.querySelectorAll<HTMLElement>('.ant-modal-close'))) {
    close.click();
  }
  await waitFor(() => expect(dialogTitles()).toEqual([]));
}

const infoTitle = (email: string) => `Client Information — ${email}`;

export const DesktopRowClickOpensTheClickedClient: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const rowOf = (email: string) => canvas.getByRole('row', { name: new RegExp(email) });
    await canvas.findByText(ACTIVE);

    await userEvent.click(canvas.getByText(ACTIVE));
    await expect(detailEmails()).toEqual([ACTIVE]);
    releaseDetail(ACTIVE);
    await expectOnlyDialog(infoTitle(ACTIVE));
    await closeDialogs();

    await userEvent.click(
      within(rowOf(EXPIRING)).getByRole('button', { name: 'Client Information' }),
    );
    await expect(detailEmails()).toEqual([ACTIVE, EXPIRING]);
    releaseDetail(EXPIRING);
    await expectOnlyDialog(infoTitle(EXPIRING));
    await closeDialogs();

    const row = rowOf(ACTIVE);
    await userEvent.click(
      row.querySelector<HTMLElement>('.ant-table-selection-column input[type="checkbox"]')!,
    );
    await userEvent.click(row.querySelector<HTMLElement>('.ant-table-selection-column')!);
    await userEvent.click(row.querySelector<HTMLElement>('.client-traffic-cell')!);
    await userEvent.click(within(row).getByText('+3'));
    await userEvent.click(
      await within(document.body).findByText('Shadowsocks-2022-Tokyo-Relay', {
        selector: '.ant-popover *',
      }),
    );
    await userEvent.click(within(row).getByRole('button', { name: WORST_CASE_GROUPS[0] }));
    await expect(detailEmails()).toEqual([ACTIVE, EXPIRING]);

    // The enable switch reads the full record too, then saves it without the info.
    await userEvent.click(within(rowOf(ACTIVE)).getByRole('switch'));
    await waitFor(() => expect(detailEmails()).toEqual([ACTIVE, EXPIRING, ACTIVE]));
    releaseDetail(ACTIVE);
    await settle();
    await expect(dialogTitles()).toEqual([]);
  },
};

export const DesktopRowClickKeepsSelectingText: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(ACTIVE);
    const selection = document.getSelection()!;

    selection.selectAllChildren(canvas.getByText(ACTIVE));
    fireEvent.click(canvas.getByText(ACTIVE));
    await expect(detailEmails()).toEqual([]);

    selection.selectAllChildren(canvas.getByText(EXPIRING));
    fireEvent.click(canvas.getByText(ACTIVE));
    await expect(detailEmails()).toEqual([ACTIVE]);
    selection.removeAllRanges();
  },
};

export const DesktopOnlyTheLatestDetailRequestIsShown: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const rowOf = (email: string) => canvas.getByRole('row', { name: new RegExp(email) });
    await canvas.findByText(ACTIVE);

    await userEvent.click(canvas.getByText(ACTIVE));
    await userEvent.click(canvas.getByText(EXPIRING));
    releaseDetail(EXPIRING);
    await expectOnlyDialog(infoTitle(EXPIRING));
    releaseDetail(ACTIVE);
    await settle();
    await expect(dialogTitles()).toEqual([infoTitle(EXPIRING)]);
    await closeDialogs();

    detailRequests.length = 0;
    await userEvent.click(canvas.getByText(DEPLETED));
    await userEvent.click(within(rowOf(DEPLETED)).getByRole('button', { name: 'QR Code' }));
    await expect(detailEmails()).toEqual([DEPLETED]);
    releaseDetail(DEPLETED);
    await expectOnlyDialog(`QR Code — ${DEPLETED}`);
    await closeDialogs();

    await userEvent.click(canvas.getByText(ACTIVE));
    await userEvent.click(within(rowOf(DISABLED)).getByRole('button', { name: 'QR Code' }));
    releaseDetail(DISABLED);
    await expectOnlyDialog(`QR Code — ${DISABLED}`);
    releaseDetail(ACTIVE);
    await settle();
    await expect(dialogTitles()).toEqual([`QR Code — ${DISABLED}`]);
    await closeDialogs();

    await userEvent.click(canvas.getByText(EXPIRING));
    await userEvent.click(canvas.getByRole('button', { name: 'Add Clients' }));
    await expectOnlyDialog('Add Client');
    releaseDetail(EXPIRING);
    await settle();
    await expect(dialogTitles()).toEqual(['Add Client']);
  },
};

export const DesktopConfirmationsDropAPendingDetail: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const screen = within(document.body);
    const rowOf = (email: string) => canvas.getByRole('row', { name: new RegExp(email) });
    await canvas.findByText(ACTIVE);

    await userEvent.click(canvas.getByText(ACTIVE));
    await userEvent.click(within(rowOf(EXPIRING)).getByRole('button', { name: /reset traffic/i }));
    await expectOnlyDialog(`Reset Traffic — ${EXPIRING}`);
    releaseDetail(ACTIVE);
    await settle();
    await expect(dialogTitles()).toEqual([`Reset Traffic — ${EXPIRING}`]);
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(dialogTitles()).toEqual([]));
    await settle();
    await expect(dialogTitles()).toEqual([]);

    await userEvent.click(canvas.getByText(DEPLETED));
    await userEvent.click(within(rowOf(DEPLETED)).getByRole('button', { name: 'Delete' }));
    const confirm = await screen.findByRole('dialog');
    await userEvent.click(within(confirm).getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(dialogTitles()).toEqual([]));
    releaseDetail(DEPLETED);
    await settle();
    await expect(dialogTitles()).toEqual([]);
  },
};

export const DesktopToolbarDialogsDropAPendingDetail: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const screen = within(document.body);
    const rowOf = (email: string) => canvas.getByRole('row', { name: new RegExp(email) });
    await canvas.findByText(ACTIVE);
    const toolbar = within(canvasElement.querySelector<HTMLElement>('.card-toolbar')!);
    // The info modal mounts lazily; opening it once keeps a late open inside settle().
    await userEvent.click(canvas.getByText(ACTIVE));
    releaseDetail(ACTIVE);
    await expectOnlyDialog(infoTitle(ACTIVE));
    await closeDialogs();
    await userEvent.click(
      rowOf(ACTIVE).querySelector<HTMLElement>(
        '.ant-table-selection-column input[type="checkbox"]',
      )!,
    );

    await userEvent.click(canvas.getByText(EXPIRING));
    await userEvent.click(toolbar.getByRole('button', { name: /^more$/i }));
    await userEvent.click(await screen.findByRole('menuitem', { name: /attach/i }));
    await expectOnlyDialog('Attach 1 client(s) to inbound(s)');
    releaseDetail(EXPIRING);
    await settle();
    await expect(dialogTitles()).toEqual(['Attach 1 client(s) to inbound(s)']);
    await closeDialogs();

    await userEvent.click(canvas.getByText(DEPLETED));
    await userEvent.click(toolbar.getByRole('button', { name: 'Delete' }));
    await expectOnlyDialog('Delete 1 clients?');
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(dialogTitles()).toEqual([]));
    releaseDetail(DEPLETED);
    await settle();
    await expect(dialogTitles()).toEqual([]);
  },
};

export const DesktopInfoStaysKeyboardReachableWithActionsHidden: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false, ['actionsEnable']),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    await canvas.findByText(ACTIVE);
    const row = canvas.getByRole('row', { name: new RegExp(ACTIVE) });
    within(row).getByRole('button', { name: 'Client Information' }).focus();
    await userEvent.keyboard('{Enter}');
    await expect(detailEmails()).toEqual([ACTIVE]);
    releaseDetail(ACTIVE);
    await expectOnlyDialog(infoTitle(ACTIVE));
  },
};

// With Actions hidden the email shares its line with the info button; both must stay
// inside the Client cell on a narrow desktop in either direction.
async function expectEmailAndInfoInsideTheirCells(canvasElement: HTMLElement) {
  const canvas = within(canvasElement);
  await canvas.findByText(ACTIVE);
  const shell = canvas.getByTestId('clients-layout-shell');
  shell.style.width = '1280px';
  await new Promise(requestAnimationFrame);
  const lines = Array.from(canvasElement.querySelectorAll<HTMLElement>('.email-line'));
  await expect(lines).toHaveLength(WORST_CASE_CLIENTS.length);
  for (const line of lines) {
    const cell = line.closest('td')!.getBoundingClientRect();
    const email = line.querySelector<HTMLElement>('.email')!;
    const info = within(line).getByRole('button', { name: i18next.t('pages.clients.clientInfo') });
    for (const box of [email.getBoundingClientRect(), info.getBoundingClientRect()]) {
      await expect(box.left).toBeGreaterThanOrEqual(cell.left - 1);
      await expect(box.right).toBeLessThanOrEqual(cell.right + 1);
    }
    await expect(info.getBoundingClientRect().width).toBe(20);
  }
}

export const DesktopNarrowEmailAndInfoStayInTheirCell: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} />,
  beforeEach: () => mockRowClickApi(false, ['actionsEnable']),
  play: async ({ canvasElement }) => expectEmailAndInfoInsideTheirCells(canvasElement),
};

export const DesktopNarrowEmailAndInfoStayInTheirCellRTL: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={1920} rtl />,
  beforeEach: async () => {
    const cleanupApi = mockRowClickApi(false, ['actionsEnable']);
    const originalLng = i18next.language;
    if (!i18next.hasResourceBundle('fa-IR', 'translation')) {
      i18next.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    }
    await i18next.changeLanguage('fa-IR');
    return async () => {
      await i18next.changeLanguage(originalLng);
      cleanupApi();
    };
  },
  play: async ({ canvasElement }) => {
    await expectEmailAndInfoInsideTheirCells(canvasElement);
    const table = canvasElement.querySelector<HTMLElement>('.ant-table')!;
    await expect(getComputedStyle(table).direction).toBe('rtl');
  },
};

export const MobileCardClickOpensTheClickedClient: Story = {
  parameters: { a11y: { disable: true } },
  render: () => <Fixture width={390} />,
  beforeEach: () => mockRowClickApi(true),
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const screen = within(document.body);
    const cardOf = (email: string) => canvas.getByText(email).closest<HTMLElement>('.client-card')!;
    await canvas.findByText(ACTIVE);

    await userEvent.click(within(cardOf(ACTIVE)).getByText(WORST_CASE_CLIENTS[0]!.comment));
    await expect(detailEmails()).toEqual([ACTIVE]);
    releaseDetail(ACTIVE);
    await expectOnlyDialog(infoTitle(ACTIVE));
    await closeDialogs();

    await userEvent.click(
      within(cardOf(EXPIRING)).getByRole('button', { name: 'Client Information' }),
    );
    await expect(detailEmails()).toEqual([ACTIVE, EXPIRING]);
    releaseDetail(EXPIRING);
    await expectOnlyDialog(infoTitle(EXPIRING));
    await closeDialogs();

    const card = cardOf(ACTIVE);
    await userEvent.click(within(card).getByRole('checkbox'));
    await userEvent.click(card.querySelector<HTMLElement>('.client-traffic-cell')!);
    await expect(detailEmails()).toEqual([ACTIVE, EXPIRING]);

    await userEvent.click(within(cardOf(ACTIVE)).getByRole('button', { name: /^more$/i }));
    await userEvent.click(await screen.findByRole('menuitem', { name: /QR Code/ }));
    releaseDetail(ACTIVE);
    await expectOnlyDialog(`QR Code — ${ACTIVE}`);
    await settle();
    await expect(dialogTitles()).toEqual([`QR Code — ${ACTIVE}`]);
    await closeDialogs();

    await userEvent.click(within(cardOf(ACTIVE)).getByRole('button', { name: /^more$/i }));
    await userEvent.click(await screen.findByRole('menuitem', { name: /Edit/ }));
    releaseDetail(ACTIVE);
    await expectOnlyDialog('Edit Client');
    await settle();
    await expect(dialogTitles()).toEqual(['Edit Client']);
    await closeDialogs();

    const requestsBeforeDelete = detailEmails().length;
    await userEvent.click(within(cardOf(ACTIVE)).getByRole('button', { name: /^more$/i }));
    await userEvent.click(await screen.findByRole('menuitem', { name: /Delete/ }));
    await screen.findByRole('button', { name: 'Cancel' });
    await expect(detailEmails()).toHaveLength(requestsBeforeDelete);
    await expect(dialogTitles().some((title) => title.startsWith('Client Information'))).toBe(
      false,
    );
  },
};
