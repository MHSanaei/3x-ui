import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fireEvent, waitFor, within } from 'storybook/test';
import i18next from 'i18next';
import esES from '../../../../internal/web/translation/es-ES.json';
import ruRU from '../../../../internal/web/translation/ru-RU.json';
import { ConfigProvider } from 'antd';
import { useState } from 'react';
import type { NodeRecord } from '@/schemas/node';
import NodeList from './NodeList';
import NodeSummary from './NodeSummary';

const counts = {
  clientCount: 7100,
  inboundCount: 40,
  activeCount: 6050,
  disabledCount: 50,
  depletedCount: 1000,
  onlineCount: 210,
};
const noop = () => {};
// What the app leaves the list: the pinned sidebar, the content padding and a classic scrollbar.
const APP_CHROME = 220 + 2 * 24 + 17;

const inLanguage = (language: string, translation: object) => async () => {
  const original = i18next.language;
  i18next.addResourceBundle(language, 'translation', translation);
  await i18next.changeLanguage(language);
  return async () => {
    await i18next.changeLanguage(original);
  };
};

// Waits the list out: antd leaves its listbox unnamed, so a scan during the closing animation fails.
async function chooseStatusFilter(doc: Document, label: string) {
  const option = Array.from(doc.querySelectorAll('.ant-select-item-option')).find(
    (item) => !item.closest('.ant-select-dropdown-hidden') && item.textContent?.trim() === label,
  );
  if (!option) throw new Error(`status filter option not found: ${label}`);
  fireEvent.click(option);
  await waitFor(() =>
    expect(doc.querySelector('.ant-select-dropdown:not(.ant-select-dropdown-hidden)')).toBeNull(),
  );
}

