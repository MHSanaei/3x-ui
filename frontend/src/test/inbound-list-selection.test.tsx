import { fireEvent, render, screen } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { describe, expect, it, vi } from 'vitest';

import InboundList from '@/pages/inbounds/list/InboundList';
import type { DBInboundRecord } from '@/pages/inbounds/list/types';
import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';

import { makeTestQueryClient } from './test-utils';

function inbound(id: number, remark: string): DBInboundRecord {
  return {
    id,
    remark,
    enable: true,
    subSortIndex: 1,
    port: 1000 + id,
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

const [alpha, beta, gamma] = [inbound(1, 'alpha'), inbound(2, 'beta'), inbound(3, 'gamma')];

function setup(isMobile: boolean) {
  const onBulkDelete = vi.fn(async (_ids: number[]) => false);
  const queryClient = makeTestQueryClient();
  const list = (dbInbounds: DBInboundRecord[]) => (
    <QueryClientProvider client={queryClient}>
      <AntdRootConfig>
        <ThemeProvider>
          <MemoryRouter>
            <InboundList
              dbInbounds={dbInbounds}
              clientCount={{}}
              clientCountsPending={false}
              onlineClients={[]}
              lastOnlineMap={{}}
              inboundSpeed={{}}
              expireDiff={0}
              trafficDiff={0}
              pageSize={50}
              isMobile={isMobile}
              subEnable={false}
              nodesById={new Map()}
              hasActiveNode={false}
              hosts={[]}
              onAddInbound={() => {}}
              onGeneralAction={() => {}}
              onRowAction={() => {}}
              onBulkDelete={onBulkDelete}
            />
          </MemoryRouter>
        </ThemeProvider>
      </AntdRootConfig>
    </QueryClientProvider>
  );
  const view = render(list([alpha, beta, gamma]));
  return {
    onBulkDelete,
    showRows: (rows: DBInboundRecord[]) => view.rerender(list(rows)),
    search: (value: string) =>
      fireEvent.change(screen.getByRole('textbox', { name: 'Search' }), { target: { value } }),
  };
}

// Box 0 is "select all"; the rows follow in list order.
const box = (index: number) => screen.getAllByRole<HTMLInputElement>('checkbox')[index];
const deleteButton = () => screen.queryByRole('button', { name: 'Delete' });

describe.each([
  ['the table', false],
  ['the cards', true],
])('bulk selection in %s', (_name, isMobile) => {
  it('deletes only inbounds the search still shows', () => {
    const { onBulkDelete, search } = setup(isMobile);
    fireEvent.click(box(1));
    fireEvent.click(box(2));
    search('beta');

    expect(screen.queryByText('alpha')).toBeNull();
    expect(box(0).checked).toBe(true);
    fireEvent.click(deleteButton()!);
    expect(onBulkDelete).toHaveBeenCalledWith([beta.id]);
  });

  it('offers no delete once every selected inbound is gone', () => {
    const { showRows } = setup(isMobile);
    fireEvent.click(box(1));
    expect(deleteButton()).not.toBeNull();
    showRows([beta, gamma]);

    expect(deleteButton()).toBeNull();
    expect(box(0).checked).toBe(false);
  });
});
