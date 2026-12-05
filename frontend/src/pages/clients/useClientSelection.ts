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

  // Same id: refresh (e.g. a regenerated subId). New id under that email is a recreated
  // client, so drop the pick. Keyed on record identity; pageRows is rebuilt while loading.
  let refreshed: Map<string, ClientRecord | undefined> | null = null;
  for (const [email, remembered] of selection) {
    const fresh = pageRows.get(email);
    if (!fresh || fresh === remembered) continue;
    refreshed ??= new Map(selection);
    if (remembered && fresh.id !== remembered.id) refreshed.delete(email);
    else refreshed.set(email, fresh);
  }
  if (refreshed) setSelection(refreshed);

  const selectedRowKeys = useMemo(() => [...selection.keys()], [selection]);

  const setSelectedRowKeys = useCallback((next: SetStateAction<string[]>) => {
    setSelection((prev) => {
      const emails = typeof next === 'function' ? next([...prev.keys()]) : next;
      const out = new Map<string, ClientRecord | undefined>();
      for (const email of emails) {
        out.set(email, prev.has(email) ? prev.get(email) : pageRowsRef.current.get(email));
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

  const selectedClients = useMemo(
    () => [...selection.values()].filter((record) => record !== undefined),
    [selection],
  );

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
