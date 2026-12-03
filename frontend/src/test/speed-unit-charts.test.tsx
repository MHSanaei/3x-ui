import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { Sparkline } from '@/components/viz';
import { setSpeedUnit } from '@/hooks/useSpeedUnit';
import SystemHistoryModal from '@/pages/index/SystemHistoryModal';
import { Status } from '@/models/status';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

interface FakePlot {
  axes: { values?: (u: unknown, splits: number[]) => string[] }[];
  redraws: unknown[][];
}

const plots = vi.hoisted(() => [] as FakePlot[]);

vi.mock('uplot', () => ({
  default: class {
    static paths = { spline: () => undefined };
    static pxRatio = 1;
    axes: FakePlot['axes'];
    redraws: unknown[][] = [];
    constructor(opts: Pick<FakePlot, 'axes'>) {
      this.axes = opts.axes;
      plots.push(this);
    }
    setData() {}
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

  it('shows the system history network chart in bits when selected', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', [{ t: 1_700_000_000, v: 1 }]));
    renderWithProviders(<SystemHistoryModal open status={new Status()} onClose={() => {}} />);
    fireEvent.click(screen.getByRole('tab', { name: /Bandwidth/ }));

    await waitFor(() => expect(axisLabel(125_000)).toBe('122 KB/s'));
    act(() => setSpeedUnit('bits'));
    await waitFor(() => expect(axisLabel(125_000)).toBe('1 Mbit/s'));
  });
});
