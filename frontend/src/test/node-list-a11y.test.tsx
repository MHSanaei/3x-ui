import '@testing-library/jest-dom/vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { describe, expect, it } from 'vitest';

import NodeList from '@/pages/nodes/NodeList';
import type { NodeRecord } from '@/schemas/node';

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

  it('exposes paused sync and its queued work as a named, described status', () => {
    renderList(pausedNode);

    expect(
      screen.getByRole('img', {
        name: 'Config sync paused',
        description: 'Configuration is waiting to sync.',
      }),
    ).toBeTruthy();
  });

  it('scopes a clear queue to master sync without claiming runtime application', () => {
    renderList({ ...onlineNode, xrayState: 'running', configDirty: false });

    expect(configSummary('Master sync clear')).toBe(
      'Master sync clear. No configuration is waiting for master sync.',
    );
    expect(screen.queryByText('Up to date')).toBeNull();
  });

  it('does not infer a clear queue from an absent field', () => {
    renderList({ ...onlineNode, xrayState: 'running' });

    expect(screen.queryByText('Master sync clear')).toBeNull();
    expect(configSummary('Unknown')).toBe('Unknown. No sync state reported.');
  });

  it('shows the unmodified running-core report alongside pending master sync', () => {
    const reason = 'config apply failed: stop timed out';
    renderList({ ...onlineNode, xrayState: 'running', xrayError: reason, configDirty: true });

    const report = screen.getByRole('img', {
      name: 'Xray report',
      description: `${reason} Configuration is waiting to sync.`,
    });
    const pending = screen.getByText('Config sync pending');
    expect(pending.closest('tr')).toBe(report.closest('tr'));
    expect(report).toBeVisible();
    expect(pending).toBeVisible();
    expect(configSummary('Xray report')).toBe(
      `Xray report. ${reason} Configuration is waiting to sync.`,
    );
  });

  it('does not attribute a process crash to configuration application', () => {
    renderList({
      ...onlineNode,
      xrayState: 'error',
      xrayError: 'core crashed',
      configDirty: false,
    });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(configTag('Master sync clear')).toBeTruthy();
    expect(screen.queryByText('Apply failed')).toBeNull();
  });

  it('keeps pending sync and a process crash in their respective columns', () => {
    renderList({ ...onlineNode, xrayState: 'error', xrayError: 'core crashed', configDirty: true });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(screen.getByRole('img', { name: 'core crashed' })).toBeTruthy();
    expect(configTag('Config sync pending')).toBeTruthy();
    expect(screen.queryByText('Xray report')).toBeNull();
  });

  it('reports a pending configuration independently of an online heartbeat', () => {
    renderList({ ...onlineNode, configDirty: true });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(configSummary('Config sync pending')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it('reports a pending configuration without a running Xray state', () => {
    renderList({ ...onlineNode, xrayState: 'stop', configDirty: true });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configSummary('Config sync pending')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it.each([
    {
      name: 'disabled dirty node is paused regardless of connectivity',
      node: { ...failing, enable: false, status: 'offline', lastError: '', configDirty: true },
      paused: true,
      pending: false,
    },
    {
      name: 'disabled dirty node is paused while online',
      node: { ...failing, enable: false, status: 'online', lastError: '', configDirty: true },
      paused: true,
      pending: false,
    },
    {
      name: 'disabled dirty node is paused without a status',
      node: { ...failing, enable: false, status: undefined, lastError: '', configDirty: true },
      paused: true,
      pending: false,
    },
    {
      name: 'disabled clean node has no sync tag',
      node: { ...failing, enable: false, status: 'offline', lastError: '', configDirty: false },
      paused: false,
      pending: false,
    },
    {
      name: 'disabled node with absent dirty has no sync tag',
      node: { ...failing, enable: false, status: 'offline', lastError: '' },
      paused: false,
      pending: false,
    },
    {
      name: 'enabled dirty offline node stays pending',
      node: { ...failing, enable: true, status: 'offline', lastError: '', configDirty: true },
      paused: false,
      pending: true,
    },
    {
      name: 'enabled dirty online node stays pending',
      node: { ...failing, enable: true, status: 'online', lastError: '', configDirty: true },
      paused: false,
      pending: true,
    },
    {
      name: 'legacy node with absent enable stays pending',
      node: { ...failing, enable: undefined, status: 'online', lastError: '', configDirty: true },
      paused: false,
      pending: true,
    },
    {
      name: 'enabled clean node has no sync tag',
      node: { ...failing, enable: true, status: 'online', lastError: '', configDirty: false },
      paused: false,
      pending: false,
    },
    {
      name: 'enabled node with absent dirty has no sync tag',
      node: { ...failing, enable: true, status: 'online', lastError: '' },
      paused: false,
      pending: false,
    },
  ])('$name', ({ node, paused, pending }) => {
    renderList(node);

    if (paused) expect(screen.getByText('Config sync paused')).toBeTruthy();
    else expect(screen.queryByText('Config sync paused')).toBeNull();
    if (pending) expect(screen.getByText('Config sync pending')).toBeTruthy();
    else expect(screen.queryByText('Config sync pending')).toBeNull();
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

  it('does not present a direct-master queue for a disabled dirty transitive node', () => {
    renderList({ ...pausedNode, transitive: true });

    expect(configSummary('Unknown')).toBe('Unknown. Node disabled.');
    expect(screen.queryByText('Config sync paused')).toBeNull();
    expect(screen.queryByText('Config sync pending')).toBeNull();
    expect(screen.queryByText('Master sync clear')).toBeNull();
  });

  it('does not claim that older responses acknowledge the applied configuration', () => {
    renderList(onlineNode);

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(screen.queryByText('Config sync pending')).toBeNull();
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

  it('keeps an unexplained process error in Status without claiming an apply failure', () => {
    renderList({ ...onlineNode, xrayState: 'error', xrayError: '', configDirty: false });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(configTag('Master sync clear')).toBeTruthy();
    expect(screen.queryByText('Apply failed')).toBeNull();
  });

  it('keeps a process error reason in Status without claiming an apply failure', () => {
    const reason = 'core exited during startup';
    renderList({ ...onlineNode, xrayState: 'error', xrayError: reason, configDirty: false });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(screen.getByRole('img', { name: reason })).toBeTruthy();
    expect(configTag('Master sync clear')).toBeTruthy();
  });

  it('does not interpret an error state report as a configuration failure', () => {
    renderList({
      ...onlineNode,
      xrayState: 'error',
      xrayError: 'config apply failed: stop timed out',
    });

    expect(configSummary('Unknown')).toBe('Unknown. No sync state reported.');
    expect(screen.getByRole('img', { name: 'config apply failed: stop timed out' })).toBeTruthy();
  });

  it('keeps the held-back reason when a probe error is also present', () => {
    const reason = 'config refused: address already in use';
    renderList({
      ...onlineNode,
      lastError: 'probe timed out',
      xrayState: 'running',
      xrayError: reason,
    });

    expect(screen.getByRole('img', { name: `probe timed out · ${reason}` })).toBeTruthy();
  });

  // Sanctioned behavior change (review F1): the core reported "stop", so the reason names
  // it ("Stopped.") instead of claiming that no Xray state was reported.
  it('keeps the stopped status label and treats the configuration as unknown', () => {
    renderList({ ...onlineNode, xrayState: 'stop', configDirty: false });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configSummary('Unknown')).toBe('Unknown. Stopped.');
  });

  it('opens the running-core report on keyboard focus', async () => {
    const reason = 'config refused: address already in use';
    renderList({ ...onlineNode, xrayState: 'running', xrayError: reason });

    const tag = configTag('Xray report');
    expect(tag.getAttribute('tabindex')).toBe('0');
    fireEvent.focus(tag);

    expect((await screen.findByRole('tooltip')).textContent).toBe(reason);
  });

  it('marks an offline node as unknown and explains why', () => {
    renderList({ ...failing, lastError: '' });

    expect(configSummary('Unknown')).toBe('Unknown. Node offline.');
  });

  // "unknown" is the GORM default and the unavailableDescendant fallback: the row shows
  // Unknown, so the reason must not claim "Node offline." next to it.
  it('does not explain a row showing Unknown with the offline reason', () => {
    renderList({ ...onlineNode, status: 'unknown' });

    expect(configSummary('Unknown')).toBe('Unknown. No Xray state reported.');
  });

  it('keeps the master pending fact for an offline node', () => {
    renderList({ ...failing, lastError: '', configDirty: true });

    expect(screen.getByRole('button', { name: 'Offline' })).toBeTruthy();
    expect(configSummary('Config sync pending')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it('marks a disabled node as unknown even when its panel is reachable', () => {
    renderList({ ...onlineNode, enable: false, xrayState: 'running', configDirty: false });

    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(configSummary('Unknown')).toBe('Unknown. Node disabled.');
  });

  it('blames the missing probe, not the disable, when a disabled row shows Offline', () => {
    renderList({ ...failing, enable: false, lastError: '' });

    expect(screen.getByRole('button', { name: 'Offline' })).toBeTruthy();
    expect(configSummary('Unknown')).toBe('Unknown. Node offline.');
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

  it('shows a transitive sub-node running-core report without inferring its queue', () => {
    const reason = 'config refused: address already in use';
    renderList({
      ...onlineNode,
      transitive: true,
      xrayState: 'running',
      xrayError: reason,
      configDirty: true,
    });

    expect(configSummary('Xray report')).toBe(`Xray report. ${reason} Read-only sub-node.`);
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });

  // F1 parity: the stopped reason must resolve identically in the transitive ladder.
  it('names the stopped core for a transitive sub-node exactly like for a direct node', () => {
    renderList({ ...onlineNode, transitive: true, xrayState: 'stop' });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configSummary('Unknown')).toBe('Unknown. Stopped.');
  });

  it('marks a transitive sub-node without a reported Xray error as unknown', () => {
    renderList({ ...onlineNode, transitive: true, xrayState: 'running', configDirty: false });

    expect(configSummary('Unknown')).toBe('Unknown. Read-only sub-node.');
  });

  // Heartbeat only probes enabled nodes, so a disabled sub-node keeps its last
  // forwarded xrayError frozen even though that state no longer describes it.
  it('marks a disabled transitive sub-node as unknown despite a stale forwarded error', () => {
    renderList({
      ...onlineNode,
      enable: false,
      transitive: true,
      xrayState: 'running',
      xrayError: 'config refused: address already in use',
      configDirty: false,
    });

    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(screen.queryByText('Xray report')).toBeNull();
    expect(configSummary('Unknown')).toBe('Unknown. Node disabled.');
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

  it('explains a stale forwarded error on an offline sub-node with the offline reason', () => {
    renderList({
      ...onlineNode,
      status: 'offline',
      transitive: true,
      xrayState: 'running',
      xrayError: 'config refused: address already in use',
      configDirty: false,
    });

    expect(screen.getByRole('button', { name: 'Offline' })).toBeTruthy();
    expect(configSummary('Unknown')).toBe('Unknown. Node offline.');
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

  it('gives the offline reason in the sub-node ladder for a disabled node showing Offline', () => {
    renderList({
      ...onlineNode,
      status: 'offline',
      enable: false,
      transitive: true,
      xrayState: 'running',
      xrayError: 'config refused: address already in use',
      configDirty: false,
    });

    expect(configSummary('Unknown')).toBe('Unknown. Node offline.');
  });

  it('shows the explicit clear queue without inferring a running Xray state', () => {
    renderList({ ...onlineNode, configDirty: false });

    expect(configSummary('Master sync clear')).toBe(
      'Master sync clear. No configuration is waiting for master sync.',
    );
  });
});
