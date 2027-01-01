import { fireEvent, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import InboundList from '@/pages/inbounds/list/InboundList';
import {
  INBOUND_COLUMN_SIZING,
  MAX_INBOUND_COLUMN_WIDTH,
} from '@/pages/inbounds/list/useInboundColumnWidths';
import type { DBInboundRecord, InboundListProps } from '@/pages/inbounds/list/types';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

const STORAGE_KEY = 'inboundsColumnWidths';
const noop = () => {};

function sampleInbound(id: number, overrides: Partial<DBInboundRecord> = {}): DBInboundRecord {
  return {
    id,
    enable: true,
    remark: `NL N${id} • Primary`,
    subSortIndex: id,
    port: 443 + id,
    protocol: 'vless',
    up: 1024 * 1024 * 50,
    down: 1024 * 1024 * 250,
    total: 0,
    expiryTime: 0,
    _expiryTime: null,
    settings: {},
    streamSettings: { network: 'tcp', security: 'reality' },
    ...overrides,
  };
}

function makeProps(overrides: Partial<InboundListProps> = {}): InboundListProps {
  return {
    dbInbounds: [sampleInbound(1), sampleInbound(2, { enable: false })],
    clientCount: {},
    clientCountsPending: false,
    inboundSpeed: { 1: { up: 24576, down: 184320 } },
    expireDiff: 0,
    trafficDiff: 0,
    pageSize: 50,
    isMobile: false,
    subEnable: false,
    nodesById: new Map(),
    hasActiveNode: false,
    hosts: [],
    onAddInbound: noop,
    onGeneralAction: noop,
    onRowAction: noop,
    onBulkDelete: async () => true,
    ...overrides,
  };
}

function renderList(overrides: Partial<InboundListProps> = {}, dir: 'ltr' | 'rtl' = 'ltr') {
  return renderWithProviders(
    <div dir={dir}>
      <MemoryRouter>
        <InboundList {...makeProps(overrides)} />
      </MemoryRouter>
    </div>,
  );
}

function mockHeaderWidths(widths: Record<string, number>) {
  document.querySelectorAll<HTMLTableCellElement>('th[data-col-key]').forEach((th) => {
    const key = th.getAttribute('data-col-key') || '';
    const w = widths[key] ?? 150;
    Object.defineProperty(th, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({
        width: w,
        height: 36,
        top: 0,
        left: 0,
        right: w,
        bottom: 36,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      }),
    });
  });
}

