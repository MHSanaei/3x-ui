import { act, renderHook } from '@testing-library/react';
import { expect, it } from 'vitest';

import type { ClientRecord } from '@/hooks/useClients';
import { useClientSelection } from '@/pages/clients/useClientSelection';

function page(...clients: Array<Pick<ClientRecord, 'email' | 'subId'>>) {
  return new Map(clients.map((c) => [c.email, c as ClientRecord]));
}

// #7357: a client ticked on page 1 vanished from Subscription Links opened on page 2.
it('keeps records of clients selected on an earlier page', () => {
  const { result, rerender } = renderHook(({ rows }) => useClientSelection(rows), {
    initialProps: { rows: page({ email: 'alice', subId: 'sub-a' }) },
  });

  act(() => result.current.setSelectedRowKeys(['alice']));
  rerender({ rows: page({ email: 'bob', subId: 'sub-b' }) });
  act(() => result.current.setSelectedRowKeys((prev) => [...prev, 'bob']));

  expect(result.current.selectedRowKeys).toEqual(['alice', 'bob']);
  expect(result.current.selectedClients.map((c) => [c.email, c.subId])).toEqual([
    ['alice', 'sub-a'],
    ['bob', 'sub-b'],
  ]);
});

it('prefers the current page record over the one remembered at selection', () => {
  const { result, rerender } = renderHook(({ rows }) => useClientSelection(rows), {
    initialProps: { rows: page({ email: 'alice', subId: 'old' }) },
  });

  act(() => result.current.setSelectedRowKeys(['alice']));
  rerender({ rows: page({ email: 'alice', subId: 'new' }) });

  expect(result.current.selectedClients.map((c) => c.subId)).toEqual(['new']);
});

// While the list loads, useClients hands back a fresh empty array every render.
it('settles when the page rows are rebuilt on every render', () => {
  const { result, rerender } = renderHook(() => useClientSelection(new Map()));
  rerender();
  expect(result.current.selectedRowKeys).toEqual([]);
});

it('exports the edited record after the operator leaves the page it was edited on', () => {
  const { result, rerender } = renderHook(({ rows }) => useClientSelection(rows), {
    initialProps: { rows: page({ email: 'alice', subId: 'old' }) },
  });

  act(() => result.current.setSelectedRowKeys(['alice']));
  rerender({ rows: page({ email: 'alice', subId: 'regenerated' }) });
  rerender({ rows: page({ email: 'bob', subId: 'sub-b' }) });

  expect(result.current.selectedClients.map((c) => c.subId)).toEqual(['regenerated']);
});

it('selects and clears only the visible page, keeping other pages picks', () => {
  const { result, rerender } = renderHook(({ rows }) => useClientSelection(rows), {
    initialProps: { rows: page({ email: 'alice', subId: 'a' }, { email: 'amy', subId: 'm' }) },
  });

  act(() => result.current.setSelectedRowKeys(['alice', 'amy']));
  rerender({ rows: page({ email: 'bob', subId: 'b' }, { email: 'bea', subId: 'e' }) });
  expect([result.current.pageAllSelected, result.current.pageSomeSelected]).toEqual([false, false]);

  act(() => result.current.selectPage(true));
  expect(result.current.selectedRowKeys).toEqual(['alice', 'amy', 'bob', 'bea']);
  expect(result.current.pageAllSelected).toBe(true);

  act(() => result.current.selectPage(false));
  expect(result.current.selectedRowKeys).toEqual(['alice', 'amy']);
});
