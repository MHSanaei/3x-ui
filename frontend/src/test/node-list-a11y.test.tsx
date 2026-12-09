import { screen } from '@testing-library/react';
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

describe('NodeList configuration sync', () => {
  it('reports a pending configuration independently of an online heartbeat', () => {
    renderList({ ...failing, status: 'online', lastError: '', configDirty: true });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(screen.getByText('Config sync pending')).toBeTruthy();
  });

  it('shows a paused tag instead of a pending warning for a disabled node', () => {
    renderList({ ...failing, enable: false, status: 'offline', lastError: '', configDirty: true });

    expect(screen.getByText('Config sync paused')).toBeTruthy();
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });

  it('does not claim that older responses acknowledge the applied configuration', () => {
    renderList({ ...failing, status: 'online', lastError: '' });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });
});
