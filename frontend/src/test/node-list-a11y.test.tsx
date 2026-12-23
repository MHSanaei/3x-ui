import '@testing-library/jest-dom/vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { describe, expect, it } from 'vitest';

import NodeList from '@/pages/nodes/NodeList';
import { NodeRecordSchema, type NodeRecord } from '@/schemas/node';

import { renderWithProviders } from './test-utils';

const noop = () => {};

const failing: NodeRecord = {
  id: 1,
  name: 'edge',
  guid: 'e1',
  transitive: false,
  enable: true,
  status: 'offline',
  lastError: 'dial tcp 10.0.0.2:2053: i/o timeout',
};

function listElement(node: NodeRecord) {
  return (
    <NodeList
      nodes={[node]}
      selectedIds={[]}
      onSelectionChange={noop}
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
  );
}

function renderList(node: NodeRecord = failing) {
  return renderWithProviders(listElement(node));
}

const pausedNode: NodeRecord = {
  ...failing,
  enable: false,
  status: 'online',
  lastError: '',
  configDirty: true,
};

function TransitionHarness() {
  const [node, setNode] = useState<NodeRecord>(pausedNode);
  return (
    <>
      <button type="button" onClick={() => setNode((prev) => ({ ...prev, enable: true }))}>
        Enable
      </button>
      <button type="button" onClick={() => setNode((prev) => ({ ...prev, configDirty: false }))}>
        Acknowledge
      </button>
      {listElement(node)}
    </>
  );
}

// The error lived only in a hover tooltip and the enable switch had no name, so a
// screen reader heard "exclamation-circle" and "switch" (s-ui#1293).
describe('NodeList screen-reader names', () => {
  it('announces the node error from the status column', () => {
    renderList();

    expect(screen.getByRole('img', { name: failing.lastError }).tagName).toBe('SPAN');
  });

  it('names the enable switch', () => {
    renderList();

    expect(screen.getByRole('switch', { name: 'Enabled' }).getAttribute('aria-checked')).toBe(
      'true',
    );
  });
});

describe('NodeList update channel', () => {
  it.each([
    ['stable', 'Stable channel'],
    ['dev', 'Dev channel'],
    [undefined, null],
    ['nightly', null],
    ['toString', null],
  ])('shows the channel a node reports: %s', (updateChannel, label) => {
    for (const transitive of [false, true]) {
      const node = NodeRecordSchema.parse({
        ...failing,
        status: 'online',
        panelVersion: '3.13.0',
        updateChannel,
        transitive,
      });
      const { unmount } = renderList(node);
      const cell = screen.getByText('3.13.0').closest('td');
      expect(cell?.textContent).toBe('3.13.0' + (label ?? ''));
      unmount();
    }
  });
});

// Heartbeat probes only enabled nodes (internal/web/job/node_heartbeat_job.go), so a
// disabled row's stored xrayError/lastError are frozen and no longer describe it.
describe('NodeList frozen errors on a disabled row', () => {
  const frozenXray = 'config refused: address already in use';
  const frozenProbe = 'probe timed out';

  it('does not name a frozen probe or Xray error of a disabled row as a current problem', async () => {
    renderList({
      ...onlineNode,
      enable: false,
      xrayState: 'running',
      xrayError: frozenXray,
      lastError: frozenProbe,
      configDirty: true,
    });
    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(screen.getByText('Config sync paused')).toBeVisible();
    expect(screen.queryByText('Config sync pending')).toBeNull();
    expect(screen.queryByText('Xray report')).toBeNull();
    expect(screen.queryByRole('img', { name: `${frozenProbe} · ${frozenXray}` })).toBeNull();
    expect(screen.queryByRole('img', { name: frozenProbe })).toBeNull();
    expect(screen.queryByRole('img', { name: frozenXray })).toBeNull();
    const status = screen.getByText('Disabled').closest('button');
    expect(status).toBeTruthy();
    fireEvent.focus(status as HTMLElement);
    const tooltip = await screen.findByRole('tooltip');
    expect(tooltip.textContent).not.toContain(frozenProbe);
    expect(tooltip.textContent).not.toContain(frozenXray);
  });

  // The suppression is bounded to the Disabled presentation: a row showing Offline
  // keeps its probe reason, so enable-wide suppression must not erase that diagnostic.
  it('keeps the probe reason on a disabled row that still shows Offline', () => {
    renderList({ ...failing, enable: false });

    expect(screen.getByText('Offline')).toBeTruthy();
    expect(screen.getByRole('img', { name: failing.lastError })).toBeTruthy();
  });
});

