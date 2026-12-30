import { useCallback, useMemo, useRef, useState } from 'react';
import type { ColumnsType } from 'antd/es/table';

const COLUMN_WIDTHS_KEY = 'clientsColumnWidths';

// Keeps a corrupt or extreme stored value from breaking the table layout.
export const MAX_COLUMN_WIDTH = 800;

const SELECTION_COLUMN_WIDTH = 32;

export const CLIENT_COLUMN_SIZING = {
  actionsEnable: { defaultWidth: 148, minWidth: 120 },
  email: { defaultWidth: 156, minWidth: 156 },
  group: { defaultWidth: 96, minWidth: 72 },
  inboundIds: { defaultWidth: 196, minWidth: 110 },
  whitelist: { defaultWidth: 96, minWidth: 72 },
  expiryTime: { defaultWidth: 116, minWidth: 84 },
  statusSpeed: { defaultWidth: 210, minWidth: 148 },
  traffic: { defaultWidth: 244, minWidth: 244 },
  remaining: { defaultWidth: 90, minWidth: 68 },
} as const;

export type ClientColumnKey = keyof typeof CLIENT_COLUMN_SIZING;
export type CustomColumnWidths = Partial<Record<ClientColumnKey, number>>;

// Columns of names, in the order they take a wide table's spare width, and how far they grow.
const NAME_COLUMN_ROOMY_WIDTHS = [
  ['email', 320],
  ['group', 160],
] as const satisfies readonly (readonly [ClientColumnKey, number])[];

function isClientColumnKey(key: unknown): key is ClientColumnKey {
  return typeof key === 'string' && Object.hasOwn(CLIENT_COLUMN_SIZING, key);
}

const hiddenFromScreenReaders = () => ({ 'aria-hidden': true });

// The spare width is what the default widths leave, whatever was resized since: were a drag to
// change it, the name columns would move under the pointer. `cqw` is the table's own container.
export function layOutClientColumns<T>(
  columns: ColumnsType<T>,
  customWidths: CustomColumnWidths,
): { columns: ColumnsType<T>; tableWidth: string } {
  const shown = columns.flatMap(({ key, hidden }) =>
    !hidden && isClientColumnKey(key) ? [key] : [],
  );
  let taken = shown.reduce(
    (sum, key) => sum + CLIENT_COLUMN_SIZING[key].defaultWidth,
    SELECTION_COLUMN_WIDTH,
  );
  const grown = new Map<unknown, string>();
  for (const [key, roomyWidth] of NAME_COLUMN_ROOMY_WIDTHS) {
    if (!shown.includes(key)) continue;
    const { defaultWidth } = CLIENT_COLUMN_SIZING[key];
    if (customWidths[key] === undefined) {
      grown.set(
        key,
        `clamp(${defaultWidth}px, calc(100cqw - ${taken - defaultWidth}px), ${roomyWidth}px)`,
      );
    }
    taken += roomyWidth - defaultWidth;
  }
  const fixedWidth = shown.reduce(
    (sum, key) =>
      grown.has(key) ? sum : sum + (customWidths[key] ?? CLIENT_COLUMN_SIZING[key].defaultWidth),
    SELECTION_COLUMN_WIDTH,
  );
  return {
    columns: [
      ...columns.map((column) =>
        grown.has(column.key) ? { ...column, width: grown.get(column.key) } : column,
      ),
      // Without a column to take it, the browser shares the rest out among all the others.
      { key: 'spare', onHeaderCell: hiddenFromScreenReaders, onCell: hiddenFromScreenReaders },
    ],
    tableWidth: `calc(${[`${fixedWidth}px`, ...grown.values()].join(' + ')})`,
  };
}

function clampWidth(key: ClientColumnKey, width: number): number {
  const { minWidth } = CLIENT_COLUMN_SIZING[key];
  return Math.min(MAX_COLUMN_WIDTH, Math.max(minWidth, Math.round(width)));
}

function readCustomColumnWidths(): CustomColumnWidths {
  try {
    const raw: unknown = JSON.parse(localStorage.getItem(COLUMN_WIDTHS_KEY) || '{}');
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
    const out: CustomColumnWidths = {};
    for (const [k, v] of Object.entries(raw)) {
      if (isClientColumnKey(k) && typeof v === 'number' && Number.isFinite(v) && v > 0) {
        out[k] = clampWidth(k, v);
      }
    }
    return out;
  } catch {
    return {};
  }
}

function persistCustomColumnWidths(next: CustomColumnWidths) {
  try {
    if (Object.keys(next).length === 0) {
      localStorage.removeItem(COLUMN_WIDTHS_KEY);
    } else {
      localStorage.setItem(COLUMN_WIDTHS_KEY, JSON.stringify(next));
    }
  } catch {
    // Keep in-memory widths when storage is blocked or quota-exhausted.
  }
}

export function useClientColumnWidths() {
  const [customWidths, setCustomWidths] = useState<CustomColumnWidths>(readCustomColumnWidths);
  const committedRef = useRef<CustomColumnWidths>(customWidths);

  const commitColumnWidth = useCallback((key: ClientColumnKey, width: number) => {
    const clamped = clampWidth(key, width);
    const next: CustomColumnWidths = { ...committedRef.current, [key]: clamped };
    committedRef.current = next;
    setCustomWidths(next);
    persistCustomColumnWidths(next);
  }, []);

  const resetColumnWidth = useCallback((key: ClientColumnKey) => {
    if (!(key in committedRef.current)) return;
    const next: CustomColumnWidths = { ...committedRef.current };
    delete next[key];
    committedRef.current = next;
    setCustomWidths(next);
    persistCustomColumnWidths(next);
  }, []);

  const resetAllWidths = useCallback(() => {
    committedRef.current = {};
    setCustomWidths({});
    persistCustomColumnWidths({});
  }, []);

  const hasCustomWidths = useMemo(() => Object.keys(customWidths).length > 0, [customWidths]);

  const widthFor = useCallback(
    (key: ClientColumnKey): number => customWidths[key] ?? CLIENT_COLUMN_SIZING[key].defaultWidth,
    [customWidths],
  );

  return {
    customWidths,
    hasCustomWidths,
    widthFor,
    commitColumnWidth,
    resetColumnWidth,
    resetAllWidths,
  };
}
