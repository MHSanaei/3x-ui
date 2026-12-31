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

  // Same id: refresh (e.g. a regenerated subId). New id under that email is a
  // recreated client, so drop the pick. Derived during render — writing this
  // back into state re-rendered on every row refresh and could hit React's
  // update-depth limit after a bulk delete.
  const effectiveSelection = useMemo(() => {
    let next: Map<string, ClientRecord | undefined> | null = null;
    for (const [email, remembered] of selection) {
      const fresh = pageRows.get(email);
      if (!fresh || fresh === remembered) continue;
      next ??= new Map(selection);
      if (remembered && fresh.id !== remembered.id) next.delete(email);
      else next.set(email, fresh);
    }
    return next ?? selection;
  }, [selection, pageRows]);

  const selectedRowKeys = useMemo(() => [...effectiveSelection.keys()], [effectiveSelection]);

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
    () => [...effectiveSelection.values()].filter((record) => record !== undefined),
    [effectiveSelection],
  );

  let selectedOnPage = 0;
  for (const email of pageRows.keys()) if (effectiveSelection.has(email)) selectedOnPage++;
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