const onlineNode: NodeRecord = { ...failing, status: 'online', lastError: '' };

function configTag(label: string): HTMLElement {
  return screen.getByText(label);
}

function configSummary(label: string): string {
  const status = screen.getByRole('img', { name: label });
  const descriptionId = status.getAttribute('aria-describedby');
  return `${label}. ${document.getElementById(descriptionId ?? '')?.textContent}`;
}

interface ConfigStatusCase {
  name: string;
  node: NodeRecord;
  label: string;
  summary: string;
  absent?: string[];
  statusText?: string;
  statusButtonName?: string;
  statusImgName?: string;
  pendingTagAlongside?: boolean;
}

const pendingSummary = 'Config sync pending. Configuration is waiting to sync.';
const pausedSummary = 'Config sync paused. Configuration is waiting to sync.';
const clearSummary = 'Master sync clear. No configuration is waiting for master sync.';
const offlineUnknownSummary = 'Unknown. Node offline.';
const disabledUnknownSummary = 'Unknown. Node disabled.';
const noStateSummary = 'Unknown. No Xray state reported.';
const noSyncStateSummary = 'Unknown. No sync state reported.';
const stoppedSummary = 'Unknown. Stopped.';
const reportReason = 'config apply failed: stop timed out';
const refusedReason = 'config refused: address already in use';

