import { useMemo } from 'react';
import { MemoryRouter } from 'react-router';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fireEvent, waitFor, within } from 'storybook/test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ConfigProvider } from 'antd';
import i18next from 'i18next';
import faIR from '../../../../../internal/web/translation/fa-IR.json';

import type { NodeRecord } from '@/api/queries/useNodesQuery';
import InboundList from './InboundList';
import { INBOUND_COLUMN_SIZING } from './useInboundColumnWidths';
import type { ClientCountEntry, DBInboundRecord } from './types';

const SAMPLE_INBOUNDS: DBInboundRecord[] = [
  {
    id: 1,
    enable: true,
    remark: 'NL N1 • Primary XHTTP Reality',
    subSortIndex: 1,
    port: 443,
    protocol: 'vless',
    up: 145 * 1024 ** 3,
    down: 1130 * 1024 ** 3,
    total: 0,
    expiryTime: 0,
    _expiryTime: null,
    nodeId: 1,
    settings: {},
    streamSettings: { network: 'xhttp', security: 'reality' },
  },
  {
    id: 2,
    enable: false,
    remark: 'DE D1 • Frankfurt Backup',
    subSortIndex: 2,
    port: 8443,
    protocol: 'trojan',
    up: 32 * 1024 ** 3,
    down: 240 * 1024 ** 3,
    total: 500 * 1024 ** 3,
    expiryTime: Date.now() + 30 * 86400 * 1000,
    _expiryTime: null,
    nodeId: null,
    settings: {},
    streamSettings: { network: 'tcp', security: 'tls' },
  },
];

const SAMPLE_NODES = new Map<number, NodeRecord>([
  [1, { id: 1, name: 'NL-Edge-01', status: 'online' } as NodeRecord],
]);

const SAMPLE_COUNTS: Record<number, ClientCountEntry> = {
  1: {
    clients: 12,
    active: ['a@test.io', 'b@test.io'],
    deactive: ['c@test.io'],
    depleted: [],
    expiring: [],
    online: ['a@test.io'],
  },
  2: {
    clients: 4,
    active: ['d@test.io'],
    deactive: [],
    depleted: [],
    expiring: [],
    online: [],
  },
};

function Fixture({ rtl = false }: { rtl?: boolean }) {
  const queryClient = useMemo(
    () =>
      new QueryClient({
        defaultOptions: { queries: { retry: false } },
      }),
    [],
  );

  return (
    <QueryClientProvider client={queryClient}>
      <ConfigProvider direction={rtl ? 'rtl' : 'ltr'}>
        <MemoryRouter>
          <div className="inbounds-page" dir={rtl ? 'rtl' : 'ltr'}>
            <InboundList
              dbInbounds={SAMPLE_INBOUNDS}
              clientCount={SAMPLE_COUNTS}
              clientCountsPending={false}
              onlineClients={['a@test.io']}
              lastOnlineMap={{}}
              inboundSpeed={{ 1: { up: 184320, down: 2457600 } }}
              expireDiff={0}
              trafficDiff={0}
              pageSize={25}
              isMobile={false}
              subEnable={false}
              nodesById={SAMPLE_NODES}
              hasActiveNode
              hosts={[]}
              onAddInbound={() => {}}
              onGeneralAction={() => {}}
              onRowAction={() => {}}
              onBulkDelete={async () => true}
            />
          </div>
        </MemoryRouter>
      </ConfigProvider>
    </QueryClientProvider>
  );
}

const meta: Meta = {
  title: 'Pages/Inbounds/InboundList',
  parameters: { layout: 'fullscreen' },
};

export default meta;
type Story = StoryObj;

async function dragColumnToMinimum(canvasElement: HTMLElement, colKey: string, rtl: boolean) {
  const th = canvasElement.querySelector<HTMLTableCellElement>(`th[data-col-key="${colKey}"]`);
  expect(th).not.toBeNull();
  const handle = th!.querySelector<HTMLButtonElement>('.col-resize-handle');
  expect(handle).not.toBeNull();

  const startX = 500;
  const endX = rtl ? startX + 800 : startX - 800;
  fireEvent.pointerDown(handle!, { button: 0, pointerId: 1, clientX: startX });
  fireEvent.pointerMove(window, { pointerId: 1, clientX: endX });
  fireEvent.pointerUp(window, { pointerId: 1 });
}

