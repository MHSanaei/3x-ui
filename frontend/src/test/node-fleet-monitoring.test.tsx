import { act, fireEvent, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { expect, it, vi } from 'vitest';
import NodeList from '@/pages/nodes/NodeList';
import type { NodeRecord } from '@/schemas/node';
import { renderWithProviders } from './test-utils';

const counts = {
  inboundCount: 1,
  clientCount: 2,
  activeCount: 2,
  disabledCount: 0,
  depletedCount: 0,
  onlineCount: 1,
};
const noop = () => {};
const actions = {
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

it('hides Master and All nodes without a remote, even with fresh Master telemetry', async () => {
  const onAdd = vi.fn();
  const sampledAt = Date.now();
  function list(nodes: NodeRecord[]) {
    return (
      <NodeList
        {...actions}
        onAdd={onAdd}
        nodes={nodes}
        master={{ counts, telemetry: { sampledAt, cpuPct: 31 } }}
        fleet={counts}
        selectedIds={[]}
        onSelectionChange={noop}
      />
    );
  }
  const view = renderWithProviders(list([]));
  expect(screen.getAllByRole('row')).toHaveLength(2);
  expect(screen.queryByRole('searchbox')).toBeNull();
  expect(screen.queryByText('All nodes')).toBeNull();
  expect(screen.queryByRole('rowheader', { name: 'Master' })).toBeNull();
  expect(screen.queryByRole('switch')).toBeNull();
  await userEvent.click(screen.getByRole('button', { name: /add node/i }));
  expect(onAdd).toHaveBeenCalledOnce();
  view.rerender(list([{ id: 1, name: 'disabled edge', enable: false, status: 'online' }]));
  const rows = screen.getAllByRole('row');
  expect(rows[1].textContent).toContain('All nodes');
  expect(rows[1].textContent).toContain('1/2 reporting');
  expect(rows[2].textContent).toContain('Master');
  expect(rows[3].textContent).toContain('disabled edge');
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'unmatched' } });
  expect(screen.getAllByRole('row')).toHaveLength(3);
  expect(screen.getByText('1/2 reporting')).toBeTruthy();
  view.rerender(list([]));
  expect(screen.getAllByRole('row')).toHaveLength(2);
  expect(screen.queryByText(/totals use reporting nodes/)).toBeNull();
});

it('keeps the column headings over an empty-state row until a remote is registered', () => {
  function list(nodes: NodeRecord[]) {
    return (
      <NodeList
        {...actions}
        nodes={nodes}
        master={{ counts }}
        fleet={counts}
        selectedIds={[]}
        onSelectionChange={noop}
      />
    );
  }
  const view = renderWithProviders(list([]));
  const table = within(screen.getByRole('table'));
  expect(table.getByRole('columnheader', { name: 'Status' })).toBeTruthy();
  expect(table.getByRole('cell', { name: 'Nothing here yet' })).toBeTruthy();
  view.rerender(list([{ id: 1, name: 'edge', enable: true, status: 'online' }]));
  expect(screen.queryByText('Nothing here yet')).toBeNull();
  expect(screen.getByRole('rowheader', { name: 'edge' })).toBeTruthy();
});

it('expires only the stale host and keeps weighted RAM and live byte rates separate', () => {
  vi.useFakeTimers();
  try {
    const now = Date.now();
    renderWithProviders(
      <NodeList
        {...actions}
        selectedIds={[]}
        onSelectionChange={noop}
        nodesUpdatedAt={now}
        nodes={[
          {
            id: 1,
            name: 'edge',
            enable: true,
            status: 'online',
            telemetry: {
              sampledAt: now - 29_500,
              sampleAgeMillis: 29_500,
              memUsedBytes: 4 * 2 ** 30,
              memTotalBytes: 16 * 2 ** 30,
              netDown: 1024,
              tcpCount: 0,
              cpuPct: 20,
              logicalCores: 4,
            },
          },
        ]}
        master={{
          counts,
          telemetry: {
            sampledAt: now,
            sampleAgeMillis: 0,
            memUsedBytes: 6 * 2 ** 30,
            memTotalBytes: 8 * 2 ** 30,
            cpuPct: 40,
            logicalCores: 8,
            netDown: 2048,
            tcpCount: 10,
          },
        }}
        fleet={counts}
      />,
    );
    const fleet = () => within(screen.getByRole('row', { name: /All nodes/ }));
    expect(fleet().getByText(/10 GB \/ 24 GB · 41.7%/)).toBeTruthy();
    expect(fleet().getByText('30.0%')).toBeTruthy();
    expect(fleet().getByLabelText(/download 3.00 KB\/s/i)).toBeTruthy();
    act(() => vi.advanceTimersByTime(501));
    expect(fleet().getByText('1/2 reporting')).toBeTruthy();
    expect(fleet().getByText('40.0%')).toBeTruthy();
    expect(fleet().getByLabelText(/download 2.00 KB\/s/i)).toBeTruthy();
    expect(
      within(screen.getByRole('row', { name: /edge/ })).getByLabelText(/download —/i),
    ).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});
