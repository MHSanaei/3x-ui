import { fireEvent, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { beforeEach, describe, expect, it } from 'vitest';

import InboundList from '@/pages/inbounds/list/InboundList';
import type { DBInboundRecord, InboundListProps } from '@/pages/inbounds/list/types';

import { renderWithProviders } from './test-utils';

const STORAGE_KEY = 'inboundsSortState';
const noop = () => {};

function inbound(id: number, port: number): DBInboundRecord {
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
  };
}

const rows = [inbound(1, 3000), inbound(2, 1000), inbound(3, 2000)];

function renderList() {
  const props: InboundListProps = {
    dbInbounds: rows,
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
    onBulkDelete: async () => true,
  };
  return renderWithProviders(
    <MemoryRouter>
      <InboundList {...props} />
    </MemoryRouter>,
  );
}

function bodyPorts() {
  return screen
    .getAllByRole('row')
    .slice(1)
    .map((row) => within(row).queryByText(/^[123]000$/)?.textContent);
}

beforeEach(() => {
  localStorage.clear();
});

describe('InboundList sort persistence', () => {
  it('keeps the chosen sort after the list is remounted', () => {
    const first = renderList();
    expect(bodyPorts()).toEqual(['3000', '1000', '2000']);

    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    expect(bodyPorts()).toEqual(['1000', '2000', '3000']);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '{}')).toEqual({
      columnKey: 'port',
      order: 'ascend',
    });
    first.unmount();

    renderList();
    expect(bodyPorts()).toEqual(['1000', '2000', '3000']);
  });

  it('starts unsorted when the saved column is not shown', () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ columnKey: 'node', order: 'ascend' }));
    renderList();

    expect(bodyPorts()).toEqual(['3000', '1000', '2000']);
  });

  it('starts unsorted when the saved value is malformed', () => {
    localStorage.setItem(STORAGE_KEY, '{"columnKey":7,"order":"sideways"}');
    renderList();

    expect(bodyPorts()).toEqual(['3000', '1000', '2000']);
  });

  it('forgets the sort once it is cleared', () => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ columnKey: 'port', order: 'descend' }));
    renderList();
    expect(bodyPorts()).toEqual(['3000', '2000', '1000']);

    fireEvent.click(screen.getByRole('columnheader', { name: 'Port' }));
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    expect(bodyPorts()).toEqual(['3000', '1000', '2000']);
  });
});