function Fixture({ rtl, heldBack }: { rtl?: boolean; heldBack?: boolean }) {
  const [selectedIds, setSelectedIds] = useState<number[]>([]);
  const [now] = useState(Date.now);
  const nodes: NodeRecord[] = [
    {
      id: 1,
      name: 'Finland edge',
      status: 'online',
      enable: true,
      configDirty: false,
      xrayState: 'running',
      xrayVersion: '26.1.1',
      panelVersion: '3.12.0',
      latencyMs: 42,
      lastHeartbeat: Math.floor(now / 1000) - 125,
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
      ...(heldBack && {
        xrayState: 'running',
        xrayError: 'config refused: port 8443 is in use',
        configDirty: true,
      }),
      panelVersion: '3.13.0',
      scheme: 'https',
      address: 'frankfurt-with-a-very-long-hostname.example.test',
      port: 443,
      telemetry: {
        sampledAt: now,
        cpuPct: 40,
        logicalCores: 4,
        tcpCount: 4,
        load1: 0.75,
        uptimeSecs: 1,
      },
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
      configDirty: true,
      telemetry: { sampledAt: now, cpuPct: 100, tcpCount: 9 },
    },
  ];
  return (
    <ConfigProvider direction={rtl ? 'rtl' : 'ltr'}>
      <div dir={rtl ? 'rtl' : 'ltr'} className="nodes-story">
        <NodeSummary nodes={nodes} fleet={counts} nodesUpdatedAt={now} />
        <NodeList
          nodes={nodes}
          selectedIds={selectedIds}
          onSelectionChange={setSelectedIds}
          latestVersions={{ stable: '3.13.0' }}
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
    await expect(canvas.getByText('7,100')).toBeVisible();
    await expect(canvas.getByRole('img', { name: '210 Online' })).toBeVisible();
    const standby = canvas.getByRole('row', { name: /Standby/ });
    await expect(canvas.queryByRole('columnheader', { name: 'Configuration' })).toBeNull();
    await expect(within(standby).queryByText('Config sync paused')).toBeNull();
    const statusButton = within(standby).getByRole('button', {
      name: 'Disabled',
      description: /Config sync paused.*Configuration is waiting to sync/,
    });
    statusButton.focus();
    await userEvent.tab({ shift: true });
    await userEvent.tab();
    await expect(statusButton).toHaveFocus();
    const pausedTooltip = await within(canvasElement.ownerDocument.body).findByRole('tooltip', {
      name: /Config sync paused/,
    });
    await expect(pausedTooltip).toHaveTextContent('Configuration is waiting to sync.');
    await expect(pausedTooltip).not.toHaveTextContent('Config sync pending');
    await expect(statusButton).toHaveAccessibleDescription(/Config sync paused/);
    statusButton.blur();
    const edge = canvas.getByRole('row', { name: /Finland edge/ });
    const link = within(edge).getByRole('link', { name: 'Open' });
    await expect(link).toHaveAttribute('href', 'https://[2001:db8::3]:2053/edge/');
    await expect(link).toHaveAttribute('rel', 'noopener noreferrer');
    const status = within(edge).getByRole('button', { name: 'Online' });
    await userEvent.hover(status);
    const tooltip = await within(canvasElement.ownerDocument.body).findByRole('tooltip', {
      name: /42 ms/,
    });
    await waitFor(() => expect(within(tooltip).getByText('42 ms')).toBeVisible());
    await expect(tooltip).toHaveTextContent('Xray Version · 26.1.1');
    await expect(tooltip).toHaveTextContent('Xray · running');
    await expect(tooltip).toHaveTextContent('Master sync clear');
    await expect(tooltip).toHaveTextContent('No configuration is waiting for master sync.');
    await userEvent.unhover(status);
    const input = canvas.getByRole('searchbox', { name: 'Search' });
    await userEvent.click(input);
    for (const viewport of [1280, 1440, 1664, 1920]) {
      const container = canvas.getByRole('region', { name: 'Nodes' });
      container.style.width = `${viewport - APP_CHROME}px`;
      await expect(container.scrollWidth).toBeLessThanOrEqual(container.clientWidth + 1);
      const table = container.querySelector('.ant-table-content') as HTMLElement;
      if (viewport >= 1920) {
        await expect(table.scrollWidth).toBeLessThanOrEqual(table.clientWidth + 1);
      }
      container.style.width = '';
    }
    const narrow = canvas.getByRole('region', { name: 'Nodes' });
    narrow.style.width = '360px';
    await expect(narrow.scrollWidth).toBeLessThanOrEqual(narrow.clientWidth + 1);
    narrow.style.width = '';
    const filter = canvas.getByRole('combobox', { name: 'Status' });
    fireEvent.mouseDown(filter);
    await chooseStatusFilter(canvasElement.ownerDocument, 'Disabled');
    await expect(canvas.getByRole('rowheader', { name: 'Standby' })).toBeVisible();
    await expect(canvas.queryByText('Finland edge')).toBeNull();
    await expect(
      within(canvas.getByRole('row', { name: /Standby/ })).getByRole('button', {
        name: 'Disabled',
        description: /Config sync paused/,
      }),
    ).toBeVisible();
    fireEvent.mouseDown(filter);
    await chooseStatusFilter(canvasElement.ownerDocument, 'All statuses');
    await userEvent.type(input, 'Frankfurt');
    await expect(canvas.queryByText('Finland edge')).toBeNull();
    await expect(canvas.getByRole('rowheader', { name: 'Frankfurt' })).toBeVisible();
    await userEvent.clear(input);
  },
};

export const RTL: Story = {
  args: { rtl: true },
  globals: { theme: 'light' },
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const standby = canvas.getByRole('row', { name: /Standby/ });
    await expect(canvas.queryByRole('columnheader', { name: 'Configuration' })).toBeNull();
    await expect(within(standby).queryByText('Config sync paused')).toBeNull();
    const statusButton = within(standby).getByRole('button', {
      name: 'Disabled',
      description: /Config sync paused.*Configuration is waiting to sync/,
    });
    await userEvent.click(statusButton);
    const pausedTooltip = await within(canvasElement.ownerDocument.body).findByRole('tooltip', {
      name: /Config sync paused/,
    });
    await expect(pausedTooltip).toHaveTextContent('Configuration is waiting to sync.');
    await expect(pausedTooltip).not.toHaveTextContent('Config sync pending');
    await expect(statusButton).toHaveAccessibleDescription(/Config sync paused/);
  },
};

