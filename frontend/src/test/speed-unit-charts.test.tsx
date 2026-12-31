import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { Sparkline } from '@/components/viz';
import { setSpeedUnit } from '@/hooks/useSpeedUnit';
import { historyValueFormatter } from '@/lib/history-chart';
import SystemHistoryModal from '@/pages/index/SystemHistoryModal';
import NodeHistoryModal from '@/pages/nodes/NodeHistoryModal';
import { Status } from '@/models/status';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

interface FakePlot {
  axes: { values?: (u: unknown, splits: number[]) => string[] }[];
  redraws: unknown[][];
  cursor: { left: number; top: number };
  cursorMoves: unknown[];
  hooks: Record<'init' | 'setCursor', ((u: unknown) => void)[]>;
}

const plots = vi.hoisted(() => [] as FakePlot[]);

vi.mock('uplot', () => ({
  default: class {
    static paths = { spline: () => undefined };
    static pxRatio = 1;
    axes: FakePlot['axes'];
    redraws: unknown[][] = [];
    cursor = { left: -10, top: -10 };
    cursorMoves: unknown[] = [];
    hooks: FakePlot['hooks'];
    constructor(opts: Pick<FakePlot, 'axes' | 'hooks'>) {
      this.axes = opts.axes;
      this.hooks = opts.hooks;
      plots.push(this);
    }
    setData() {}
    setCursor(position: unknown) {
      this.cursorMoves.push(position);
    }
    setSize() {}
    redraw(...args: unknown[]) {
      this.redraws.push(args);
    }
    destroy() {}
  },
}));

const axisLabel = (value: number) => plots.at(-1)?.axes[1].values?.(null, [value])[0];

describe('speed unit on charts', () => {
  afterEach(() => {
    act(() => setSpeedUnit('bytes'));
    plots.length = 0;
  });

  // uPlot caches tick labels, so a new formatter alone leaves the axis in the old unit.
  it('recomputes the axis labels when the formatter changes without new data', () => {
    const data = [1, 2];
    const labels = ['a', 'b'];
    const { rerender } = render(
      <Sparkline data={data} labels={labels} showAxes yFormatter={(v) => `${v} B`} />,
    );
    const plot = plots.at(-1)!;
    plot.redraws.length = 0;

    rerender(<Sparkline data={data} labels={labels} showAxes yFormatter={(v) => `${v} bit`} />);

    expect(plot.redraws).toContainEqual([false, true]);
    expect(axisLabel(5)).toBe('5 bit');
  });

  it('leaves the axes alone when the default formatter is rerendered', () => {
    const data = [1, 2];
    const labels = ['a', 'b'];
    const { rerender } = render(<Sparkline data={data} labels={labels} showAxes />);
    const plot = plots.at(-1)!;
    plot.redraws.length = 0;

    rerender(<Sparkline data={data} labels={labels} showAxes />);

    expect(plot.redraws).toEqual([]);
  });

  it('refreshes an open tooltip when the formatter changes', () => {
    const data = [1, 2];
    const labels = ['a', 'b'];
    const { rerender } = render(
      <Sparkline data={data} labels={labels} showTooltip yFormatter={(v) => `${v} B`} />,
    );
    const plot = plots.at(-1)!;
    plot.cursor = { left: 5, top: 7 };
    plot.cursorMoves.length = 0;

    rerender(<Sparkline data={data} labels={labels} showTooltip yFormatter={(v) => `${v} bit`} />);

    expect(plot.cursorMoves).toEqual([{ left: 5, top: 7 }]);
  });

  // The 56px axis gutter clips "632.01 Kbit/s", so ticks carry three significant digits.
  it.each([
    [248_750, '1.99 Mbit/s'],
    [156_250, '1.25 Mbit/s'],
    [187_500, '1.5 Mbit/s'],
    [79_001, '632 Kbit/s'],
    [1_562_625, '12.5 Mbit/s'],
    [125_000, '1 Mbit/s'],
    [1.25, '10 bit/s'],
  ])('labels a %s B/s network tick in short bits', (bytes, expected) => {
    expect(historyValueFormatter('B/s', 'netUp', 'bits')(bytes)).toBe(expected);
  });

  it('leaves disk rates in compact bytes when bits are selected', () => {
    expect(historyValueFormatter('B/s', 'diskRead', 'bits')(1536)).toBe('1 KB/s');
  });

  it('shows the system history network chart in bits when selected', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', [{ t: 1_700_000_000, v: 1 }]));
    renderWithProviders(<SystemHistoryModal open status={new Status()} onClose={() => {}} />);
    fireEvent.click(screen.getByRole('tab', { name: /Bandwidth/ }));

    await waitFor(() => expect(axisLabel(125_000)).toBe('122 KB/s'));
    act(() => setSpeedUnit('bits'));
    await waitFor(() => expect(axisLabel(125_000)).toBe('1 Mbit/s'));
  });

  it('shows the full bit rate in the system history tooltip', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(
      new Msg(true, '', [{ t: 1_700_000_000, v: 79_001 }]),
    );
    act(() => setSpeedUnit('bits'));
    renderWithProviders(<SystemHistoryModal open status={new Status()} onClose={() => {}} />);
    fireEvent.click(screen.getByRole('tab', { name: /Bandwidth/ }));
    await waitFor(() => expect(axisLabel(79_001)).toBe('632 Kbit/s'));

    const over = document.createElement('div');
    const u = { over, cursor: { idx: 0, left: 1, top: 1 } };
    const plot = plots.at(-1)!;
    await waitFor(() => {
      over.textContent = '';
      plot.hooks.init[0](u);
      plot.hooks.setCursor[0](u);
      expect(over.textContent).toContain('632.01 Kbit/s');
    });
  });
  it('honors the selected network speed unit in node history axes and tooltips', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(
      new Msg(true, '', [{ t: 1_700_000_000, v: 79_001 }]),
    );
    renderWithProviders(<NodeHistoryModal node={{ id: 7, name: 'edge' }} onClose={() => {}} />);
    fireEvent.click(screen.getByRole('tab', { name: /Bandwidth/ }));

    await waitFor(() => expect(axisLabel(125_000)).toBe('122 KB/s'));
    act(() => setSpeedUnit('bits'));
    await waitFor(() => expect(axisLabel(125_000)).toBe('1 Mbit/s'));
    expect(axisLabel(79_001)).toBe('632 Kbit/s');

    const over = document.createElement('div');
    const u = { over, cursor: { idx: 0, left: 1, top: 1 } };
    const plot = plots.at(-1)!;
    await waitFor(() => {
      over.textContent = '';
      plot.hooks.init[0](u);
      plot.hooks.setCursor[0](u);
      expect(over.textContent).toContain('632.01 Kbit/s');
    });

    fireEvent.click(screen.getByRole('tab', { name: /CPU/ }));
    await waitFor(() => expect(axisLabel(50)).toBe('50.0%'));
  });
});
