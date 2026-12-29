import { act, fireEvent, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { expect, it, vi } from 'vitest';
import NodeList from '@/pages/nodes/NodeList';
import NodeSummary from '@/pages/nodes/NodeSummary';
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

it('lists registered nodes only, with no All or Master row', async () => {
  const onAdd = vi.fn();
  function list(nodes: NodeRecord[]) {
    return (
      <NodeList
        {...actions}
        onAdd={onAdd}
        nodes={nodes}
        selectedIds={[]}
        onSelectionChange={noop}
      />
    );
  }
  const view = renderWithProviders(list([]));
  expect(screen.getAllByRole('row')).toHaveLength(2);
  expect(screen.queryByRole('searchbox')).toBeNull();
  await userEvent.click(screen.getByRole('button', { name: /add node/i }));
  expect(onAdd).toHaveBeenCalledOnce();
  view.rerender(list([{ id: 1, name: 'disabled edge', enable: false, status: 'online' }]));
  const rows = screen.getAllByRole('row');
  expect(rows).toHaveLength(2);
  expect(within(rows[1]).getByRole('rowheader', { name: 'disabled edge' })).toBeTruthy();
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'unmatched' } });
  expect(screen.getByRole('cell', { name: 'Nothing here yet' })).toBeTruthy();
});

it('keeps the column headings over an empty-state row until a remote is registered', () => {
  function list(nodes: NodeRecord[]) {
    return <NodeList {...actions} nodes={nodes} selectedIds={[]} onSelectionChange={noop} />;
  }
  const view = renderWithProviders(list([]));
  const table = within(screen.getByRole('table'));
  expect(table.getByRole('columnheader', { name: 'Status' })).toBeTruthy();
  expect(table.getByRole('cell', { name: 'Nothing here yet' })).toBeTruthy();
  view.rerender(list([{ id: 1, name: 'edge', enable: true, status: 'online' }]));
  expect(screen.queryByText('Nothing here yet')).toBeNull();
  expect(screen.getByRole('rowheader', { name: 'edge' })).toBeTruthy();
});

