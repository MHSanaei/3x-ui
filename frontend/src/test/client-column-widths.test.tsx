import { useMemo } from 'react';
import { Table } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import ClientColumnPicker from '@/pages/clients/ClientColumnPicker';
import ResizableHeaderCell from '@/pages/clients/ResizableHeaderCell';
import { clientColumnOptions } from '@/pages/clients/columnVisibility';
import {
  CLIENT_COLUMN_SIZING,
  MAX_COLUMN_WIDTH,
  useClientColumnWidths,
} from '@/pages/clients/useColumnWidths';
import type { ClientColumnKey } from '@/pages/clients/useColumnWidths';

interface Row {
  email: string;
}

function ResizableClientsTable({ rtl = false }: { rtl?: boolean }) {
  const { hasCustomWidths, widthFor, commitColumnWidth, resetColumnWidth, resetAllWidths } =
    useClientColumnWidths();

  const headerCellFor = (key: ClientColumnKey, label: string) => () =>
    ({
      columnKey: key,
      resizeLabel: `Resize ${label} column`,
      minWidth: CLIENT_COLUMN_SIZING[key].minWidth,
      onResizeEnd: (width: number) => commitColumnWidth(key, width),
      onResetWidth: () => resetColumnWidth(key),
    }) as React.HTMLAttributes<HTMLElement>;

  const columns = useMemo<ColumnsType<Row>>(
    () => [
      {
        title: 'Actions & Enabled',
        key: 'actionsEnable',
        width: widthFor('actionsEnable'),
        onHeaderCell: headerCellFor('actionsEnable', 'Actions & Enabled'),
        render: () => 'act',
      },
      {
        title: 'Client',
        key: 'email',
        dataIndex: 'email',
        width: widthFor('email'),
        onHeaderCell: headerCellFor('email', 'Client'),
      },
      {
        title: 'Attached inbounds',
        key: 'inboundIds',
        width: widthFor('inboundIds'),
        onHeaderCell: headerCellFor('inboundIds', 'Attached inbounds'),
        render: () => 'NL',
      },
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [widthFor],
  );

  const components = useMemo(() => ({ header: { cell: ResizableHeaderCell } }), []);

  return (
    <div dir={rtl ? 'rtl' : 'ltr'} style={rtl ? { direction: 'rtl' } : undefined}>
      <div data-testid="widths">
        {widthFor('actionsEnable')}/{widthFor('inboundIds')}
      </div>
      <ClientColumnPicker
        options={clientColumnOptions(columns)}
        hidden={[]}
        onChange={() => {}}
        hasCustomWidths={hasCustomWidths}
        onResetWidths={resetAllWidths}
      />
      <Table<Row>
        rowKey="email"
        columns={columns}
        components={components}
        dataSource={[{ email: 'alice@example.test' }]}
        pagination={false}
      />
    </div>
  );
}

function mockHeaderWidths(widths: Record<string, number>) {
  for (const th of Array.from(document.querySelectorAll<HTMLElement>('thead th[data-col-key]'))) {
    const key = th.dataset.colKey!;
    const width = widths[key] ?? 150;
    vi.spyOn(th, 'getBoundingClientRect').mockReturnValue({
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: width,
      bottom: 40,
      width,
      height: 40,
      toJSON: () => ({}),
    });
  }
}

afterEach(() => {
  localStorage.clear();
  document.body.classList.remove('is-col-resizing');
  vi.restoreAllMocks();
});

const widths = () => screen.getByTestId('widths').textContent;
// A gesture in flight shows on the column's <col>, not in React state.
const dragged = () => {
  const th = inboundsHandle().closest('th')!;
  const col = th.closest('table')!.querySelector('colgroup')!.children[th.cellIndex];
  return (col as HTMLElement).style.width;
};
const stored = () => JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}');
const inboundsHandle = () =>
  screen.getByRole('button', { name: 'Resize Attached inbounds column' });

