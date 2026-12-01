import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, within } from 'storybook/test';
import { ConfigProvider } from 'antd';
import { useState } from 'react';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import type { NodeRecord } from '@/schemas/node';
import NodeList from './NodeList';

const counts = {
  clientCount: 7100,
  inboundCount: 40,
  activeCount: 6050,
  disabledCount: 50,
  depletedCount: 1000,
  onlineCount: 210,
};
const noop = () => {};

function Fixture({ compact, rtl }: { compact?: boolean; rtl?: boolean }) {
  const [selectedIds, setSelectedIds] = useState<number[]>([]);
  const { isMobile } = useMediaQuery(1080);
  const [now] = useState(Date.now);
  const nodes: NodeRecord[] = [
    {
      id: 1,
      name: 'Finland edge',
      status: 'online',
      enable: true,
      xrayVersion: '26.1.1',
      panelVersion: '3.12.0',
      latencyMs: 42,
      lastHeartbeat: Math.floor(now / 1000) - 2,
      scheme: 'https',
      address: '2001:db8::3',
      port: 2053,
      basePath: '/edge/',
      telemetry: {
        sampledAt: now,
        cpuPct: 0,
        logicalCores: 8,
        memUsedBytes: 4 * 2 ** 30,
        memTotalBytes: 16 * 2 ** 30,
        netUp: 1024,
        netDown: 2048,
        tcpCount: 0,
        udpCount: 21,
        load1: 0.25,
        load5: 0.15,
        load15: 0.1,
        uptimeSecs: 5000,
      },
      clientCount: 3077,
      onlineCount: 31,
      onlineTotalCount: 53,
    },
    {
      id: 2,
      name: 'Frankfurt',
      status: 'online',
      enable: true,
      panelVersion: '3.13.0',
      scheme: 'https',
      address: 'frankfurt-with-a-very-long-hostname.example.test',
      port: 443,
      telemetry: { sampledAt: now, cpuPct: 40, logicalCores: 4, tcpCount: 4, load1: 0.75 },
    },
    {
      id: 3,
      name: 'This-is-an-intentionally-long-node-name-without-spaces',
      status: 'offline',
      enable: true,
      lastError: 'Remote panel did not respond',
    },
    {
      id: 4,
      name: 'Standby',
      status: 'online',
      enable: false,
      telemetry: { sampledAt: now, cpuPct: 100, tcpCount: 9 },
    },
  ];
  return (
    <ConfigProvider direction={rtl ? 'rtl' : 'ltr'}>
      <div dir={rtl ? 'rtl' : 'ltr'} className="nodes-story">
        <NodeList
          nodes={nodes}
          isMobile={compact ?? isMobile}
          selectedIds={selectedIds}
          onSelectionChange={setSelectedIds}
          master={{
            counts: {
              inboundCount: 8,
              clientCount: 2200,
              activeCount: 1860,
              disabledCount: 50,
              depletedCount: 290,
              onlineCount: 80,
            },
            panelVersion: '3.13.0',
            xrayVersion: '26.1.1',
            xrayState: 'running',
            telemetry: {
              sampledAt: now,
              cpuPct: 20,
              logicalCores: 4,
              memUsedBytes: 2 * 2 ** 30,
              memTotalBytes: 8 * 2 ** 30,
              netUp: 1024,
              netDown: 2048,
              tcpCount: 10,
              udpCount: 5,
              load1: 0.5,
              load5: 0.3,
              load15: 0.15,
              uptimeSecs: 91000,
            },
          }}
          fleet={counts}
          latestVersion="3.13.0"
          onAdd={noop}
          onMtls={noop}
          onEdit={noop}
          onDelete={noop}
          onProbe={noop}
          onToggleEnable={noop}
          onUpdateNode={noop}
          onUpdateSelected={noop}
          onRestart={noop}
        />
      </div>
    </ConfigProvider>
  );
}

const meta = { title: 'Nodes/Fleet Monitoring', component: Fixture } satisfies Meta<typeof Fixture>;
export default meta;
type Story = StoryObj<typeof meta>;

export const Desktop: Story = {
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const row = canvas.getByRole('row', { name: /All nodes/ });
    await expect(within(row).getByText('3/5 reporting')).toBeVisible();
    await expect(within(row).getByText('20.0%')).toBeVisible();
    await expect(within(row).queryByRole('checkbox')).toBeNull();
    await expect(
      within(canvas.getByRole('row', { name: /This panel/ })).queryByRole('switch'),
    ).toBeNull();
    const edge = canvas.getByRole('row', { name: /Finland edge/ });
    const link = within(edge).getByRole('link', { name: 'Open' });
    await expect(link).toHaveAttribute('href', 'https://[2001:db8::3]:2053/edge/');
    await expect(link).toHaveAttribute('rel', 'noopener noreferrer');
    const status = within(edge).getByRole('button', { name: 'Online' });
    await userEvent.click(status);
    await expect(
      await within(canvasElement.ownerDocument.body).findByText(/Latency · 42 ms/),
    ).toBeVisible();
    const input = canvas.getByRole('searchbox', { name: 'Search' });
    await userEvent.click(input);
    for (const viewport of [1280, 1440, 1664, 1920]) {
      const container = canvas.getByRole('region', { name: 'Nodes' });
      container.style.width = `${viewport - 260}px`;
      const table = container.querySelector('.ant-table-content') as HTMLElement;
      await expect(table.scrollWidth).toBeLessThanOrEqual(table.clientWidth + 1);
      container.style.width = '';
    }
    await userEvent.type(input, 'Frankfurt');
    await expect(canvas.queryByText('Finland edge')).toBeNull();
    await expect(canvas.getByText('3/5 reporting')).toBeVisible();
    await userEvent.clear(input);
  },
};

export const Mobile: Story = { args: { compact: true } };
export const RTL: Story = { args: { rtl: true }, globals: { theme: 'light' } };