it('totals clients and live throughput in the summary, dropping a node once its sample is stale', () => {
  vi.useFakeTimers();
  try {
    const now = Date.now();
    const node = (id: number, name: string, age: number, netDown: number): NodeRecord => ({
      id,
      name,
      enable: true,
      status: 'online',
      telemetry: { sampledAt: now - age, sampleAgeMillis: age, netUp: 0, netDown },
    });
    const nodes = [node(1, 'aging', 29_500, 1024), node(2, 'fresh', 0, 2048)];
    renderWithProviders(
      <>
        <NodeSummary
          nodes={nodes}
          fleet={{ ...counts, clientCount: 7100, onlineCount: 210 }}
          nodesUpdatedAt={now}
        />
        <NodeList
          {...actions}
          nodes={nodes}
          nodesUpdatedAt={now}
          selectedIds={[]}
          onSelectionChange={noop}
        />
      </>,
    );
    const card = within(document.querySelector('.summary-card') as HTMLElement);
    const tile = (title: string, part: 'value' | 'suffix') =>
      (card.getByText(title).closest('.ant-statistic') as HTMLElement).querySelector(
        '.ant-statistic-content-' + part,
      )?.textContent;
    expect(tile('Clients', 'value')).toBe('7,100');
    expect(card.getByRole('img', { name: '210 Online' }).textContent).toBe('210');
    expect(tile('Network speed', 'value')).toContain('3.00 KB/s');
    act(() => vi.advanceTimersByTime(501));
    expect(tile('Network speed', 'value')).toContain('2.00 KB/s');
    expect(
      within(screen.getByRole('row', { name: /aging/ })).getByLabelText(/download —/i),
    ).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

it('selects every update-eligible node with one button, and clears with the same button', async () => {
  const onSelectionChange = vi.fn();
  const nodes: NodeRecord[] = [
    { id: 1, name: 'online-a', enable: true, status: 'online', panelVersion: 'v3.13.0' },
    { id: 2, name: 'offline', enable: true, status: 'offline', panelVersion: 'v3.13.0' },
    { id: 3, name: 'disabled', enable: false, status: 'online', panelVersion: 'dev+abcdef12' },
    {
      id: 4,
      name: 'online-b',
      enable: true,
      status: 'online',
      guid: 'b',
      key: 'b',
      panelVersion: 'dev+abcdef12',
    },
    {
      id: 0,
      name: 'child',
      guid: 'c',
      key: 'c',
      parentKey: 'b',
      transitive: true,
      status: 'online',
      panelVersion: 'v3.13.0',
    },
  ];
  function list(selectedIds: number[]) {
    return (
      <NodeList
        {...actions}
        nodes={nodes}
        selectedIds={selectedIds}
        onSelectionChange={onSelectionChange}
      />
    );
  }
  const view = renderWithProviders(list([]));
  await userEvent.click(screen.getByRole('button', { name: 'Select all' }));
  expect(onSelectionChange).toHaveBeenLastCalledWith([1, 4]);
  view.rerender(list([1, 4]));
  expect(screen.getByRole('button', { name: 'Update Selected (2)' })).toBeTruthy();
  await userEvent.click(screen.getByRole('button', { name: 'Clear selection' }));
  expect(onSelectionChange).toHaveBeenLastCalledWith([]);
});

it('colours the status label green only for a healthy online node', () => {
  renderWithProviders(
    <NodeList
      {...actions}
      nodes={[
        { id: 1, name: 'healthy', enable: true, status: 'online' },
        { id: 2, name: 'xray-down', enable: true, status: 'online', xrayState: 'error' },
        { id: 3, name: 'unreachable', enable: true, status: 'offline' },
      ]}
      selectedIds={[]}
      onSelectionChange={noop}
    />,
  );
  const healthy = (name: string) =>
    within(screen.getByRole('row', { name: new RegExp(name) }))
      .getByText(/Online|Offline/)
      .closest('button')
      ?.classList.contains('node-status-healthy');
  expect(healthy('healthy')).toBe(true);
  expect(healthy('xray-down')).toBe(false);
  expect(healthy('unreachable')).toBe(false);
});

it('offers no selection for a single node: its own update action is enough', () => {
  function list(nodes: NodeRecord[]) {
    return <NodeList {...actions} nodes={nodes} selectedIds={[]} onSelectionChange={noop} />;
  }
  const one: NodeRecord = {
    id: 1,
    name: 'only',
    enable: true,
    status: 'online',
    guid: 'a',
    key: 'a',
    panelVersion: 'v3.13.0',
  };
  const view = renderWithProviders(
    list([
      one,
      {
        id: 0,
        name: 'child',
        guid: 'c',
        key: 'c',
        parentKey: 'a',
        transitive: true,
        panelVersion: 'v3.13.0',
      },
    ]),
  );
  expect(screen.queryByRole('checkbox')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Select all' })).toBeNull();
  view.rerender(
    list([
      one,
      { id: 2, name: 'second', enable: true, status: 'online', panelVersion: 'dev+abcdef12' },
    ]),
  );
  expect(screen.getAllByRole('checkbox')).toHaveLength(2);
  expect(screen.getByRole('button', { name: 'Select all' })).toBeTruthy();
});

it('excludes missing, unknown, and ambiguous 3.4.0 versions from selection, badges, and row updates', async () => {
  const onSelectionChange = vi.fn();
  const nodes: NodeRecord[] = [
    { id: 1, name: 'stable-ok', enable: true, status: 'online', panelVersion: 'v3.13.0' },
    { id: 2, name: 'dev-ok', enable: true, status: 'online', panelVersion: 'dev+abcdef12' },
    { id: 3, name: 'missing-ver', enable: true, status: 'online' },
    { id: 4, name: 'unknown-ver', enable: true, status: 'online', panelVersion: 'custom-1.0' },
    { id: 5, name: 'ambiguous-340', enable: true, status: 'online', panelVersion: '3.4.0' },
  ];
  renderWithProviders(
    <NodeList
      {...actions}
      nodes={nodes}
      latestVersions={{ stable: 'v3.14.0', dev: 'dev+99999999' }}
      selectedIds={[]}
      onSelectionChange={onSelectionChange}
    />,
  );

  await userEvent.click(screen.getByRole('button', { name: 'Select all' }));
  expect(onSelectionChange).toHaveBeenLastCalledWith([1, 2]);
  expect(screen.getAllByRole('button', { name: 'Update available' })).toHaveLength(2);

  for (const name of ['missing-ver', 'unknown-ver', 'ambiguous-340']) {
    const row = screen.getByRole('row', { name: new RegExp(name) });
    expect(within(row).queryByRole('button', { name: 'Update available' })).toBeNull();
    const btn = within(row).getByRole('button', {
      name: /Managed channel updates require panel v3\.4\.1\+/,
    }) as HTMLButtonElement;
    expect(btn.disabled).toBe(true);
  }
});

it('finds a disabled node under the status its row shows and under Disabled', async () => {
  const nodes: NodeRecord[] = [
    { id: 1, name: 'up', enable: true, status: 'online' },
    { id: 2, name: 'off-and-down', enable: false, status: 'offline' },
  ];
  renderWithProviders(
    <NodeList {...actions} nodes={nodes} selectedIds={[]} onSelectionChange={noop} />,
  );
  expect(
    within(screen.getByRole('row', { name: /off-and-down/ })).getByText('Offline'),
  ).toBeTruthy();
  for (const status of ['Offline', 'Disabled']) {
    fireEvent.mouseDown(screen.getByRole('combobox', { name: 'Status' }));
    fireEvent.click(await screen.findByTitle(status));
    expect(screen.queryByRole('row', { name: /off-and-down/ })).toBeTruthy();
    expect(screen.queryByRole('row', { name: /^up/ })).toBeNull();
  }
});
