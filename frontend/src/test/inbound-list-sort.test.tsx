import { fireEvent, render, screen, within } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import InboundList from '@/pages/inbounds/list/InboundList';
import { readInboundSort, writeInboundSort } from '@/pages/inbounds/list/sortState';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import type { DBInboundRecord, InboundListProps } from '@/pages/inbounds/list/types';
import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient } from './test-utils';

const STORAGE_KEY = 'inboundsSortState';
const noop = () => {};

function inbound(
  id: number,
  port: number,
  overrides: Partial<DBInboundRecord> = {},
): DBInboundRecord {
  return {
    id,
    enable: true,
    remark: `ib-${id}`,
    subSortIndex: 1,
    port,
    protocol: 'socks',
    up: 0,
    down: 0,
    total: 0,
    expiryTime: 0,
    _expiryTime: null,
    settings: {},
    streamSettings: {},
    ...overrides,
  };
}

// Intentionally non-ID server-provided order (ids 30, 10, 20; ports 2000, 3000, 1000).
const nonIdServerRows = [inbound(30, 2000), inbound(10, 3000), inbound(20, 1000)];

function makeProps(overrides: Partial<InboundListProps> = {}): InboundListProps {
  return {
    dbInbounds: nonIdServerRows,
    clientCount: {},
    clientCountsPending: false,
    onlineClients: [],
    lastOnlineMap: {},
    inboundSpeed: {},
    expireDiff: 0,
    trafficDiff: 0,
    pageSize: 50,
    isMobile: false,
    subEnable: false,
    nodesById: new Map(),
    hasActiveNode: false,
    hosts: [],
    onAddInbound: noop,
    onGeneralAction: noop,
    onRowAction: noop,
    onSwitchEnable: noop,
    onBulkDelete: async () => true,
    ...overrides,
  };
}

function renderList(overrides: Partial<InboundListProps> = {}) {
  const queryClient = makeTestQueryClient();
  return render(<InboundList {...makeProps(overrides)} />, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={queryClient}>
        <AntdRootConfig>
          <ThemeProvider>
            <MemoryRouter>{children}</MemoryRouter>
          </ThemeProvider>
        </AntdRootConfig>
      </QueryClientProvider>
    ),
  });
}

function bodyPorts() {
  return screen
    .getAllByRole('row')
    .slice(1)
    .map((row) => within(row).queryByText(/^[1-9]000$/)?.textContent);
}

function bodyIds() {
  return screen
    .getAllByRole('row')
    .slice(1)
    .map((row) => row.getAttribute('data-row-key'));
}

beforeEach(() => {
  localStorage.clear();
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('sortState storage helpers', () => {
  it('returns null when unset, malformed JSON, invalid direction, or non-string/empty key', () => {
    expect(readInboundSort()).toBeNull();

    localStorage.setItem(STORAGE_KEY, '{not-json');
    expect(readInboundSort()).toBeNull();

    localStorage.setItem(STORAGE_KEY, JSON.stringify({ columnKey: 'port', order: 'sideways' }));
    expect(readInboundSort()).toBeNull();

    localStorage.setItem(STORAGE_KEY, JSON.stringify({ columnKey: 7, order: 'ascend' }));
    expect(readInboundSort()).toBeNull();

    localStorage.setItem(STORAGE_KEY, JSON.stringify({ columnKey: '', order: 'descend' }));
    expect(readInboundSort()).toBeNull();
  });

  it('handles blocked localStorage gracefully without throwing', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });
    vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });

    expect(readInboundSort()).toBeNull();
    expect(() => writeInboundSort({ columnKey: 'port', order: 'descend' })).not.toThrow();
    expect(() => writeInboundSort(null)).not.toThrow();
  });
});