describe('clients resizable column widths', () => {
  it('persists only the dragged column, once, on pointerup', () => {
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem');
    render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 148, inboundIds: 196 });

    fireEvent.pointerDown(inboundsHandle(), { button: 0, pointerId: 1, clientX: 500 });
    for (let dx = 10; dx <= 80; dx += 10) {
      fireEvent.pointerMove(window, { pointerId: 1, clientX: 500 + dx });
    }
    // The live drag moves the <col> only; state and storage change once, on completion.
    expect(dragged()).toBe('276px');
    expect(widths()).toBe('148/196');
    expect(setItemSpy).not.toHaveBeenCalled();

    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(setItemSpy).toHaveBeenCalledTimes(1);
    expect(stored()).toEqual({ inboundIds: 276 });

    // Resetting the last override removes the storage key completely.
    fireEvent.doubleClick(inboundsHandle());
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
  });

  it('keeps the Client width a resize stored and forgets one for an unknown column', () => {
    localStorage.setItem(
      'clientsColumnWidths',
      JSON.stringify({ email: 300, inboundIds: 250, unknownCol: 300 }),
    );
    render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 148, email: 300, inboundIds: 250 });
    expect(widths()).toBe('148/250');

    fireEvent.pointerDown(inboundsHandle(), { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 510 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(stored()).toEqual({ email: 300, inboundIds: 260 });

    const clientHandle = screen.getByRole('button', { name: 'Resize Client column' });
    fireEvent.pointerDown(clientHandle, { button: 0, pointerId: 2, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 0 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(stored()).toEqual({ email: CLIENT_COLUMN_SIZING.email.minWidth, inboundIds: 260 });
  });

  it('clamps stored and dragged widths to the column minimum and MAX_COLUMN_WIDTH', () => {
    localStorage.setItem(
      'clientsColumnWidths',
      JSON.stringify({ inboundIds: 99999, actionsEnable: 20 }),
    );
    const first = render(<ResizableClientsTable />);
    expect(widths()).toBe(`${CLIENT_COLUMN_SIZING.actionsEnable.minWidth}/${MAX_COLUMN_WIDTH}`);

    fireEvent.click(screen.getByRole('button', { name: /Columns/ }));
    const menu = document.querySelector('.ant-dropdown') as HTMLElement;
    fireEvent.click(within(menu).getByText('Reset column widths'));
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
    first.unmount();

    localStorage.setItem('clientsColumnWidths', '{not-json');
    render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 148, inboundIds: 196 });

    fireEvent.pointerDown(inboundsHandle(), { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 500 + MAX_COLUMN_WIDTH + 500 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(stored().inboundIds).toBe(MAX_COLUMN_WIDTH);

    fireEvent.pointerDown(inboundsHandle(), { button: 0, pointerId: 2, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 500 - 2000 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(stored().inboundIds).toBe(CLIENT_COLUMN_SIZING.inboundIds.minWidth);
  });

  it('ignores stray clicks, double-clicks on pristine table, second pointers, and cleans up on unmount or blur', () => {
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem');
    const view = render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 148, inboundIds: 196 });
    const handle = inboundsHandle();

    // Stray click and double-click on pristine table never write to storage.
    fireEvent.pointerDown(handle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    fireEvent.pointerDown(handle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    fireEvent.doubleClick(handle);
    expect(setItemSpy).not.toHaveBeenCalled();
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // A second pointer cannot hijack or terminate an active gesture.
    fireEvent.pointerDown(handle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 540 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(true);
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 900 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(true);
    expect(dragged()).toBe('236px');

    // Window blur rolls back the uncommitted preview and clears cursor class without persisting.
    fireEvent(window, new Event('blur'));
    expect(document.body.classList.contains('is-col-resizing')).toBe(false);
    expect(dragged()).toBe('196px');
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // pointercancel also rolls back an uncommitted preview without persisting.
    fireEvent.pointerDown(handle, { button: 0, pointerId: 4, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 4, clientX: 550 });
    expect(dragged()).toBe('246px');
    fireEvent.pointerCancel(window, { pointerId: 4 });
    expect(dragged()).toBe('196px');
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // Unmounting mid-drag removes listeners, clears cursor class, and never commits the preview.
    fireEvent.pointerDown(handle, { button: 0, pointerId: 3, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 3, clientX: 530 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(true);
    view.unmount();
    expect(document.body.classList.contains('is-col-resizing')).toBe(false);
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
  });

  it('supports keyboard resizing (including RTL) and retains in-memory widths when storage is blocked', () => {
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('Blocked', 'SecurityError');
    });

    const ltr = render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 148, inboundIds: 196 });

    fireEvent.keyDown(inboundsHandle(), { key: 'ArrowRight' });
    expect(widths()).toBe('148/212');

    fireEvent.keyDown(inboundsHandle(), { key: 'Home' });
    expect(widths()).toBe('148/196');
    ltr.unmount();

    render(<ResizableClientsTable rtl />);
    mockHeaderWidths({ actionsEnable: 148, inboundIds: 196 });
    // In RTL, ArrowLeft widens the trailing edge.
    fireEvent.keyDown(inboundsHandle(), { key: 'ArrowLeft' });
    expect(widths()).toBe('148/212');
  });
});