const configCases: ConfigStatusCase[] = [
  {
    name: 'disabled dirty node is paused regardless of connectivity',
    node: { ...failing, enable: false, status: 'offline', lastError: '', configDirty: true },
    label: 'Config sync paused',
    summary: pausedSummary,
    absent: ['Config sync pending'],
  },
  {
    name: 'disabled dirty node is paused without a status',
    node: { ...failing, enable: false, status: undefined, lastError: '', configDirty: true },
    label: 'Config sync paused',
    summary: pausedSummary,
    absent: ['Config sync pending'],
  },
  {
    name: 'disabled clean node has no sync tag',
    node: { ...failing, enable: false, status: 'offline', lastError: '', configDirty: false },
    label: 'Unknown',
    summary: offlineUnknownSummary,
    absent: ['Config sync paused', 'Config sync pending'],
  },
  {
    name: 'blames the missing probe, not the disable, when a disabled row shows Offline',
    node: { ...failing, enable: false, lastError: '' },
    label: 'Unknown',
    summary: offlineUnknownSummary,
    statusButtonName: 'Offline',
    absent: ['Config sync paused', 'Config sync pending'],
  },
  {
    name: 'keeps the master pending fact for an offline node',
    node: { ...failing, lastError: '', configDirty: true },
    label: 'Config sync pending',
    summary: pendingSummary,
    statusButtonName: 'Offline',
    absent: ['Config sync paused'],
  },
  {
    name: 'reports a pending configuration independently of an online heartbeat',
    node: { ...onlineNode, configDirty: true },
    label: 'Config sync pending',
    summary: pendingSummary,
    statusButtonName: 'Online',
    absent: ['Config sync paused'],
  },
  {
    name: 'legacy node with absent enable stays pending',
    node: { ...failing, enable: undefined, status: 'online', lastError: '', configDirty: true },
    label: 'Config sync pending',
    summary: pendingSummary,
    absent: ['Config sync paused'],
  },
  {
    name: 'shows the explicit clear queue without inferring a running Xray state',
    node: { ...onlineNode, configDirty: false },
    label: 'Master sync clear',
    summary: clearSummary,
    absent: ['Config sync paused', 'Config sync pending'],
  },
  {
    name: 'scopes a clear queue to master sync without claiming runtime application',
    node: { ...onlineNode, xrayState: 'running', configDirty: false },
    label: 'Master sync clear',
    summary: clearSummary,
    absent: ['Up to date', 'Config sync pending'],
  },
  {
    name: 'does not attribute a process crash to configuration application',
    node: { ...onlineNode, xrayState: 'error', xrayError: 'core crashed', configDirty: false },
    label: 'Master sync clear',
    summary: clearSummary,
    statusText: 'Online (Xray Error)',
    absent: ['Apply failed'],
  },
  {
    name: 'keeps an unexplained process error in Status without claiming an apply failure',
    node: { ...onlineNode, xrayState: 'error', xrayError: '', configDirty: false },
    label: 'Master sync clear',
    summary: clearSummary,
    statusText: 'Online (Xray Error)',
    absent: ['Apply failed'],
  },
  {
    name: 'keeps a process error reason in Status without claiming an apply failure',
    node: {
      ...onlineNode,
      xrayState: 'error',
      xrayError: 'core exited during startup',
      configDirty: false,
    },
    label: 'Master sync clear',
    summary: clearSummary,
    statusText: 'Online (Xray Error)',
    statusImgName: 'core exited during startup',
  },
  {
    name: 'keeps pending sync and a process crash in their respective columns',
    node: { ...onlineNode, xrayState: 'error', xrayError: 'core crashed', configDirty: true },
    label: 'Config sync pending',
    summary: pendingSummary,
    statusText: 'Online (Xray Error)',
    statusImgName: 'core crashed',
    absent: ['Xray report'],
  },
  {
    name: 'reports a pending configuration without a running Xray state',
    node: { ...onlineNode, xrayState: 'stop', configDirty: true },
    label: 'Config sync pending',
    summary: pendingSummary,
    statusText: 'Online (Stopped)',
  },
  {
    name: 'shows the unmodified running-core report alongside pending master sync',
    node: { ...onlineNode, xrayState: 'running', xrayError: reportReason, configDirty: true },
    label: 'Xray report',
    summary: `Xray report. ${reportReason} Configuration is waiting to sync.`,
    pendingTagAlongside: true,
  },
  {
    name: 'does not infer a clear queue from an absent field',
    node: { ...onlineNode, xrayState: 'running' },
    label: 'Unknown',
    summary: noSyncStateSummary,
    absent: ['Master sync clear'],
  },
  {
    name: 'does not interpret an error state report as a configuration failure',
    node: { ...onlineNode, xrayState: 'error', xrayError: reportReason },
    label: 'Unknown',
    summary: noSyncStateSummary,
    statusImgName: reportReason,
  },
  {
    name: 'keeps the held-back reason when a probe error is also present',
    node: {
      ...onlineNode,
      lastError: 'probe timed out',
      xrayState: 'running',
      xrayError: refusedReason,
    },
    label: 'Xray report',
    summary: `Xray report. ${refusedReason}`,
    statusImgName: `probe timed out · ${refusedReason}`,
  },
  {
    name: 'keeps the stopped status label and treats the configuration as unknown',
    node: { ...onlineNode, xrayState: 'stop', configDirty: false },
    label: 'Unknown',
    summary: stoppedSummary,
    statusText: 'Online (Stopped)',
  },
  {
    name: 'marks an offline node as unknown and explains why',
    node: { ...failing, lastError: '' },
    label: 'Unknown',
    summary: offlineUnknownSummary,
  },
  {
    name: 'does not explain a row showing Unknown with the offline reason',
    node: { ...onlineNode, status: 'unknown' },
    label: 'Unknown',
    summary: noStateSummary,
  },
  {
    name: 'does not claim that older responses acknowledge the applied configuration',
    node: onlineNode,
    label: 'Unknown',
    summary: noStateSummary,
    statusButtonName: 'Online',
    absent: ['Config sync paused', 'Config sync pending'],
  },
  {
    name: 'marks a disabled node as unknown even when its panel is reachable',
    node: { ...onlineNode, enable: false, xrayState: 'running', configDirty: false },
    label: 'Unknown',
    summary: disabledUnknownSummary,
    statusText: 'Disabled',
  },
  {
    name: 'shows a transitive sub-node running-core report without inferring its queue',
    node: {
      ...onlineNode,
      transitive: true,
      xrayState: 'running',
      xrayError: refusedReason,
      configDirty: true,
    },
    label: 'Xray report',
    summary: `Xray report. ${refusedReason} Read-only sub-node.`,
    absent: ['Config sync pending'],
  },
  {
    name: 'names the stopped core for a transitive sub-node exactly like for a direct node',
    node: { ...onlineNode, transitive: true, xrayState: 'stop' },
    label: 'Unknown',
    summary: stoppedSummary,
    statusText: 'Online (Stopped)',
  },
  {
    name: 'marks a transitive sub-node without a reported Xray error as unknown',
    node: { ...onlineNode, transitive: true, xrayState: 'running', configDirty: false },
    label: 'Unknown',
    summary: 'Unknown. Read-only sub-node.',
  },
  {
    name: 'does not present a direct-master queue for a disabled dirty transitive node',
    node: { ...pausedNode, transitive: true },
    label: 'Unknown',
    summary: disabledUnknownSummary,
    absent: ['Config sync paused', 'Config sync pending', 'Master sync clear'],
  },
  {
    name: 'marks a disabled transitive sub-node as unknown despite a stale forwarded error',
    node: {
      ...onlineNode,
      enable: false,
      transitive: true,
      xrayState: 'running',
      xrayError: refusedReason,
      configDirty: false,
    },
    label: 'Unknown',
    summary: disabledUnknownSummary,
    statusText: 'Disabled',
    absent: ['Xray report'],
  },
  {
    name: 'explains a stale forwarded error on an offline sub-node with the offline reason',
    node: {
      ...onlineNode,
      status: 'offline',
      transitive: true,
      xrayState: 'running',
      xrayError: refusedReason,
      configDirty: false,
    },
    label: 'Unknown',
    summary: offlineUnknownSummary,
    statusButtonName: 'Offline',
  },
  {
    name: 'gives the offline reason in the sub-node ladder for a disabled node showing Offline',
    node: {
      ...onlineNode,
      status: 'offline',
      enable: false,
      transitive: true,
      xrayState: 'running',
      xrayError: refusedReason,
      configDirty: false,
    },
    label: 'Unknown',
    summary: offlineUnknownSummary,
  },
];

