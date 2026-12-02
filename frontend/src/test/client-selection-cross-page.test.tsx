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
