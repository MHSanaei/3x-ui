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

const onlineNode: NodeRecord = { ...failing, status: 'online', lastError: '' };

function configTag(label: string): HTMLElement {
  return screen.getByText(label);
}

describe('NodeList configuration status', () => {
  it('reports a pending configuration independently of an online heartbeat', () => {
    renderList({ ...onlineNode, configDirty: true });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. The node has not confirmed the configuration this master sent.',
    );
  });

  it('reports a pending configuration without a running Xray state', () => {
    renderList({ ...onlineNode, xrayState: 'stop', configDirty: true });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. The node has not confirmed the configuration this master sent.',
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
      'Up to date. The master has no configuration changes waiting for this node, and the node reports its Xray running without an apply error.',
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
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      `Apply failed. The node is not running the configuration this master sent: ${reason} The node has not confirmed the configuration this master sent.`,
    );
  });

  it('explains an apply failure even when the node reports no reason', () => {
    renderList({ ...onlineNode, xrayState: 'error', xrayError: '', configDirty: false });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      'Apply failed. The node is not running the configuration this master sent.',
    );
  });

  it('marks a node reporting an Xray error as apply failed', () => {
    const reason = 'core exited during startup';
    renderList({ ...onlineNode, xrayState: 'error', xrayError: reason, configDirty: false });

    expect(screen.getByText('Online (Xray Error)')).toBeTruthy();
    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      `Apply failed. The node is not running the configuration this master sent: ${reason}`,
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

  it('keeps the stopped status label and treats the configuration as unknown', () => {
    renderList({ ...onlineNode, xrayState: 'stop' });

    expect(screen.getByText('Online (Stopped)')).toBeTruthy();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. The node has not reported a running Xray state.',
    );
  });

  it('opens the apply-failed reason on keyboard focus', async () => {
    const reason = 'config refused: address already in use';
    renderList({ ...onlineNode, xrayState: 'running', xrayError: reason });

    const tag = configTag('Apply failed');
    expect(tag.getAttribute('tabindex')).toBe('0');
    fireEvent.focus(tag);

    expect((await screen.findByRole('tooltip')).textContent).toContain(reason);
  });

  it('marks an offline node as unknown and explains why', () => {
    renderList({ ...failing, lastError: '' });

    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. The node is not online, so it has not reported its configuration status.',
    );
  });

  it('keeps the master pending fact for an offline node', () => {
    renderList({ ...failing, lastError: '', configDirty: true });

    expect(screen.getByRole('button', { name: 'Offline' })).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. The node has not confirmed the configuration this master sent.',
    );
  });

  it('marks a disabled node as unknown even when its panel is reachable', () => {
    renderList({ ...onlineNode, enable: false, xrayState: 'running', configDirty: false });

    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. Configuration status is unavailable while the node is disabled.',
    );
  });

  it('keeps the master pending fact for a disabled node', () => {
    renderList({ ...onlineNode, enable: false, configDirty: true });

    expect(screen.getByText('Disabled')).toBeTruthy();
    expect(configTag('Config sync pending').getAttribute('aria-label')).toBe(
      'Config sync pending. The node has not confirmed the configuration this master sent.',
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

    expect(configTag('Apply failed').getAttribute('aria-label')).toBe(
      `Apply failed. The node is not running the configuration this master sent: ${reason} Pending configuration is not tracked for a read-only sub-node; its Status column shows the Xray state it reports.`,
    );
  });

  it('marks a transitive sub-node without a reported Xray error as unknown', () => {
    renderList({ ...onlineNode, transitive: true, xrayState: 'running', configDirty: false });

    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. Pending configuration is not tracked for a read-only sub-node; its Status column shows the Xray state it reports.',
    );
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
    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. Configuration status is unavailable while the node is disabled.',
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
    expect(tag.getAttribute('aria-label')).toBe(
      'Unknown. Configuration status is unavailable while the node is disabled.',
    );
    fireEvent.focus(tag);
    expect((await screen.findByRole('tooltip')).textContent).toBe(
      'Configuration status is unavailable while the node is disabled.',
    );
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
    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. The node is not online, so it has not reported its configuration status.',
    );
  });

  it('marks a node without a running Xray state as unknown', () => {
    renderList({ ...onlineNode, configDirty: false });

    expect(configTag('Unknown').getAttribute('aria-label')).toBe(
      'Unknown. The node has not reported a running Xray state.',
    );
  });
});
