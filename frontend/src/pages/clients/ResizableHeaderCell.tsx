import { useRef, useState } from 'react';
import type { PointerEvent as ReactPointerEvent, ThHTMLAttributes } from 'react';

export interface ResizableHeaderCellProps extends ThHTMLAttributes<HTMLTableCellElement> {
  columnKey?: string;
  minWidth?: number;
  onResizeStart?: (snapshot: Record<string, number>) => void;
  onResize?: (width: number) => void;
  onResetWidth?: () => void;
}

export default function ResizableHeaderCell({
  columnKey,
  minWidth = 60,
  onResizeStart,
  onResize,
  onResetWidth,
  className,
  children,
  ...restProps
}: ResizableHeaderCellProps) {
  const thRef = useRef<HTMLTableCellElement>(null);
  const [resizing, setResizing] = useState(false);

  if (!onResize) {
    return (
      <th {...restProps} className={className}>
        {children}
      </th>
    );
  }

  const handlePointerDown = (e: ReactPointerEvent<HTMLSpanElement>) => {
    if (e.button !== 0) return;
    e.preventDefault();
    e.stopPropagation();

    const th = thRef.current;
    if (!th) return;

    const row = th.closest('tr');
    if (row && onResizeStart) {
      const snapshot: Record<string, number> = {};
      for (const cell of Array.from(row.querySelectorAll<HTMLElement>('th[data-col-key]'))) {
        const key = cell.dataset.colKey;
        if (key) snapshot[key] = Math.round(cell.getBoundingClientRect().width);
      }
      onResizeStart(snapshot);
    }

    const startX = e.clientX;
    const startWidth = th.getBoundingClientRect().width;
    const isRtl = getComputedStyle(th).direction === 'rtl';

    setResizing(true);
    document.body.classList.add('is-col-resizing');

    const handleMove = (moveEvent: PointerEvent) => {
      const delta = isRtl ? startX - moveEvent.clientX : moveEvent.clientX - startX;
      onResize(Math.max(minWidth, Math.round(startWidth + delta)));
    };

    const handleUp = () => {
      setResizing(false);
      document.body.classList.remove('is-col-resizing');
      window.removeEventListener('pointermove', handleMove);
      window.removeEventListener('pointerup', handleUp);
      window.removeEventListener('pointercancel', handleUp);
    };

    window.addEventListener('pointermove', handleMove);
    window.addEventListener('pointerup', handleUp);
    window.addEventListener('pointercancel', handleUp);
  };

  const mergedClassName = [className, 'resizable-th', resizing ? 'is-resizing' : '']
    .filter(Boolean)
    .join(' ');

  return (
    <th ref={thRef} data-col-key={columnKey} {...restProps} className={mergedClassName}>
      {children}
      <button
        type="button"
        tabIndex={-1}
        aria-hidden="true"
        className="col-resize-handle"
        onPointerDown={handlePointerDown}
        onClick={(e) => e.stopPropagation()}
        onDoubleClick={(e) => {
          e.stopPropagation();
          onResetWidth?.();
        }}
      />
    </th>
  );
}