async function assertMinResizeContainment(canvasElement: HTMLElement, rtl: boolean) {
  await dragColumnToMinimum(canvasElement, 'action', rtl);
  await dragColumnToMinimum(canvasElement, 'traffic', rtl);
  await dragColumnToMinimum(canvasElement, 'speed', rtl);
  await dragColumnToMinimum(canvasElement, 'expiryTime', rtl);

  await waitFor(() => {
    const saved = JSON.parse(localStorage.getItem('inboundsColumnWidths') || '{}') as Record<
      string,
      number
    >;
    expect(saved.action).toBe(INBOUND_COLUMN_SIZING.action.minWidth);
    expect(saved.traffic).toBe(INBOUND_COLUMN_SIZING.traffic.minWidth);
    expect(saved.speed).toBe(INBOUND_COLUMN_SIZING.speed.minWidth);
    expect(saved.expiryTime).toBe(INBOUND_COLUMN_SIZING.expiryTime.minWidth);
  });

  const rows = Array.from(
    canvasElement.querySelectorAll<HTMLTableRowElement>('tbody tr.ant-table-row'),
  );
  expect(rows.length).toBeGreaterThan(0);

  for (const row of rows) {
    const actionsInner = row.querySelector<HTMLElement>('.inbound-row-actions');
    const actionsTd = actionsInner?.closest('td');
    expect(actionsTd).toBeTruthy();
    const actionsRect = actionsTd!.getBoundingClientRect();
    for (const control of actionsInner!.querySelectorAll<HTMLElement>('button')) {
      const r = control.getBoundingClientRect();
      expect(r.left).toBeGreaterThanOrEqual(actionsRect.left - 1);
      expect(r.right).toBeLessThanOrEqual(actionsRect.right + 1);
    }

    const trafficTag = row.querySelector<HTMLElement>('.inbound-traffic-tag');
    const trafficTd = trafficTag?.closest('td');
    expect(trafficTd).not.toBeNull();
    const trafficRect = trafficTd!.getBoundingClientRect();
    const trafficTagRect = trafficTag!.getBoundingClientRect();
    expect(trafficTagRect.left).toBeGreaterThanOrEqual(trafficRect.left - 1);
    expect(trafficTagRect.right).toBeLessThanOrEqual(trafficRect.right + 1);

    const speedEl =
      row.querySelector<HTMLElement>('.inbound-speed-stack') ??
      row.querySelector<HTMLElement>('.inbound-speed-idle');
    const speedTd = speedEl?.closest('td');
    expect(speedTd).not.toBeNull();
    const speedRect = speedTd!.getBoundingClientRect();
    const speedElRect = speedEl!.getBoundingClientRect();
    expect(speedElRect.left).toBeGreaterThanOrEqual(speedRect.left - 1);
    expect(speedElRect.right).toBeLessThanOrEqual(speedRect.right + 1);

    const expiryTag = row.querySelector<HTMLElement>('.inbound-inline-tag');
    const expiryTd = expiryTag?.closest('td');
    expect(expiryTd).not.toBeNull();
    const expiryRect = expiryTd!.getBoundingClientRect();
    const expiryTagRect = expiryTag!.getBoundingClientRect();
    expect(expiryTagRect.left).toBeGreaterThanOrEqual(expiryRect.left - 1);
    expect(expiryTagRect.right).toBeLessThanOrEqual(expiryRect.right + 1);
  }

  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(
    document.documentElement.clientWidth + 1,
  );
}

const DESKTOP_1920_VIEWPORT = {
  desktop1920: { name: 'Desktop 1920', styles: { width: '1920px', height: '960px' } },
};

const NARROW_1024_VIEWPORT = {
  desktop1024: { name: 'Desktop 1024', styles: { width: '1024px', height: '768px' } },
};

export const DesktopColumnResizeMinimumContainment: Story = {
  parameters: {
    a11y: { disable: true },
    layout: 'fullscreen',
    viewport: { options: DESKTOP_1920_VIEWPORT },
  },
  globals: { viewport: { value: 'desktop1920', isRotated: false } },
  beforeEach: () => {
    localStorage.removeItem('inboundsColumnWidths');
  },
  render: () => <Fixture />,
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText('NL N1 • Primary XHTTP Reality');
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
  beforeEach: async () => {
    localStorage.removeItem('inboundsColumnWidths');
    const originalLng = i18next.language;
    if (!i18next.hasResourceBundle('fa-IR', 'translation')) {
      i18next.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    }
    await i18next.changeLanguage('fa-IR');
    return async () => {
      await i18next.changeLanguage(originalLng);
    };
  },
  render: () => <Fixture rtl />,
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText('NL N1 • Primary XHTTP Reality');
    await assertMinResizeContainment(canvasElement, true);
  },
};

export const NarrowDesktopLocalScroll: Story = {
  parameters: {
    a11y: { disable: true },
    layout: 'fullscreen',
    viewport: { options: NARROW_1024_VIEWPORT },
  },
  globals: { viewport: { value: 'desktop1024', isRotated: false } },
  beforeEach: () => {
    localStorage.removeItem('inboundsColumnWidths');
  },
  render: () => <Fixture />,
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await canvas.findByText('NL N1 • Primary XHTTP Reality');
    const content = canvasElement.querySelector<HTMLElement>('.ant-table-content');
    expect(content).not.toBeNull();
    expect(content!.scrollWidth).toBeGreaterThan(content!.clientWidth);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(
      document.documentElement.clientWidth + 1,
    );
  },
};
