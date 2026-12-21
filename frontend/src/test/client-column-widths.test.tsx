import { useMemo } from 'react';
import { Table } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import ClientColumnPicker from '@/pages/clients/ClientColumnPicker';
import ResizableHeaderCell from '@/pages/clients/ResizableHeaderCell';
import { clientColumnOptions } from '@/pages/clients/columnVisibility';
import { CLIENT_COLUMN_SIZING, useClientColumnWidths } from '@/pages/clients/useColumnWidths';
import type { ClientColumnKey } from '@/pages/clients/useColumnWidths';

interface Row {
  email: string;
}

function ResizableClientsTable() {
  const {
    hasCustomWidths,
    widthFor,
    lockRenderedWidths,
    setColumnWidth,
    resetColumnWidth,
    resetAllWidths,
  } = useClientColumnWidths();

  const headerCellFor = (key: ClientColumnKey) => () =>
    ({
      columnKey: key,
      minWidth: CLIENT_COLUMN_SIZING[key].minWidth,
      onResizeStart: lockRenderedWidths,
      onResize: (width: number) => setColumnWidth(key, width),
      onResetWidth: () => resetColumnWidth(key),
    }) as React.HTMLAttributes<HTMLElement>;

  const columns = useMemo<ColumnsType<Row>>(
    () => [
      {
        title: 'Actions',
        key: 'actions',
        width: widthFor('actions'),
        onHeaderCell: headerCellFor('actions'),
        render: () => 'act',
      },
      {
        title: 'Client',
        key: 'email',
        width: widthFor('email'),
        onHeaderCell: headerCellFor('email'),
        dataIndex: 'email',
      },
      {
        title: 'Attached inbounds',
        key: 'inboundIds',
        width: widthFor('inboundIds'),
        onHeaderCell: headerCellFor('inboundIds'),
        render: () => 'NL',
      },
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [widthFor],
  );

  const components = useMemo(() => ({ header: { cell: ResizableHeaderCell } }), []);

  return (
    <>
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
    </>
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
  vi.restoreAllMocks();
});

describe('clients resizable column widths', () => {
  it('snapshots rendered widths on first drag, clamps to minWidth, and persists across remounts', () => {
    const first = render(<ResizableClientsTable />);
    mockHeaderWidths({ actions: 128, email: 320, inboundIds: 230 });

    const emailHandle = document.querySelector<HTMLElement>(
      'th[data-col-key="email"] .col-resize-handle',
    )!;
    fireEvent.pointerDown(emailHandle, { button: 0, clientX: 500 });
    fireEvent.pointerMove(window, { clientX: 580 });
    fireEvent.pointerUp(window);

    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
      actions: 128,
      email: 400,
      inboundIds: 230,
    });

    // Dragging far left clamps to the column's minWidth rather than collapsing it.
    fireEvent.pointerDown(emailHandle, { button: 0, clientX: 500 });
    fireEvent.pointerMove(window, { clientX: 100 });
    fireEvent.pointerUp(window);

    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}').email).toBe(
      CLIENT_COLUMN_SIZING.email.minWidth,
    );
    first.unmount();

    render(<ResizableClientsTable />);
    fireEvent.click(screen.getByRole('button', { name: /Columns/ }));
    const menu = document.querySelector('.ant-dropdown') as HTMLElement;
    expect(within(menu).getByText('Reset column widths')).toBeTruthy();

    fireEvent.click(within(menu).getByText('Reset column widths'));
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
  });

  it('resets a single column width on double-click and ignores corrupt stored JSON', () => {
    localStorage.setItem('clientsColumnWidths', '{not-json');
    const first = render(<ResizableClientsTable />);
    fireEvent.click(screen.getByRole('button', { name: /Columns/ }));
    const menu = document.querySelector('.ant-dropdown') as HTMLElement;
    expect(within(menu).queryByText('Reset column widths')).toBeNull();
    first.unmount();

    localStorage.setItem(
      'clientsColumnWidths',
      JSON.stringify({ email: 360, inboundIds: 280, unknownCol: 999 }),
    );
    render(<ResizableClientsTable />);
    const emailHandle = document.querySelector<HTMLElement>(
      'th[data-col-key="email"] .col-resize-handle',
    )!;
    fireEvent.doubleClick(emailHandle);

    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
      inboundIds: 280,
    });
  });

  it('does not freeze or persist column widths on a stray click or double-click on a pristine table', () => {
    render(<ResizableClientsTable />);
    mockHeaderWidths({ actions: 128, email: 320, inboundIds: 230 });

    const emailHandle = document.querySelector<HTMLElement>(
      'th[data-col-key="email"] .col-resize-handle',
    )!;

    // Single click without drag.
    fireEvent.pointerDown(emailHandle, { button: 0, clientX: 500 });
    fireEvent.pointerUp(window);
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();

    // Double-click reset gesture on a pristine table (two pointerdowns + dblclick).
    fireEvent.pointerDown(emailHandle, { button: 0, clientX: 500 });
    fireEvent.pointerUp(window);
    fireEvent.pointerDown(emailHandle, { button: 0, clientX: 500 });
    fireEvent.pointerUp(window);
    fireEvent.doubleClick(emailHandle);
    expect(localStorage.getItem('clientsColumnWidths')).toBeNull();
  });
});
