import { useState } from 'react';
import { act, fireEvent, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import NodeList from '@/pages/nodes/NodeList';
import NodeNetworkSpeed from '@/pages/nodes/NodeNetworkSpeed';
import { NodeRecordSchema } from '@/schemas/node';
import { renderWithProviders } from './test-utils';
const noop = () => {};

describe('node metric availability', () => {
  it('does not present unavailable CPU as measured zero', () => {
    const node = NodeRecordSchema.parse({
      id: 1,
      name: 'edge',
      status: 'online',
      enable: true,
      cpuPct: 0,
      memPct: 44.4,
      uptimeSecs: 0,
      unavailableMetrics: ['cpu', 'uptime'],
    });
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
    expect(screen.queryByText('0.0%')).toBeNull();
    expect(screen.getAllByText('—').length).toBeGreaterThanOrEqual(2);
  });
  it.each([
    [undefined, '—'],
    [0, '0s'],
    [59, '59s'],
    [60, '1m'],
    [3600, '1h 0m'],
    [90000, '1d 1h'],
  ] as const)('shows zero CPU and renders uptime %s as %s', (uptimeSecs, expected) => {
    const node = NodeRecordSchema.parse({
      id: 1,
      name: 'edge',
      status: 'online',
      enable: true,
      telemetry: { sampledAt: Date.now(), cpuPct: 0, uptimeSecs },
    });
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
    expect(screen.getByText('0.0%')).not.toBeNull();
    const uptime = screen.getAllByRole('row')[1].querySelector('[data-label="Uptime"]');
    expect(uptime?.textContent).toBe(expected);
  });
});

describe('node network speed', () => {
  const controls = {
    selectedIds: [],
    onSelectionChange: noop,
    onAdd: noop,
    onMtls: noop,
    onEdit: noop,
    onDelete: noop,
    onProbe: noop,
    onToggleEnable: noop,
    onUpdateNode: noop,
    onUpdateSelected: noop,
    onRestart: noop,
  };
  it('renders current directions and preserves measured zero', () => {
    const node = NodeRecordSchema.parse({
      id: 1,
      name: 'edge',
      enable: true,
      status: 'online',
      lastHeartbeat: Math.floor(Date.now() / 1000),
      telemetry: { sampledAt: Date.now(), netDown: 2048, netUp: 0 },
    });
    function Fixture() {
      const [record, setRecord] = useState(node);
      return (
        <>
          <button
            type="button"
            onClick={() =>
              setRecord({
                ...record,
                telemetry: { sampledAt: Date.now() - 120_000, netDown: 2048, netUp: 0 },
              })
            }
          >
            Age sample
          </button>
          <NodeList {...controls} nodes={[record]} />
        </>
      );
    }
    renderWithProviders(<Fixture />);
    expect(screen.getByLabelText(/^download .*2\.00 KB\/s$/i).textContent).toContain('2.00 KB/s');
    expect(screen.getByLabelText(/^upload .*0 B\/s$/i).textContent).toContain('0 B/s');
    fireEvent.click(screen.getByText('Age sample'));
    expect(screen.getByLabelText(/^download .*—$/i).textContent).toContain('—');
  });

  it.each([-120, 120])('expires throughput with %s seconds of clock skew', (skew) => {
    vi.useFakeTimers();
    try {
      const node = NodeRecordSchema.parse({
        id: 1,
        name: 'edge',
        enable: true,
        status: 'online',
        lastHeartbeat: Math.floor(Date.now() / 1000) + skew,
        heartbeatAgeMillis: 250,
        netDown: 2048,
        netUp: 0,
      });
      renderWithProviders(<NodeNetworkSpeed node={node} receivedAt={Date.now()} />);
      expect(screen.getByLabelText(/^download .*2\.00 KB\/s$/i).textContent).toContain('2.00 KB/s');
      act(() => vi.advanceTimersByTime(30_000));
      expect(screen.getByLabelText(/^download .*—$/i).textContent).toContain('—');
    } finally {
      vi.useRealTimers();
    }
  });

  it('honors disabled, legacy, and transitive availability', () => {
    const base = { enable: true, status: 'online', lastHeartbeat: Math.floor(Date.now() / 1000) };
    renderWithProviders(
      <NodeList
        {...controls}
        nodes={[
          {
            ...base,
            id: 1,
            name: 'legacy',
            unavailableMetrics: ['netUp', 'netDown'],
            netDown: 0,
            netUp: 0,
          },
          { ...base, id: 2, name: 'disabled', enable: false, netDown: 123, netUp: 123 },
          { ...base, id: 3, name: 'descendant', transitive: true, netDown: 123, netUp: 123 },
        ]}
      />,
    );
    expect(screen.getAllByLabelText(/^download .*—$/i)).toHaveLength(3);
    expect(screen.getAllByLabelText(/^upload .*—$/i)).toHaveLength(3);
  });
});
