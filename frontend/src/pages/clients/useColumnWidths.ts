import { useCallback, useMemo, useRef, useState } from 'react';

const COLUMN_WIDTHS_KEY = 'clientsColumnWidths';

// Keeps a corrupt or extreme stored value from breaking the table layout.
export const MAX_COLUMN_WIDTH = 800;

// The Client column takes what the others leave. Given a width of its own, every column is
// sized, and the browser shares the table's spare width out among all of them.
export const CLIENT_COLUMN_MIN_WIDTH = 156;

export const CLIENT_COLUMN_SIZING = {
  actionsEnable: { defaultWidth: 148, minWidth: 120 },
  group: { defaultWidth: 96, minWidth: 72 },
  inboundIds: { defaultWidth: 196, minWidth: 110 },
  expiryTime: { defaultWidth: 116, minWidth: 84 },
  statusSpeed: { defaultWidth: 210, minWidth: 148 },
  traffic: { defaultWidth: 244, minWidth: 244 },
  remaining: { defaultWidth: 90, minWidth: 68 },
} as const;

export type ClientColumnKey = keyof typeof CLIENT_COLUMN_SIZING;
export type CustomColumnWidths = Partial<Record<ClientColumnKey, number>>;

function isClientColumnKey(key: string): key is ClientColumnKey {
  return Object.prototype.hasOwnProperty.call(CLIENT_COLUMN_SIZING, key);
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
