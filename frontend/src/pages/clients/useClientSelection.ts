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

  const selectedClients = useMemo(() => {
    const out: ClientRecord[] = [];
    for (const [email, remembered] of selection) {
      const record = pageRows.get(email) ?? remembered;
      if (record) out.push(record);
    }
    return out;
  }, [selection, pageRows]);

  return { selectedRowKeys, setSelectedRowKeys, selectedClients };
}
