import { fireEvent, screen } from '@testing-library/react';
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

function renderList(node: NodeRecord = failing) {
  renderWithProviders(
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
    />,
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
    });

    expect(screen.getByText('Disabled')).toBeTruthy();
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

describe('NodeList configuration status', () => {
  it('reports a pending configuration independently of an online heartbeat', () => {
    renderList({ ...onlineNode, configDirty: true });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it('reports a pending configuration without a running Xray state', () => {
    renderList({ ...onlineNode, xrayState: 'stop', configDirty: true });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it('does not claim that older responses acknowledge the applied configuration', () => {
    renderList(onlineNode);

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });

  it('marks a running node that confirmed the master configuration as up to date', () => {
    renderList({ ...onlineNode, xrayState: 'running', xrayError: '', configDirty: false });

    expect(configTag('Up to date').getAttribute('aria-label')).toBe(
      'Up to date. Configuration is up to date.',
    );
    const status = screen.getByRole('button', { name: 'Online' });
    expect(status.className).toContain('node-status-healthy');
    expect(status.querySelector('.online-dot')).not.toBeNull();
    expect(status.querySelector('.xray-error-dot')).toBeNull();
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });

  it('marks a running node whose configuration was rejected as apply failed', () => {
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
    // The composed tag drops the seeded "config refused:" prefix (it stutters inside the
    // template) while the health icon above keeps the full raw string.
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      'Apply failed. Configuration apply failed: address already in use Configuration is waiting to sync.',
    );
  });

  it('explains an apply failure even when the node reports no reason', () => {
    renderList({ ...onlineNode, xrayState: 'error', xrayError: '', configDirty: false });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      'Apply failed. Configuration apply failed.',
    );
  });

  it('marks a node reporting an Xray error as apply failed', () => {
    const reason = 'core exited during startup';
    renderList({ ...onlineNode, xrayState: 'error', xrayError: reason, configDirty: false });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      `Apply failed. Configuration apply failed: ${reason}`,
    );
  });

  // xrayError is seeded as "config apply failed: <err>"; the pinned template already says
  // "Configuration apply failed:", so the composed tag must not repeat the prefix.
  it('composes a held-back apply-failed reason without repeating its seeded prefix', () => {
    renderList({
      ...onlineNode,
      xrayState: 'error',
      xrayError: 'config apply failed: stop timed out',
    });

    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      'Apply failed. Configuration apply failed: stop timed out',
    );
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
    renderList({ ...onlineNode, xrayState: 'stop' });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Stopped.');
  });

  it('opens the apply-failed reason on keyboard focus', async () => {
    const reason = 'config refused: address already in use';
    renderList({ ...onlineNode, xrayState: 'running', xrayError: reason });

    const tag = configTag('Apply failed');
    expect(tag.getAttribute('tabindex')).toBe('0');
    fireEvent.focus(tag);

    // Clean composed reason (F2): the seeded "config refused:" prefix is dropped here,
    // while the Status-cell icon keeps the full raw string.
    expect((await screen.findByRole('tooltip')).textContent).toBe(
      'Configuration apply failed: address already in use',
    );
  });

  it('marks an offline node as unknown and explains why', () => {
    renderList({ ...failing, lastError: '' });

    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Node offline.');
  });

  // "unknown" is the GORM default and the unavailableDescendant fallback: the row shows
  // Unknown, so the reason must not claim "Node offline." next to it.
  it('does not explain a row showing Unknown with the offline reason', () => {
    renderList({ ...onlineNode, status: 'unknown' });

    expect(
      screen.getByText('Unknown', { selector: '[aria-label]' }).getAttribute('aria-label'),
    ).toBe('Unknown. No Xray state reported.');
  });

  it('keeps the master pending fact for an offline node', () => {
    renderList({ ...failing, lastError: '', configDirty: true });

    expect(screen.getByRole('button', { name: 'Offline' })).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it('marks a disabled node as unknown even when its panel is reachable', () => {
    renderList({ ...onlineNode, enable: false, xrayState: 'running', configDirty: false });

    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Node disabled.');
  });

  it('blames the missing probe, not the disable, when a disabled row shows Offline', () => {
    renderList({ ...failing, enable: false, lastError: '' });

    expect(screen.getByRole('button', { name: 'Offline' })).toBeTruthy();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Node offline.');
  });

  it('keeps the master pending fact for a disabled node', () => {
    renderList({ ...onlineNode, enable: false, configDirty: true });

    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. Configuration is waiting to sync.',
    );
  });

  it('marks a transitive sub-node with a forwarded Xray error as apply failed', () => {
    const reason = 'config refused: address already in use';
    renderList({
      ...onlineNode,
      transitive: true,
      xrayState: 'running',
      xrayError: reason,
      configDirty: false,
    });

    // Clean composed reason (F2), same as the direct-node ladder; the sub-node note stays.
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      'Apply failed. Configuration apply failed: address already in use Read-only sub-node.',
    );
  });

  // F1 parity: the stopped reason must resolve identically in the transitive ladder.
  it('names the stopped core for a transitive sub-node exactly like for a direct node', () => {
    renderList({ ...onlineNode, transitive: true, xrayState: 'stop' });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Stopped.');
  });

  it('marks a transitive sub-node without a reported Xray error as unknown', () => {
    renderList({ ...onlineNode, transitive: true, xrayState: 'running', configDirty: false });

    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Read-only sub-node.');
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
    expect(screen.queryByText('Apply failed')).toBeNull();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Node disabled.');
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
    expect(tag.getAttribute('aria-label')).toBe('Unknown. Node disabled.');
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
    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Node offline.');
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

    expect(configTag('Unknown').getAttribute('aria-label')).toBe('Unknown. Node offline.');
  });

  it('marks a node without a running Xray state as unknown', () => {
    renderList({ ...onlineNode, configDirty: false });

    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. No Xray state reported.',
    );
  });
});
