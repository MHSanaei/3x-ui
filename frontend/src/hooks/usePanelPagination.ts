import { useCallback, useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';

import { defaultSettingsQuery } from '@/api/queries/defaultSettings';

// Panel defaults treat a zero page size as one continuous list, as inbounds and clients do.
export function usePanelPagination<T>(items: readonly T[], resetKey: string | number = '') {
  const defaultsQuery = useQuery(defaultSettingsQuery);
  const configuredSize = defaultsQuery.data?.pageSize;
  const pageSize =
    typeof configuredSize === 'number' && Number.isFinite(configuredSize) && configuredSize > 0
      ? Math.floor(configuredSize)
      : 0;
  const [pager, setPager] = useState({ resetKey, pageSize, page: 1 });
  if (pager.resetKey !== resetKey || pager.pageSize !== pageSize) {
    setPager({ resetKey, pageSize, page: 1 });
  }
  const total = items.length;
  const effectivePageSize = pageSize > 0 ? pageSize : total || 1;
  const lastPage = Math.max(1, Math.ceil(total / effectivePageSize));
  const page = Math.min(pager.page, lastPage);
  const offset = (page - 1) * effectivePageSize;
  const pageItems = useMemo(
    () => items.slice(offset, offset + effectivePageSize),
    [items, offset, effectivePageSize],
  );
  const onChange = useCallback(
    (nextPage: number) => setPager({ resetKey, pageSize, page: nextPage }),
    [resetKey, pageSize],
  );
  const pagination = useMemo(
    () => ({
      current: page,
      pageSize: effectivePageSize,
      total,
      showSizeChanger: false,
      hideOnSinglePage: true,
      onChange,
    }),
    [page, effectivePageSize, total, onChange],
  );

  return { page, offset, pageItems, pagination };
}
