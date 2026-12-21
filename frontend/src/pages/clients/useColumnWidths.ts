import { useCallback, useMemo, useState } from 'react';

const COLUMN_WIDTHS_KEY = 'clientsColumnWidths';

export const CLIENT_COLUMN_SIZING = {
  actions: { defaultWidth: 128, minWidth: 118 },
  email: { defaultWidth: 210, minWidth: 140 },
  group: { defaultWidth: 110, minWidth: 80 },
  inboundIds: { defaultWidth: 230, minWidth: 140 },
  expiryTime: { defaultWidth: 132, minWidth: 100 },
  statusSpeed: { defaultWidth: 224, minWidth: 175 },
  traffic: { defaultWidth: 244, minWidth: 200 },
  remaining: { defaultWidth: 100, minWidth: 80 },
} as const;

export type ClientColumnKey = keyof typeof CLIENT_COLUMN_SIZING;
export type CustomColumnWidths = Partial<Record<ClientColumnKey, number>>;

function isClientColumnKey(key: string): key is ClientColumnKey {
  return Object.prototype.hasOwnProperty.call(CLIENT_COLUMN_SIZING, key);
}

function clampWidth(key: ClientColumnKey, width: number): number {
  const { minWidth } = CLIENT_COLUMN_SIZING[key];
  return Math.max(minWidth, Math.round(width));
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
  if (Object.keys(next).length === 0) {
    localStorage.removeItem(COLUMN_WIDTHS_KEY);
  } else {
    localStorage.setItem(COLUMN_WIDTHS_KEY, JSON.stringify(next));
  }
}

export function useClientColumnWidths() {
  const [customWidths, setCustomWidths] = useState<CustomColumnWidths>(readCustomColumnWidths);

  // Snapshot rendered DOM widths before the first drag so flex columns do not jump.
  const lockRenderedWidths = useCallback((snapshot: Record<string, number>) => {
    setCustomWidths((prev) => {
      if (Object.keys(prev).length > 0) return prev;
      const next: CustomColumnWidths = {};
      for (const [k, v] of Object.entries(snapshot)) {
        if (isClientColumnKey(k) && Number.isFinite(v) && v > 0) {
          next[k] = clampWidth(k, v);
        }
      }
      if (Object.keys(next).length === 0) return prev;
      persistCustomColumnWidths(next);
      return next;
    });
  }, []);

  const setColumnWidth = useCallback((key: ClientColumnKey, width: number) => {
    const clamped = clampWidth(key, width);
    setCustomWidths((prev) => {
      if (prev[key] === clamped) return prev;
      const next = { ...prev, [key]: clamped };
      persistCustomColumnWidths(next);
      return next;
    });
  }, []);

  const resetColumnWidth = useCallback((key: ClientColumnKey) => {
    setCustomWidths((prev) => {
      if (!(key in prev)) return prev;
      const next = { ...prev };
      delete next[key];
      persistCustomColumnWidths(next);
      return next;
    });
  }, []);

  const resetAllWidths = useCallback(() => {
    setCustomWidths({});
    localStorage.removeItem(COLUMN_WIDTHS_KEY);
  }, []);

  const hasCustomWidths = useMemo(() => Object.keys(customWidths).length > 0, [customWidths]);

  const widthFor = useCallback(
    (key: ClientColumnKey): number | undefined => {
      if (customWidths[key] !== undefined) return customWidths[key];
      if (key === 'email' && !hasCustomWidths) return undefined;
      return CLIENT_COLUMN_SIZING[key].defaultWidth;
    },
    [customWidths, hasCustomWidths],
  );

  return {
    customWidths,
    hasCustomWidths,
    widthFor,
    lockRenderedWidths,
    setColumnWidth,
    resetColumnWidth,
    resetAllWidths,
  };
}
