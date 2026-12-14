import { fireEvent, screen } from '@testing-library/react';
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

describe('NodeList configuration sync', () => {
  it('reports a pending configuration independently of an online heartbeat', () => {
    renderList({ ...failing, status: 'online', lastError: '', configDirty: true });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(screen.getByText('Config sync pending')).toBeTruthy();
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
  });

  it('does not claim that older responses acknowledge the applied configuration', () => {
    renderList({ ...failing, status: 'online', lastError: '' });

    expect(screen.getByRole('button', { name: 'Online' })).toBeTruthy();
    expect(screen.queryByText('Config sync pending')).toBeNull();
  });
});