export const HeldBackConfigWithPendingSync: Story = {
  args: { heldBack: true },
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const row = within(canvas.getByRole('row', { name: /Frankfurt/ }));
    const nodes = canvas.getByRole('region', { name: 'Nodes' });
    const table = nodes.querySelector('.ant-table-content') as HTMLElement;
    nodes.style.width = '1626px';
    await expect(table.scrollWidth).toBeLessThanOrEqual(table.clientWidth + 1);
    nodes.style.width = '330px';
    await expect(nodes.scrollWidth).toBeLessThanOrEqual(nodes.clientWidth + 1);
    await expect(table.scrollWidth).toBeLessThanOrEqual(table.clientWidth + 1);
    await expect(canvas.queryByRole('columnheader', { name: 'Configuration' })).toBeNull();
    await expect(row.queryByText('Xray report')).toBeNull();
    await expect(row.queryByText('Config sync pending')).toBeNull();
    const status = row.getByRole('button', { name: 'Online (Xray Error)' });
    await expect(status.scrollWidth).toBeLessThanOrEqual(status.parentElement!.clientWidth);
    await userEvent.click(status);
    const tooltip = await within(canvasElement.ownerDocument.body).findByRole('tooltip', {
      name: /config refused: port 8443 is in use/,
    });
    await expect(tooltip).toHaveTextContent('Xray · running');
    await expect(tooltip).not.toHaveTextContent('Xray Version');
    await expect(tooltip).toHaveTextContent('Xray report');
    await expect(tooltip).toHaveTextContent('Config sync pending');
    await expect(tooltip).toHaveTextContent('Configuration is waiting to sync.');
    nodes.style.width = '';
  },
};

export const RussianDurations: Story = {
  beforeEach: inLanguage('ru-RU', ruRU),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const edge = within(canvas.getByRole('row', { name: /Finland edge/ }));
    const frankfurt = within(canvas.getByRole('row', { name: /Frankfurt/ }));
    await expect(edge.getByText(/^1\s*ч\s+23\s*мин$/)).toBeVisible();
    await expect(frankfurt.getByText(/^1\s*с$/)).toBeVisible();
    edge.getByRole('button', { name: i18next.t('pages.nodes.statusValues.online') }).focus();
    const tooltip = await within(canvasElement.ownerDocument.body).findByRole('tooltip', {
      name: /42 ms/,
    });
    await waitFor(() => expect(within(tooltip).getByText(/^2\s*мин$/)).toBeVisible());
    await expect(tooltip).toHaveTextContent(i18next.t('pages.nodes.configState.masterSyncClear'));
    await expect(tooltip).toHaveTextContent(
      i18next.t('pages.nodes.configState.masterSyncClearTip'),
    );
    const nodes = canvas.getByRole('region', { name: i18next.t('menu.nodes') });
    nodes.style.width = '1626px';
    const table = nodes.querySelector('.ant-table-content') as HTMLElement;
    await expect(table.scrollWidth).toBeLessThanOrEqual(table.clientWidth + 1);
    nodes.style.width = '';
  },
};

// Spanish has the widest headers and Xray error label of the panel languages.
export const WidestLanguageWithXrayError: Story = {
  args: { heldBack: true },
  beforeEach: inLanguage('es-ES', esES),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const nodes = canvas.getByRole('region', { name: i18next.t('menu.nodes') });
    const table = nodes.querySelector('.ant-table-content') as HTMLElement;
    nodes.style.width = `${1920 - APP_CHROME}px`;
    await expect(table.scrollWidth).toBeLessThanOrEqual(table.clientWidth + 1);
    const load = within(nodes).getByText('0.25 / 0.15 / 0.10');
    await expect(load.getClientRects()).toHaveLength(1);
    nodes.style.width = '';
  },
};
