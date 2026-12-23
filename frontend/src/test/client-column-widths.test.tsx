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
  const {
    hasCustomWidths,
    widthFor,
    previewColumnWidth,
    commitColumnWidth,
    discardColumnPreview,
    resetColumnWidth,
    resetAllWidths,
  } = useClientColumnWidths();

  const headerCellFor = (key: ClientColumnKey, label: string) => () =>
    ({
      columnKey: key,
      resizeLabel: `Resize ${label} column`,
      minWidth: CLIENT_COLUMN_SIZING[key].minWidth,
      onResize: (width: number) => previewColumnWidth(key, width),
      onResizeEnd: (width: number) => commitColumnWidth(key, width),
      onResizeCancel: discardColumnPreview,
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
        width: widthFor('email'),
        onHeaderCell: headerCellFor('email', 'Client'),
        dataIndex: 'email',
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
      <div data-testid="email-width">{String(widthFor('email') ?? 'fluid')}</div>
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

describe('clients resizable column widths', () => {
  it('persists only the dragged column once on pointerup and keeps Client fluid', () => {
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem');
    const first = render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 138, email: 320, inboundIds: 196 });

    const inboundsHandle = screen.getByRole('button', { name: 'Resize Attached inbounds column' });
    fireEvent.pointerDown(inboundsHandle, { button: 0, pointerId: 1, clientX: 500 });
    for (let dx = 10; dx <= 80; dx += 10) {
      fireEvent.pointerMove(window, { pointerId: 1, clientX: 500 + dx });
    }
    // Live drag updates state only; storage is written once on completion.
    expect(setItemSpy).not.toHaveBeenCalled();

    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(setItemSpy).toHaveBeenCalledTimes(1);
    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
      inboundIds: 276,
    });
    expect(screen.getByTestId('email-width').textContent).toBe('fluid');

    // Explicitly resizing Client and then resetting it returns Client to fluid while keeping inboundIds.
    const emailHandle = screen.getByRole('button', { name: 'Resize Client column' });
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 2, clientX: 400 });
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 460 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(screen.getByTestId('email-width').textContent).toBe('380');

    fireEvent.doubleClick(emailHandle);
    expect(screen.getByTestId('email-width').textContent).toBe('fluid');
    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
      inboundIds: 276,
    });

    // Resetting the last override removes the storage key completely.
    fireEvent.doubleClick(inboundsHandle);
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
    first.unmount();
  });

  it('clamps to minWidth and MAX_COLUMN_WIDTH and filters corrupt stored entries', () => {
    localStorage.setItem(
      'clientsColumnWidths',
      JSON.stringify({
        inboundIds: 99999,
        actionsEnable: 20,
        email: -5,
        unknownCol: 300,
      }),
    );
    const first = render(<ResizableClientsTable />);
    expect(screen.getByTestId('email-width').textContent).toBe('fluid');

    fireEvent.click(screen.getByRole('button', { name: /Columns/ }));
    const menu = document.querySelector('.ant-dropdown') as HTMLElement;
    expect(within(menu).getByText('Reset column widths')).toBeTruthy();

    fireEvent.click(within(menu).getByText('Reset column widths'));
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
    first.unmount();

    localStorage.setItem('clientsColumnWidths', '{not-json');
    render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 138, email: 320, inboundIds: 196 });

    const emailHandle = screen.getByRole('button', { name: 'Resize Client column' });
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 500 + MAX_COLUMN_WIDTH + 500 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}').email).toBe(
      MAX_COLUMN_WIDTH,
    );

    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 2, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 500 - 2000 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}').email).toBe(
      CLIENT_COLUMN_SIZING.email.minWidth,
    );
  });

  it('ignores stray clicks, double-clicks on pristine table, second pointers, and cleans up on unmount or blur', () => {
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem');
    const view = render(<ResizableClientsTable />);
    mockHeaderWidths({ actionsEnable: 138, email: 320, inboundIds: 196 });

    const emailHandle = screen.getByRole('button', { name: 'Resize Client column' });

    // Stray click and double-click on pristine table never write to storage.
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    fireEvent.doubleClick(emailHandle);
    expect(setItemSpy).not.toHaveBeenCalled();
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // A second pointer cannot hijack or terminate an active gesture.
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 540 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(true);
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 900 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(true);
    expect(screen.getByTestId('email-width').textContent).toBe('360');

    // Window blur rolls back the uncommitted preview and clears cursor class without persisting.
    fireEvent(window, new Event('blur'));
    expect(document.body.classList.contains('is-col-resizing')).toBe(false);
    expect(screen.getByTestId('email-width').textContent).toBe('fluid');
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // pointercancel also rolls back an uncommitted preview without persisting.
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 4, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 4, clientX: 550 });
    expect(screen.getByTestId('email-width').textContent).toBe('370');
    fireEvent.pointerCancel(window, { pointerId: 4 });
    expect(screen.getByTestId('email-width').textContent).toBe('fluid');
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // Unmounting mid-drag removes listeners, clears cursor class, and never commits the preview.
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 3, clientX: 500 });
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
    mockHeaderWidths({ actionsEnable: 138, email: 320, inboundIds: 196 });

    const emailHandle = screen.getByRole('button', { name: 'Resize Client column' });
    fireEvent.keyDown(emailHandle, { key: 'ArrowRight' });
    expect(screen.getByTestId('email-width').textContent).toBe('336');

    fireEvent.keyDown(emailHandle, { key: 'Home' });
    expect(screen.getByTestId('email-width').textContent).toBe('fluid');
    ltr.unmount();

    render(<ResizableClientsTable rtl />);
    mockHeaderWidths({ actionsEnable: 138, email: 320, inboundIds: 196 });
    const rtlHandle = screen.getByRole('button', { name: 'Resize Client column' });
    // In RTL, ArrowLeft widens the trailing edge.
    fireEvent.keyDown(rtlHandle, { key: 'ArrowLeft' });
    expect(screen.getByTestId('email-width').textContent).toBe('336');
  });

  it('keeps Actions & Enabled and Traffic minimums above their non-shrinkable cell content', () => {
    // Actions: 70px 3x22 grid + 28px switch + 8px gap + 12px cell padding >= 118px.
    expect(CLIENT_COLUMN_SIZING.actionsEnable.minWidth).toBeGreaterThanOrEqual(120);
    // Traffic: non-compact ClientTrafficCell (228px) + 16px table-cell padding = 244px.
    expect(CLIENT_COLUMN_SIZING.traffic.minWidth).toBeGreaterThanOrEqual(244);
  });

  it('does not snap a wide fluid Client column down on the first drag on 2K/4K viewports', () => {
    render(<ResizableClientsTable />);
    // Simulate an unscaled 4K fluid Client column (~2700px) before the first drag.
    mockHeaderWidths({ actionsEnable: 148, email: 2700, inboundIds: 196 });

    const emailHandle = screen.getByRole('button', { name: 'Resize Client column' });
    fireEvent.pointerDown(emailHandle, { button: 0, pointerId: 1, clientX: 2800 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 2780 });
    expect(screen.getByTestId('email-width').textContent).toBe('2680');
    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
      email: 2680,
    });
  });
});