describe('NodeList configuration status', () => {
  it('exposes report and pending details as a named, described focusable status', async () => {
    const reason = 'config apply failed: stop timed out';
    renderList({ ...onlineNode, xrayState: 'running', xrayError: reason, configDirty: true });

    const status = screen.getByRole('img', {
      name: 'Xray report',
      description: `${reason} Configuration is waiting to sync.`,
    });
    const closedDescriptionId = status.getAttribute('aria-describedby');
    expect(status.tabIndex).toBe(0);
    fireEvent.focus(status);
    expect((await screen.findByRole('tooltip')).textContent).toBe(
      `${reason}Configuration is waiting to sync.`,
    );
    expect(
      screen.getByRole('img', {
        name: 'Xray report',
        description: `${reason} Configuration is waiting to sync.`,
      }),
    ).toBe(status);
    fireEvent.blur(status);
    await waitFor(() => expect(status.getAttribute('aria-describedby')).toBe(closedDescriptionId));
    await waitFor(() =>
      expect(
        screen.getByRole('img', {
          name: 'Xray report',
          description: `${reason} Configuration is waiting to sync.`,
        }),
      ).toBe(status),
    );
  });

  it.each(configCases)('$name', (row) => {
    renderList(row.node);

    expect(configSummary(row.label)).toBe(row.summary);
    for (const text of row.absent ?? []) expect(screen.queryByText(text)).toBeNull();
    if (row.statusText) expect(screen.getByText(row.statusText)).toBeTruthy();
    if (row.statusButtonName) {
      expect(screen.getByRole('button', { name: row.statusButtonName })).toBeTruthy();
    }
    if (row.statusImgName) {
      expect(screen.getByRole('img', { name: row.statusImgName })).toBeTruthy();
    }
    if (row.pendingTagAlongside) {
      const report = screen.getByRole('img', { name: row.label });
      const pending = screen.getByText('Config sync pending');
      expect(pending.closest('tr')).toBe(report.closest('tr'));
      expect(report).toBeVisible();
      expect(pending).toBeVisible();
    }
  });

  it('keeps offline diagnostics and the disabled switch beside the paused tag', () => {
    renderList({ ...failing, enable: false, status: 'offline', configDirty: true });

    expect(screen.getByRole('img', { name: failing.lastError })).toBeTruthy();
    expect(screen.getByRole('button', { name: /^Offline/ })).toBeTruthy();
    expect(screen.getByRole('switch', { name: 'Enabled' }).getAttribute('aria-checked')).toBe(
      'false',
    );
    expect(screen.getByText('Config sync paused')).toBeTruthy();
  });

  it('keeps one mounted row while paused becomes pending then clean', () => {
    renderWithProviders(<TransitionHarness />);

    const toggle = screen.getByRole('switch', { name: 'Enabled' });
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    expect(screen.getByText('Config sync paused')).toBeTruthy();
    expect(screen.queryByText('Config sync pending')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Enable' }));
    expect(screen.getByRole('switch', { name: 'Enabled' })).toBe(toggle);
    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(screen.getByText('Config sync pending')).toBeTruthy();
    expect(screen.queryByText('Config sync paused')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Acknowledge' }));
    expect(screen.getByRole('switch', { name: 'Enabled' })).toBe(toggle);
    expect(screen.queryByText('Config sync pending')).toBeNull();
    expect(screen.queryByText('Config sync paused')).toBeNull();
    expect(configSummary('Master sync clear')).toBe(
      'Master sync clear. No configuration is waiting for master sync.',
    );
  });

  it('keeps the online status affordance when the master sync queue is clear', () => {
    renderList({ ...onlineNode, xrayState: 'running', xrayError: '', configDirty: false });

    expect(configSummary('Master sync clear')).toBe(
      'Master sync clear. No configuration is waiting for master sync.',
    );
    const status = screen.getByRole('button', { name: 'Online' });
    expect(status.className).toContain('node-status-healthy');
    expect(status.querySelector('.online-dot')).not.toBeNull();
    expect(status.querySelector('.xray-error-dot')).toBeNull();
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });

  it('keeps a running node report and pending sync visible', () => {
    const reason = 'config refused: address already in use';
    renderList({
      ...onlineNode,
      xrayState: 'running',
      xrayError: reason,
      configDirty: true,
    });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    const status = screen.getByText('Online (Xray Error)').closest('button');
    expect(status?.className).not.toContain('node-status-healthy');
    expect(status?.querySelector('.xray-error-dot')).not.toBeNull();
    expect(screen.getByRole('img', { name: reason })).toBeTruthy();
    expect(configSummary('Xray report')).toBe(
      `Xray report. ${reason} Configuration is waiting to sync.`,
    );
  });

  it('opens the running-core report on keyboard focus', async () => {
    const reason = 'config refused: address already in use';
    renderList({ ...onlineNode, xrayState: 'running', xrayError: reason });

    const tag = configTag('Xray report');
    expect(tag.getAttribute('tabindex')).toBe('0');
    fireEvent.focus(tag);

    expect((await screen.findByRole('tooltip')).textContent).toBe(reason);
  });

  it('keeps queued work accessible when sync is paused for a disabled node', async () => {
    renderList({ ...onlineNode, enable: false, configDirty: true });

    expect(screen.getByText('Disabled')).toBeTruthy();
    const tag = configTag('Config sync paused');
    expect(configSummary(tag.textContent ?? '')).toBe(
      'Config sync paused. Configuration is waiting to sync.',
    );
    expect(screen.queryByText('Config sync pending')).toBeNull();
    fireEvent.focus(tag);
    expect((await screen.findByRole('tooltip')).textContent).toBe(
      'Configuration is waiting to sync.',
    );
  });

  it('does not advertise the reported Xray state while a sub-node is disabled', async () => {
    renderList({
      ...onlineNode,
      enable: false,
      transitive: true,
      xrayState: 'running',
      xrayError: '',
      configDirty: false,
    });

    expect(screen.getByText('Disabled')).toBeTruthy();
    const tag = configTag('Unknown');
    expect(configSummary(tag.textContent ?? '')).toBe('Unknown. Node disabled.');
    fireEvent.focus(tag);
    expect((await screen.findByRole('tooltip')).textContent).toBe('Node disabled.');
  });

  it('does not present a stale forwarded Xray error state in the offline status tooltip', async () => {
    renderList({
      ...onlineNode,
      status: 'offline',
      transitive: true,
      xrayState: 'error',
      xrayError: 'stale failure',
    });

    fireEvent.focus(screen.getByRole('button', { name: 'Offline' }));
    const tooltip = await screen.findByRole('tooltip');
    expect(tooltip.textContent).not.toContain('stale failure');
    expect(tooltip.textContent).not.toContain('error');
  });
});
