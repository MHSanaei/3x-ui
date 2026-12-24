import { useEffect, useRef, useState } from 'react';
import type {
  KeyboardEvent as ReactKeyboardEvent,
  PointerEvent as ReactPointerEvent,
  ThHTMLAttributes,
} from 'react';

import { MAX_COLUMN_WIDTH } from './useColumnWidths';

const DRAG_THRESHOLD_PX = 3;
const KEYBOARD_STEP_PX = 16;
const KEYBOARD_LARGE_STEP_PX = 48;

export interface ResizableHeaderCellProps extends ThHTMLAttributes<HTMLTableCellElement> {
  columnKey?: string;
  resizeLabel?: string;
  minWidth?: number;
  maxWidth?: number;
  onResizeEnd?: (width: number) => void;
  onResetWidth?: () => void;
}

interface ActiveGesture {
  pointerId: number;
  cleanup: () => void;
}

export default function ResizableHeaderCell({
  columnKey,
  resizeLabel,
  minWidth = 60,
  maxWidth = MAX_COLUMN_WIDTH,
  onResizeEnd,
  onResetWidth,
  className,
  children,
  ...restProps
}: ResizableHeaderCellProps) {
  const thRef = useRef<HTMLTableCellElement>(null);
  const activeGestureRef = useRef<ActiveGesture | null>(null);
  const [resizing, setResizing] = useState(false);

  useEffect(() => {
    return () => {
      activeGestureRef.current?.cleanup();
    };
  }, []);

  if (!onResizeEnd) {
    return (
      <th {...restProps} className={className}>
        {children}
      </th>
    );
  }

  const clamp = (value: number) => Math.min(maxWidth, Math.max(minWidth, Math.round(value)));

  const handlePointerDown = (e: ReactPointerEvent<HTMLButtonElement>) => {
    if (e.button !== 0 || activeGestureRef.current) return;
    e.preventDefault();
    e.stopPropagation();

    const th = thRef.current;
    if (!th) return;

    const handleEl = e.currentTarget;
    const pointerId = e.pointerId;
    const startX = e.clientX;
    const startWidth = th.getBoundingClientRect().width;
    // The gesture moves the column's <col> itself: a width kept in React state would re-render
    // every row of the table on each pointer move.
    const table = th.closest('table');
    const col = table?.querySelector('colgroup')?.children[th.cellIndex] as HTMLElement | undefined;
    const widthBefore = col?.style.width ?? '';
    // The table is as wide as its columns, so it grows with the one being dragged; left as it
    // was, a scrolling table would take the extra width out of its fluid column.
    const tableWidthBefore = table?.style.width ?? '';
    const tableWidth = parseFloat(tableWidthBefore);
    const isRtl = getComputedStyle(th).direction === 'rtl';
    let hasMoved = false;
    let lastWidth = clamp(startWidth);

    try {
      handleEl.setPointerCapture(pointerId);
    } catch {
      // jsdom and some synthetic PointerEvents do not implement pointer capture.
    }

    const finish = (commit: boolean) => {
      if (activeGestureRef.current?.pointerId !== pointerId) return;
      activeGestureRef.current = null;
      window.removeEventListener('pointermove', handleMove);
      window.removeEventListener('pointerup', handleUp);
      window.removeEventListener('pointercancel', handleCancel);
      window.removeEventListener('blur', handleCancel);
      handleEl.removeEventListener('lostpointercapture', handleCancel);
      try {
        if (handleEl.hasPointerCapture?.(pointerId)) {
          handleEl.releasePointerCapture(pointerId);
        }
      } catch {
        // Ignore release errors when the element is already detached.
      }
      if (hasMoved) {
        setResizing(false);
        document.body.classList.remove('is-col-resizing');
        if (commit) {
          onResizeEnd(lastWidth);
        } else {
          if (col) col.style.width = widthBefore;
          if (table) table.style.width = tableWidthBefore;
        }
      }
    };

    const handleMove = (moveEvent: PointerEvent) => {
      if (moveEvent.pointerId !== pointerId) return;
      const delta = isRtl ? startX - moveEvent.clientX : moveEvent.clientX - startX;
      if (!hasMoved) {
        if (Math.abs(delta) < DRAG_THRESHOLD_PX) return;
        hasMoved = true;
        setResizing(true);
        document.body.classList.add('is-col-resizing');
      }
      lastWidth = clamp(startWidth + delta);
      if (col) col.style.width = `${lastWidth}px`;
      if (table && Number.isFinite(tableWidth)) {
        table.style.width = `${tableWidth + lastWidth - startWidth}px`;
      }
    };

    const handleUp = (upEvent: PointerEvent) => {
      if (upEvent.pointerId !== pointerId) return;
      finish(true);
    };

    const handleCancel = (event?: Event) => {
      if (event && 'pointerId' in event && (event as PointerEvent).pointerId !== pointerId) {
        return;
      }
      finish(false);
    };

    activeGestureRef.current = { pointerId, cleanup: () => finish(false) };
    window.addEventListener('pointermove', handleMove);
    window.addEventListener('pointerup', handleUp);
    window.addEventListener('pointercancel', handleCancel);
    window.addEventListener('blur', handleCancel);
    handleEl.addEventListener('lostpointercapture', handleCancel);
  };

  const handleKeyDown = (e: ReactKeyboardEvent<HTMLButtonElement>) => {
    const th = thRef.current;
    if (!th) return;

    if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
      e.preventDefault();
      e.stopPropagation();
      const isRtl = getComputedStyle(th).direction === 'rtl';
      const step = e.shiftKey ? KEYBOARD_LARGE_STEP_PX : KEYBOARD_STEP_PX;
      const sign = e.key === 'ArrowRight' ? 1 : -1;
      const delta = isRtl ? -sign * step : sign * step;
      const nextWidth = clamp(th.getBoundingClientRect().width + delta);
      onResizeEnd(nextWidth);
      return;
    }

    if (e.key === 'Home' || e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      onResetWidth?.();
    }
  };

  const mergedClassName = [className, 'resizable-th', resizing ? 'is-resizing' : '']
    .filter(Boolean)
    .join(' ');

  return (
    <th ref={thRef} data-col-key={columnKey} {...restProps} className={mergedClassName}>
      {children}
      <button
        type="button"
        aria-label={resizeLabel}
        className="col-resize-handle"
        onPointerDown={handlePointerDown}
        onKeyDown={handleKeyDown}
        onClick={(e) => e.stopPropagation()}
        onDoubleClick={(e) => {
          e.stopPropagation();
          onResetWidth?.();
        }}
      />
    </th>
  );
}
