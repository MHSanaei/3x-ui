import { useCallback, useMemo, useRef, useState } from 'react';

const INBOUND_COLUMN_WIDTHS_KEY = 'inboundsColumnWidths';

// Upper bound prevents corrupt stored values from breaking table layout while
// staying above fluid Remark widths even on unscaled 4K (3840px) viewports.
export const MAX_INBOUND_COLUMN_WIDTH = 3600;

export const INBOUND_COLUMN_SIZING = {
  id: { defaultWidth: 56, minWidth: 48 },
  subSortIndex: { defaultWidth: 76, minWidth: 64 },
  action: { defaultWidth: 146, minWidth: 108 },
  node: { defaultWidth: 128, minWidth: 92 },
  remark: { defaultWidth: 220, minWidth: 140 },
  protocol: { defaultWidth: 204, minWidth: 128 },
  port: { defaultWidth: 82, minWidth: 68 },
  clients: { defaultWidth: 204, minWidth: 148 },
  traffic: { defaultWidth: 136, minWidth: 112 },
  speed: { defaultWidth: 124, minWidth: 104 },
  expiryTime: { defaultWidth: 108, minWidth: 84 },
} as const;

export type InboundColumnKey = keyof typeof INBOUND_COLUMN_SIZING;
export type CustomInboundColumnWidths = Partial<Record<InboundColumnKey, number>>;

function isInboundColumnKey(key: string): key is InboundColumnKey {
  return Object.prototype.hasOwnProperty.call(INBOUND_COLUMN_SIZING, key);
}

function clampWidth(key: InboundColumnKey, width: number): number {
  const { minWidth } = INBOUND_COLUMN_SIZING[key];
  return Math.min(MAX_INBOUND_COLUMN_WIDTH, Math.max(minWidth, Math.round(width)));
}

function readCustomColumnWidths(): CustomInboundColumnWidths {
  try {
    const raw: unknown = JSON.parse(localStorage.getItem(INBOUND_COLUMN_WIDTHS_KEY) || '{}');
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {};
    const out: CustomInboundColumnWidths = {};
    for (const [k, v] of Object.entries(raw)) {
      if (isInboundColumnKey(k) && typeof v === 'number' && Number.isFinite(v) && v > 0) {
        out[k] = clampWidth(k, v);
      }
    }
    return out;
  } catch {
    return {};
  }
}

function persistCustomColumnWidths(next: CustomInboundColumnWidths) {
  try {
    if (Object.keys(next).length === 0) {
      localStorage.removeItem(INBOUND_COLUMN_WIDTHS_KEY);
    } else {
      localStorage.setItem(INBOUND_COLUMN_WIDTHS_KEY, JSON.stringify(next));
    }
  } catch {
    // Keep in-memory widths when storage is blocked or quota-exhausted.
  }
}

export function useInboundColumnWidths(hasAnyRemark = true) {
  const [customWidths, setCustomWidths] =
    useState<CustomInboundColumnWidths>(readCustomColumnWidths);
  const committedRef = useRef<CustomInboundColumnWidths>(customWidths);

  // Pick one unresized flexible column to absorb spare container width so CSS
  // fixed-table layout never proportionally stretches fixed columns during drags.
  const fluidColumnKey = useMemo<InboundColumnKey | null>(() => {
    const candidates: InboundColumnKey[] = hasAnyRemark
      ? ['remark', 'protocol', 'clients']
      : ['protocol', 'clients'];
    return candidates.find((k) => customWidths[k] === undefined) ?? null;
  }, [hasAnyRemark, customWidths]);

  // Live drag updates stay in React state so pointermove never hits storage.
  const previewColumnWidth = useCallback((key: InboundColumnKey, width: number) => {
    const clamped = clampWidth(key, width);
    setCustomWidths((prev) => (prev[key] === clamped ? prev : { ...prev, [key]: clamped }));
  }, []);

  const commitColumnWidth = useCallback((key: InboundColumnKey, width: number) => {
    const clamped = clampWidth(key, width);
    const next: CustomInboundColumnWidths = { ...committedRef.current, [key]: clamped };
    committedRef.current = next;
    setCustomWidths(next);
    persistCustomColumnWidths(next);
  }, []);

  const discardColumnPreview = useCallback(() => {
    setCustomWidths(committedRef.current);
  }, []);

  const resetColumnWidth = useCallback((key: InboundColumnKey) => {
    if (!(key in committedRef.current)) {
      setCustomWidths((prev) => {
        if (!(key in prev)) return prev;
        const next = { ...prev };
        delete next[key];
        return next;
      });
      return;
    }
    const next: CustomInboundColumnWidths = { ...committedRef.current };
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
    (key: InboundColumnKey): number | undefined => {
      if (customWidths[key] !== undefined) return customWidths[key];
      if (key === fluidColumnKey) return undefined;
      return INBOUND_COLUMN_SIZING[key].defaultWidth;
    },
    [customWidths, fluidColumnKey],
  );

  return {
    customWidths,
    hasCustomWidths,
    fluidColumnKey,
    widthFor,
    previewColumnWidth,
    commitColumnWidth,
    discardColumnPreview,
    resetColumnWidth,
    resetAllWidths,
  };
}
