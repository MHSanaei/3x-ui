import type { SortOrder } from 'antd/es/table/interface';

export interface InboundSortState {
  columnKey: string;
  order: Exclude<SortOrder, null>;
}

const STORAGE_KEY = 'inboundsSortState';

export function readInboundSort(): InboundSortState | null {
  try {
    const raw = JSON.parse(localStorage.getItem(STORAGE_KEY) || 'null');
    if (
      raw &&
      typeof raw.columnKey === 'string' &&
      (raw.order === 'ascend' || raw.order === 'descend')
    ) {
      return { columnKey: raw.columnKey, order: raw.order };
    }
  } catch {
    // Unreadable storage or malformed JSON: start unsorted.
  }
  return null;
}

export function writeInboundSort(sort: InboundSortState | null) {
  try {
    if (sort) localStorage.setItem(STORAGE_KEY, JSON.stringify(sort));
    else localStorage.removeItem(STORAGE_KEY);
  } catch {
    // Storage may be blocked; the sort still works for this page view.
  }
}