describe('InboundList sort persistence', () => {
  it('persists ascending and descending sort across remount and restores non-ID server default on clear or reset', () => {
    const first = renderList();
    expect(bodyIds()).toEqual(['30', '10', '20']);
    expect(bodyPorts()).toEqual(['2000', '3000', '1000']);
    expect(screen.queryByTestId('inbound-reset-sort')).toBeNull();

    // First click -> ascending.
    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    expect(bodyPorts()).toEqual(['1000', '2000', '3000']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual({
      columnKey: 'port',
      order: 'ascend',
    });

    // Second click -> descending.
    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    expect(bodyPorts()).toEqual(['3000', '2000', '1000']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual({
      columnKey: 'port',
      order: 'descend',
    });
    first.unmount();

    // Remount preserves descending sort.
    const second = renderList();
    expect(bodyPorts()).toEqual(['3000', '2000', '1000']);
    expect(screen.getByTestId('inbound-reset-sort')).toBeTruthy();

    // Reset button restores the non-ID server order (30, 10, 20), not ID order (10, 20, 30).
    fireEvent.click(screen.getByTestId('inbound-reset-sort'));
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    expect(bodyIds()).toEqual(['30', '10', '20']);
    expect(screen.queryByTestId('inbound-reset-sort')).toBeNull();

    // Explicit header sort cycle back to unsorted also restores non-ID server order.
    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    expect(bodyIds()).toEqual(['30', '10', '20']);
    second.unmount();
  });

  it('falls back to non-ID server order when storage is malformed or blocked', () => {
    localStorage.setItem(STORAGE_KEY, '{broken');
    const first = renderList();
    expect(bodyIds()).toEqual(['30', '10', '20']);
    first.unmount();

    const origGet = Storage.prototype.getItem;
    const origSet = Storage.prototype.setItem;
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(function (
      this: Storage,
      key: string,
    ) {
      if (key === STORAGE_KEY) throw new DOMException('blocked', 'SecurityError');
      return origGet.call(this, key);
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (
      this: Storage,
      key: string,
      value: string,
    ) {
      if (key === STORAGE_KEY) throw new DOMException('blocked', 'SecurityError');
      return origSet.call(this, key, value);
    });
    renderList();
    expect(bodyIds()).toEqual(['30', '10', '20']);
    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    expect(bodyPorts()).toEqual(['1000', '2000', '3000']);
  });

  it('preserves a saved conditional-column sort while hidden, restores it when shown, and allows resetting while hidden', () => {
    const nodeRows = [
      inbound(30, 2000, { nodeId: 2 }),
      inbound(10, 3000, { nodeId: null }),
      inbound(20, 1000, { nodeId: 1 }),
    ];
    const nodes = new Map<number, NodeRecord>([
      [1, { id: 1, name: 'Alpha' } as NodeRecord],
      [2, { id: 2, name: 'Zulu' } as NodeRecord],
    ]);
    const saved = { columnKey: 'node', order: 'descend' as const };
    localStorage.setItem(STORAGE_KEY, JSON.stringify(saved));

    // Conditional node column is initially absent: render server order, keep preference, show reset control.
    const { rerender, unmount } = renderList({
      dbInbounds: nodeRows,
      hasActiveNode: false,
      nodesById: new Map(),
    });
    expect(bodyIds()).toEqual(['30', '10', '20']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual(saved);
    expect(screen.getByTestId('inbound-reset-sort')).toBeTruthy();

    // Once the node column becomes available, the saved descending node sort takes effect.
    rerender(
      <InboundList
        {...makeProps({ dbInbounds: nodeRows, hasActiveNode: true, nodesById: nodes })}
      />,
    );
    expect(bodyIds()).toEqual(
      ['30', '10', '20'].sort((a, b) => {
        const label = (id: string) =>
          id === '30' ? 'Zulu' : id === '20' ? 'Alpha' : 'Local panel';
        return label(b).localeCompare(label(a), undefined, { numeric: true, sensitivity: 'base' });
      }),
    );
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual(saved);
    unmount();

    // Resetting while the saved column is hidden clears storage and prevents re-applying when shown.
    const hidden = renderList({ dbInbounds: nodeRows, hasActiveNode: false, nodesById: new Map() });
    fireEvent.click(screen.getByTestId('inbound-reset-sort'));
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    expect(screen.queryByTestId('inbound-reset-sort')).toBeNull();
    hidden.rerender(
      <InboundList
        {...makeProps({ dbInbounds: nodeRows, hasActiveNode: true, nodesById: nodes })}
      />,
    );
    expect(bodyIds()).toEqual(['30', '10', '20']);
  });

  it('does not clear or overwrite saved sort during pagination or filtering, even when the saved column is hidden', () => {
    const pagedRows = [inbound(40, 4000), inbound(30, 2000), inbound(10, 3000), inbound(20, 1000)];
    const hiddenSaved = { columnKey: 'node', order: 'ascend' as const };
    localStorage.setItem(STORAGE_KEY, JSON.stringify(hiddenSaved));

    const first = renderList({ dbInbounds: pagedRows, pageSize: 2, hasActiveNode: false });
    expect(bodyIds()).toEqual(['40', '30']);

    // Paginating triggers Table onChange with extra.action='paginate' and must not clear storage.
    const nextPage = document.querySelector('.ant-pagination-item-2 a');
    expect(nextPage).toBeTruthy();
    fireEvent.click(nextPage!);
    expect(bodyIds()).toEqual(['10', '20']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual(hiddenSaved);

    // Filtering via search input must also preserve the saved sort.
    fireEvent.change(screen.getByLabelText('Search'), { target: { value: '3000' } });
    expect(bodyIds()).toEqual(['10']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual(hiddenSaved);
    first.unmount();

    // Visible sort also stays intact across pagination.
    const visibleSaved = { columnKey: 'port', order: 'descend' as const };
    localStorage.setItem(STORAGE_KEY, JSON.stringify(visibleSaved));
    renderList({ dbInbounds: pagedRows, pageSize: 2 });
    expect(bodyPorts()).toEqual(['4000', '3000']);
    const visibleNextPage = document.querySelector('.ant-pagination-item-2 a');
    expect(visibleNextPage).toBeTruthy();
    fireEvent.click(visibleNextPage!);
    expect(bodyPorts()).toEqual(['2000', '1000']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual(visibleSaved);
  });

  it('preserves server-provided mobile card order regardless of saved desktop sort', () => {
    const saved = { columnKey: 'port', order: 'ascend' as const };
    localStorage.setItem(STORAGE_KEY, JSON.stringify(saved));
    renderList({ isMobile: true });

    const cardIds = Array.from(document.querySelectorAll('.inbound-card .card-id')).map(
      (el) => el.textContent,
    );
    expect(cardIds).toEqual(['#30', '#10', '#20']);
    expect(screen.queryByTestId('inbound-reset-sort')).toBeNull();
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual(saved);
  });
});
