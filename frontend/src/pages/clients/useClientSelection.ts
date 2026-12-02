import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { SetStateAction } from 'react';

import type { ClientRecord } from '@/hooks/useClients';

// The list is paged server-side, so each selected email keeps the record it was
// picked from; bulk actions that need row data then see other pages too (#7357).
export function useClientSelection(pageRows: Map<string, ClientRecord>) {
  const [selection, setSelection] = useState<Map<string, ClientRecord | undefined>>(
    () => new Map(),
  );
  const pageRowsRef = useRef(pageRows);
  useEffect(() => {
    pageRowsRef.current = pageRows;
  }, [pageRows]);

  // An edit (e.g. a regenerated subId) must not leave a stale remembered record.
  const [refreshedFrom, setRefreshedFrom] = useState(pageRows);
  if (refreshedFrom !== pageRows) {
    setRefreshedFrom(pageRows);
    let next: Map<string, ClientRecord | undefined> | null = null;
    for (const [email, remembered] of selection) {
      const fresh = pageRows.get(email);
      if (fresh && fresh !== remembered) {
        next ??= new Map(selection);
        next.set(email, fresh);
      }
    }
    if (next) setSelection(next);
  }

  const selectedRowKeys = useMemo(() => [...selection.keys()], [selection]);

  const setSelectedRowKeys = useCallback((next: SetStateAction<string[]>) => {
    setSelection((prev) => {
      const emails = typeof next === 'function' ? next([...prev.keys()]) : next;
      const out = new Map<string, ClientRecord | undefined>();
      for (const email of emails) {
        out.set(email, pageRowsRef.current.get(email) ?? prev.get(email));
      }
      return out;
    });
  }, []);

  const selectPage = useCallback(
    (checked: boolean) => {
      setSelectedRowKeys((prev) => {
        if (!checked) return prev.filter((email) => !pageRowsRef.current.has(email));
        const next = new Set(prev);
        for (const email of pageRowsRef.current.keys()) next.add(email);
        return [...next];
      });
    },
    [setSelectedRowKeys],
  );

  const selectedClients = useMemo(() => {
    const out: ClientRecord[] = [];
    for (const [email, remembered] of selection) {
      const record = pageRows.get(email) ?? remembered;
      if (record) out.push(record);
    }
    return out;
  }, [selection, pageRows]);

  let selectedOnPage = 0;
  for (const email of pageRows.keys()) if (selection.has(email)) selectedOnPage++;
  const pageAllSelected = pageRows.size > 0 && selectedOnPage === pageRows.size;
  const pageSomeSelected = selectedOnPage > 0 && !pageAllSelected;

  return {
    selectedRowKeys,
    setSelectedRowKeys,
    selectedClients,
    selectPage,
    pageAllSelected,
    pageSomeSelected,
  };
}
