import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import i18next from 'i18next';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import GeoBrowserModal from '@/components/geodata/GeoBrowserModal';
import { historyValueFormatter } from '@/lib/history-chart';
import { Status } from '@/models/status';
import ConnectionsCard from '@/pages/index/ConnectionsCard';
import XrayMetricsModal from '@/pages/index/XrayMetricsModal';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

type AxisValues = (u: unknown, splits: number[]) => string[];
const plots = vi.hoisted(() => [] as { axes: { values?: AxisValues }[] }[]);

vi.mock('uplot', () => ({
  default: class {
    static paths = { spline: () => undefined };
    axes: { values?: AxisValues }[];
    constructor(opts: { axes: { values?: AxisValues }[] }) {
      this.axes = opts.axes;
      plots.push(this);
    }
    setData() {}
    setSize() {}
    redraw() {}
    destroy() {}
  },
}));

// Persian digits differ from every browser default the suite may run under.
const PANEL_LANGUAGE = 'fa-IR';

function mockGet(responses: Record<string, unknown>) {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) => {
    const match = Object.keys(responses).find((path) => url.includes(path));
    return new Msg(true, '', match ? responses[match] : null);
  });
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
}

describe('counts follow the panel language', () => {
  beforeEach(() => act(async () => void (await i18next.changeLanguage(PANEL_LANGUAGE))));
  afterEach(async () => {
    await act(async () => void (await i18next.changeLanguage('en-US')));
    vi.restoreAllMocks();
    plots.length = 0;
  });

  it('labels packet rates and connection counts on history charts', () => {
    expect(historyValueFormatter('pkt/s', 'netPacketsIn', 'bytes')(12345)).toBe('۱۲٬۳۴۵/s');
    expect(historyValueFormatter('', 'tcpCount', 'bytes')(12345)).toBe('۱۲٬۳۴۵');
  });

  it('shows the dashboard connection counts', () => {
    renderWithProviders(
      <ConnectionsCard
        status={new Status({ tcpCount: 12345, udpCount: 678 })}
        tcp={[]}
        udp={[]}
        labels={[]}
        isMobile={false}
      />,
    );

    expect(screen.getByText('۱۳٬۰۲۳')).toBeTruthy();
    expect(screen.getByText('۱۲٬۳۴۵')).toBeTruthy();
    expect(screen.getByText('۶۷۸')).toBeTruthy();
  });

  it('labels the Xray object count chart', async () => {
    mockGet({
      '/server/xrayMetricsState': { enabled: true, listen: '', reason: '' },
      '/server/xrayMetricsHistory': [{ t: 1_700_000_000, v: 1 }],
    });
    renderWithProviders(<XrayMetricsModal open onClose={vi.fn()} />);

    fireEvent.click(screen.getByRole('tab', { name: 'Objects' }));

    await waitFor(() => expect(plots.at(-1)?.axes[1].values?.(null, [12345])).toEqual(['۱۲٬۳۴۵']));
  });

  it('shows geodata category and entry counts', async () => {
    mockGet({
      '/geodata/files': [
        { name: 'geosite.dat', kind: 'site', size: 1024, modifiedAt: 0, categories: 1200 },
      ],
      '/geodata/categories': {
        total: 1,
        items: [{ code: 'cn', entries: 12345, attributes: [] }],
      },
      '/geodata/entries': { total: 0, items: [] },
    });
    render(
      <QueryClientProvider client={makeTestQueryClient()}>
        <GeoBrowserModal open kind="site" value="" onApply={vi.fn()} onClose={vi.fn()} />
      </QueryClientProvider>,
    );

    expect(await screen.findByText('۱۲٬۳۴۵')).toBeTruthy();
    expect(screen.getByText(/categories ·/).textContent).toMatch(/^۱٬۲۰۰ categories/);
  });
});