describe('inbounds resizable column widths', () => {
  beforeEach(() => {
    localStorage.clear();
    vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.classList.remove('is-col-resizing');
  });

  it('persists only the dragged column in inboundsColumnWidths without touching Clients storage', () => {
    localStorage.setItem('clientsColumnWidths', JSON.stringify({ inboundIds: 260 }));
    renderList();
    const setItemSpy = vi.spyOn(Storage.prototype, 'setItem');
    mockHeaderWidths({ protocol: 196, remark: 340, traffic: 236 });

    expect(screen.queryByTestId('inbound-reset-widths')).toBeNull();

    const protocolHandle = screen.getByRole('button', { name: 'Resize Protocol column' });
    fireEvent.pointerDown(protocolHandle, { button: 0, pointerId: 1, clientX: 400 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 460 });
    expect(setItemSpy).not.toHaveBeenCalled();

    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(setItemSpy).toHaveBeenCalledTimes(1);
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')).toEqual({ protocol: 256 });
    expect(JSON.parse(localStorage.getItem('clientsColumnWidths') || '{}')).toEqual({
      inboundIds: 260,
    });
    expect(screen.getByTestId('inbound-reset-widths')).toBeTruthy();

    fireEvent.click(screen.getByTestId('inbound-reset-widths'));
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
    expect(screen.queryByTestId('inbound-reset-widths')).toBeNull();
  });

  it('clamps to minWidth and MAX_INBOUND_COLUMN_WIDTH, filters corrupt JSON, and avoids 4K snap', () => {
    localStorage.setItem(STORAGE_KEY, '{not-json');
    const first = renderList();
    mockHeaderWidths({ remark: 2700, action: 118 });

    const remarkHandle = screen.getByRole('button', { name: 'Resize Remark column' });
    fireEvent.pointerDown(remarkHandle, { button: 0, pointerId: 1, clientX: 2800 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 2780 });
    fireEvent.pointerUp(window, { pointerId: 1 });
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')).toEqual({ remark: 2680 });

    fireEvent.doubleClick(remarkHandle);
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();

    const actionHandle = screen.getByRole('button', { name: 'Resize Actions & Enabled column' });
    fireEvent.pointerDown(actionHandle, { button: 0, pointerId: 2, clientX: 300 });
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 50 });
    fireEvent.pointerUp(window, { pointerId: 2 });
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')).toEqual({
      action: INBOUND_COLUMN_SIZING.action.minWidth,
    });

    fireEvent.pointerDown(remarkHandle, { button: 0, pointerId: 3, clientX: 500 });
    fireEvent.pointerMove(window, {
      pointerId: 3,
      clientX: 500 + MAX_INBOUND_COLUMN_WIDTH + 500,
    });
    fireEvent.pointerUp(window, { pointerId: 3 });
    expect(JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}').remark).toBe(
      MAX_INBOUND_COLUMN_WIDTH,
    );
    first.unmount();
  });

  it('rolls back preview on pointercancel, window blur, and unmount without persisting', () => {
    const view = renderList();
    mockHeaderWidths({ traffic: 136 });

    const trafficTh = document.querySelector<HTMLTableCellElement>('th[data-col-key="traffic"]')!;
    const trafficCol =
      document.querySelectorAll<HTMLTableColElement>('colgroup col')[trafficTh.cellIndex]!;
    const widthBefore = trafficCol.style.width;
    const trafficHandle = screen.getByRole('button', { name: 'Resize Traffic column' });

    fireEvent.pointerDown(trafficHandle, { button: 0, pointerId: 1, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 1, clientX: 560 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(true);
    expect(trafficCol.style.width).toBe('196px');
    fireEvent.pointerCancel(window, { pointerId: 1 });
    expect(document.body.classList.contains('is-col-resizing')).toBe(false);
    expect(trafficCol.style.width).toBe(widthBefore);
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();

    fireEvent.pointerDown(trafficHandle, { button: 0, pointerId: 2, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 2, clientX: 560 });
    expect(trafficCol.style.width).toBe('196px');
    fireEvent(window, new Event('blur'));
    expect(document.body.classList.contains('is-col-resizing')).toBe(false);
    expect(trafficCol.style.width).toBe(widthBefore);
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();

    fireEvent.pointerDown(trafficHandle, { button: 0, pointerId: 3, clientX: 500 });
    fireEvent.pointerMove(window, { pointerId: 3, clientX: 540 });
    view.unmount();
    expect(document.body.classList.contains('is-col-resizing')).toBe(false);
    expect(localStorage.getItem(STORAGE_KEY)).toBeNull();
  });

  it('supports keyboard resizing in LTR and RTL and tolerates blocked storage', () => {
    const origSet = Storage.prototype.setItem;
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (
      this: Storage,
      key: string,
      value: string,
    ) {
      if (key === STORAGE_KEY) throw new DOMException('Blocked', 'SecurityError');
      return origSet.call(this, key, value);
    });

    const ltr = renderList({}, 'ltr');
    mockHeaderWidths({ protocol: 204 });
    const ltrHandle = screen.getByRole('button', { name: 'Resize Protocol column' });
    fireEvent.keyDown(ltrHandle, { key: 'ArrowRight' });
    expect(screen.getByTestId('inbound-reset-widths')).toBeTruthy();
    fireEvent.keyDown(ltrHandle, { key: 'Home' });
    expect(screen.queryByTestId('inbound-reset-widths')).toBeNull();
    ltr.unmount();

    renderList({}, 'rtl');
    mockHeaderWidths({ protocol: 204 });
    const rtlHandle = screen.getByRole('button', { name: 'Resize Protocol column' });
    fireEvent.keyDown(rtlHandle, { key: 'ArrowLeft' });
    expect(screen.getByTestId('inbound-reset-widths')).toBeTruthy();
  });

  it('keeps a fallback fluid column when no inbound has a remark and preserves speed sorting', () => {
    const noRemarks = [sampleInbound(1, { remark: '' }), sampleInbound(2, { remark: '' })];
    renderList({
      dbInbounds: noRemarks,
      inboundSpeed: {
        1: { up: 1000, down: 2000 },
        2: { up: 50000, down: 90000 },
      },
    });

    // Without Remark, Protocol is the fluid fallback (no inline width on its col).
    const cols = Array.from(document.querySelectorAll<HTMLTableColElement>('colgroup col'));
    expect(cols.some((col) => !col.style.width)).toBe(true);

    // Live speed sorting still brings the faster inbound (#2) to the top.
    fireEvent.click(screen.getByRole('columnheader', { name: 'Speed' }));
    fireEvent.click(screen.getByRole('columnheader', { name: 'Speed' }));
    const rowKeys = screen
      .getAllByRole('row')
      .slice(1)
      .map((row) => row.getAttribute('data-row-key'));
    expect(rowKeys).toEqual(['2', '1']);
  });
});
