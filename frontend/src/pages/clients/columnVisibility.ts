import { useCallback, useState } from 'react';
import type { ReactNode } from 'react';
import type { ColumnsType } from 'antd/es/table';

const HIDDEN_COLUMNS_KEY = 'clientsHiddenColumns';

// The client (email) column is deliberately absent: hiding it would leave rows
// with nothing to tell them apart.
const HIDEABLE_CLIENT_COLUMNS = [
  'actions',
  'group',
  'inboundIds',
  'expiryTime',
  'statusSpeed',
  'traffic',
  'remaining',
] as const;

export type HideableClientColumn = (typeof HIDEABLE_CLIENT_COLUMNS)[number];

function isHideableClientColumn(key: unknown): key is HideableClientColumn {
  return (HIDEABLE_CLIENT_COLUMNS as readonly unknown[]).includes(key);
}

export interface ClientColumnOption {
  key: HideableClientColumn;
  label: ReactNode;
}

// A column already hidden for its own reason (Group with no groups defined) is
// not offered: toggling it would do nothing visible.
export function clientColumnOptions<T>(columns: ColumnsType<T>): ClientColumnOption[] {
  return columns.flatMap((column) =>
    isHideableClientColumn(column.key) && !column.hidden && typeof column.title !== 'function'
      ? [{ key: column.key, label: column.title }]
      : [],
  );
}

export function hideClientColumns<T>(
  columns: ColumnsType<T>,
  hidden: readonly HideableClientColumn[],
): ColumnsType<T> {
  return columns.map((column) =>
    isHideableClientColumn(column.key) && hidden.includes(column.key)
      ? { ...column, hidden: true }
      : column,
  );
}

function migrateHiddenClientColumns(raw: unknown[]): HideableClientColumn[] {
  const result = raw.filter(isHideableClientColumn);
  // Migrate legacy separate 'online' and 'speed' hidden keys: only hide the merged
  // column when both were hidden, so hiding speed alone never silently hides status.
  if (raw.includes('online') && raw.includes('speed') && !result.includes('statusSpeed')) {
    result.push('statusSpeed');
  }
  return Array.from(new Set(result));
}

function readHiddenClientColumns(
  defaultHidden: readonly HideableClientColumn[],
): HideableClientColumn[] {
  const stored = localStorage.getItem(HIDDEN_COLUMNS_KEY);
  if (stored === null) return [...defaultHidden];
  try {
    const raw: unknown = JSON.parse(stored);
    return Array.isArray(raw) ? migrateHiddenClientColumns(raw) : [...defaultHidden];
  } catch {
    return [...defaultHidden];
  }
}

export function useHiddenClientColumns(defaultHidden: readonly HideableClientColumn[] = []) {
  const [hidden, setHiddenState] = useState<HideableClientColumn[]>(() =>
    readHiddenClientColumns(defaultHidden),
  );
  const setHidden = useCallback((next: HideableClientColumn[]) => {
    setHiddenState(next);
    localStorage.setItem(HIDDEN_COLUMNS_KEY, JSON.stringify(next));
  }, []);
  return [hidden, setHidden] as const;
}
