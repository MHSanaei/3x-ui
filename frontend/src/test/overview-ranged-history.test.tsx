import { act, renderHook, waitFor } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';

import { Status } from '@/models/status';
import { mean, peak, useOverviewHistory } from '@/pages/index/useOverviewHistory';
import { TimeFormatter } from '@/utils';

const { get } = vi.hoisted(() => ({ get: vi.fn() }));
vi.mock('@/utils', async (importOriginal) => {
  const original = await importOriginal<typeof import('@/utils')>();
  return { ...original, HttpUtil: { get } };
});

const metricKeys = [
  'cpu',
  'mem',
  'swap',
  'diskUsage',
  'netUp',
  'netDown',
  'tcpCount',
  'udpCount',
] as const;

type Rollups = Record<(typeof metricKeys)[number], { t: number; v: number }[]>;

function rollups(cpu: number): Rollups {
  return Object.fromEntries(
    metricKeys.map((key) => [key, [{ t: 1, v: key === 'cpu' ? cpu : 5 }]]),
  ) as Rollups;
}

const ranged = (path: unknown) => String(path).includes('/overviewHistory/');

beforeEach(() => {
  get.mockReset();
});

it('ignores an answer that arrives after the range was changed', async () => {
  let releaseSixHours!: (value: { success: boolean; obj: Rollups }) => void;
  const sixHours = new Promise<{ success: boolean; obj: Rollups }>((resolve) => {
    releaseSixHours = resolve;
  });
  get.mockImplementation((path: string) =>
    path.endsWith('/overviewHistory/360')
      ? sixHours
      : Promise.resolve({ success: true, obj: ranged(path) ? rollups(90) : [] }),
  );

  const status = new Status({ cpu: 1 });
  const { result, rerender } = renderHook(
    ({ bucket }) => useOverviewHistory(status, true, bucket),
    { initialProps: { bucket: 360 } },
  );
  rerender({ bucket: 720 });
  await waitFor(() => expect(result.current.series.cpu).toEqual([90]));
  await act(async () => releaseSixHours({ success: true, obj: rollups(20) }));

  expect(result.current.series.cpu).toEqual([90]);
  expect(get.mock.calls.map((call) => call[0]).filter(ranged)).toEqual([
    '/panel/api/server/overviewHistory/360',
    '/panel/api/server/overviewHistory/720',
  ]);
});

it('clears the chart on a range change instead of showing the old range under the new label', async () => {
  let releaseTwelveHours!: (value: { success: boolean; obj: Rollups }) => void;
  const twelveHours = new Promise<{ success: boolean; obj: Rollups }>((resolve) => {
    releaseTwelveHours = resolve;
  });
  get.mockImplementation((path: string) =>
    path.endsWith('/overviewHistory/720')
      ? twelveHours
      : Promise.resolve({ success: true, obj: ranged(path) ? rollups(20) : [] }),
  );

  const status = new Status({ cpu: 1 });
  const { result, rerender } = renderHook(
    ({ bucket }) => useOverviewHistory(status, true, bucket),
    { initialProps: { bucket: 360 } },
  );
  await waitFor(() => expect(result.current.series.cpu).toEqual([20]));
  rerender({ bucket: 720 });
  expect(result.current.series.cpu).toEqual([]);
  await act(async () => releaseTwelveHours({ success: true, obj: rollups(90) }));

  expect(result.current.series.cpu).toEqual([90]);
});

it('leaves a metric the host cannot report empty instead of drawing zeros', async () => {
  const obj = rollups(10);
  obj.netUp = [];
  get.mockImplementation((path: string) =>
    Promise.resolve({ success: true, obj: ranged(path) ? obj : [] }),
  );

  const status = new Status();
  const { result } = renderHook(() => useOverviewHistory(status, true, 60));
  await waitFor(() => expect(result.current.series.mem).toEqual([5]));
  expect(result.current.series.netUp).toEqual([]);
});

it('keeps sampling the live trend while a longer range is shown', async () => {
  get.mockImplementation((path: string) =>
    Promise.resolve({ success: true, obj: ranged(path) ? rollups(90) : [] }),
  );

  const { result, rerender } = renderHook(
    ({ status, bucket }) => useOverviewHistory(status, true, bucket),
    { initialProps: { status: new Status({ cpu: 11 }), bucket: 720 } },
  );
  await waitFor(() => expect(result.current.series.cpu).toEqual([90]));
  rerender({ status: new Status({ cpu: 12 }), bucket: 720 });
  await act(async () => rerender({ status: new Status({ cpu: 13 }), bucket: 2 }));

  expect(result.current.series.cpu).toEqual([11, 12, 13]);
});

it('only seeds buckets older than the live samples collected while a longer range was open', async () => {
  const now = vi.spyOn(Date, 'now').mockReturnValue(101_000);
  try {
    get.mockImplementation(async (path: string) => ({
      success: true,
      obj: ranged(path)
        ? rollups(90)
        : [
            { t: 96, v: 20 },
            { t: 98, v: 30 },
            { t: 100, v: 91 },
            { t: 102, v: 92 },
            { t: 104, v: 93 },
          ],
    }));
    const { result, rerender } = renderHook(
      ({ status, bucket }) => useOverviewHistory(status, true, bucket),
      { initialProps: { status: new Status({ cpu: 11 }), bucket: 60 } },
    );
    now.mockReturnValue(103_000);
    rerender({ status: new Status({ cpu: 12 }), bucket: 60 });
    now.mockReturnValue(105_000);
    rerender({ status: new Status({ cpu: 13 }), bucket: 2 });

    await waitFor(() => expect(result.current.series.cpu).toEqual([20, 30, 11, 12, 13]));
    expect(result.current.labels).toHaveLength(5);
  } finally {
    now.mockRestore();
  }
});

it('seeds a changed resource scope only up to its first status sample', async () => {
  const now = vi.spyOn(Date, 'now').mockReturnValue(101_000);
  try {
    get.mockResolvedValue({
      success: true,
      obj: [{ t: 98, v: 20 }],
    });
    const { result, rerender } = renderHook(({ status }) => useOverviewHistory(status, true, 2), {
      initialProps: { status: new Status({ cpu: 11, resourceScope: 'host' }) },
    });
    await waitFor(() => expect(result.current.series.cpu).toEqual([20, 11]));

    now.mockReturnValue(111_000);
    get.mockClear();
    get.mockResolvedValue({
      success: true,
      obj: [
        { t: 108, v: 30 },
        { t: 110, v: 99 },
      ],
    });
    rerender({ status: new Status({ cpu: 12, resourceScope: 'container' }) });

    await waitFor(() => expect(result.current.series.cpu).toEqual([30, 12]));
    expect(get.mock.calls.map(([path]) => path)).toEqual([
      '/panel/api/server/history/cpu/2',
      '/panel/api/server/history/swap/2',
    ]);
  } finally {
    now.mockRestore();
  }
});

const liveRequests = () =>
  get.mock.calls.map(([path]) => String(path)).filter((path) => path.includes('/history/'));

function sample(resourceScope: string, cpu: number, swap: number, up: number) {
  return new Status({
    resourceScope,
    cpu,
    swap: { current: swap, total: 100 },
    netIO: { up, down: 0 },
  });
}

it('reseeds CPU and SWAP after sampling A → B → A while the live seed is disabled', async () => {
  const now = vi.spyOn(Date, 'now').mockReturnValue(101_000);
  try {
    get.mockResolvedValue({ success: true, obj: [{ t: 98, v: 7 }] });
    const { result, rerender } = renderHook(
      ({ status, bucket }) => useOverviewHistory(status, true, bucket),
      { initialProps: { status: sample('host', 11, 15, 8), bucket: 2 } },
    );
    await waitFor(() => expect(result.current.series.cpu).toEqual([7, 11]));
    get.mockClear();

    get.mockImplementation(async (path: string) => ({
      success: true,
      obj: ranged(path)
        ? rollups(90)
        : [
            { t: 104, v: path.includes('/cpu/') ? 24 : 32 },
            { t: 108, v: 99 },
          ],
    }));
    now.mockReturnValue(105_000);
    rerender({ status: sample('container', 41, 42, 9), bucket: 30 });
    now.mockReturnValue(109_000);
    const host = sample('host', 20, 36, 10);
    rerender({ status: host, bucket: 30 });
    expect(liveRequests()).toEqual([]);

    rerender({ status: host, bucket: 2 });
    await waitFor(() => expect(result.current.series.cpu).toEqual([24, 20]));
    expect(result.current.series.swap).toEqual([32, 36]);
    expect(result.current.series.netUp).toEqual([7, 8, 9, 10]);
    expect(result.current.labels).toHaveLength(4);
    expect(liveRequests()).toEqual([
      '/panel/api/server/history/cpu/2',
      '/panel/api/server/history/swap/2',
    ]);
  } finally {
    now.mockRestore();
  }
});

it('seeds the first live visit from separate CPU/SWAP and unscoped cutoffs', async () => {
  const now = vi.spyOn(Date, 'now').mockReturnValue(101_000);
  try {
    get.mockImplementation(async (path: string) => ({
      success: true,
      obj: ranged(path)
        ? rollups(90)
        : [
            { t: 104, v: 88 },
            { t: 98, v: 7 },
            { t: 102, v: 24 },
            { t: 100, v: 20 },
            { t: 104, v: 28 },
            { t: 106, v: 99 },
            { t: 108, v: 99 },
          ],
    }));
    const { result, rerender } = renderHook(
      ({ status, bucket }) => useOverviewHistory(status, true, bucket),
      { initialProps: { status: sample('host', 11, 15, 8), bucket: 30 } },
    );
    now.mockReturnValue(107_000);
    rerender({ status: sample('container', 30, 40, 9), bucket: 30 });
    expect(liveRequests()).toEqual([]);

    now.mockReturnValue(109_000);
    rerender({ status: sample('container', 41, 43, 10), bucket: 2 });
    await waitFor(() => expect(result.current.series.cpu).toEqual([7, 20, 24, 28, 30, 41]));
    expect(result.current.series.swap).toEqual([7, 20, 24, 28, 40, 43]);
    expect(mean(result.current.series.cpu)).toBe(25);
    expect(peak(result.current.series.swap)).toBe(43);
    expect(result.current.series.netUp).toEqual([7, 8, 9, 10]);
    expect(result.current.labels).toEqual([98, 101, 107, 109].map(TimeFormatter.formatClock));
    expect(liveRequests()).toHaveLength(metricKeys.length);
  } finally {
    now.mockRestore();
  }
});

it('discards late live and ranged responses through rapid range and scope changes', async () => {
  const now = vi.spyOn(Date, 'now').mockReturnValue(101_000);
  try {
    let releaseLive!: (msg: { success: boolean; obj: { t: number; v: number }[] }) => void;
    const oldLive = new Promise<{ success: boolean; obj: { t: number; v: number }[] }>(
      (resolve) => {
        releaseLive = resolve;
      },
    );
    let releaseRanged!: (msg: { success: boolean; obj: Rollups }) => void;
    const oldRanged = new Promise<{ success: boolean; obj: Rollups }>((resolve) => {
      releaseRanged = resolve;
    });
    get.mockReturnValue(oldLive);
    const { result, rerender } = renderHook(
      ({ status, bucket }) => useOverviewHistory(status, true, bucket),
      { initialProps: { status: sample('host', 11, 15, 8), bucket: 2 } },
    );

    now.mockReturnValue(105_000);
    get.mockClear();
    get.mockReturnValue(oldRanged);
    rerender({ status: sample('container', 90, 91, 9), bucket: 30 });
    now.mockReturnValue(107_000);
    get.mockResolvedValue({ success: true, obj: rollups(44) });
    const host = sample('host', 20, 36, 10);
    rerender({ status: host, bucket: 60 });
    await waitFor(() => expect(result.current.series.cpu).toEqual([44]));
    expect(liveRequests()).toEqual([]);

    await act(async () => releaseRanged({ success: true, obj: rollups(99) }));
    expect(result.current.series.cpu).toEqual([44]);

    get.mockResolvedValue({ success: true, obj: [{ t: 98, v: 7 }] });
    rerender({ status: host, bucket: 2 });
    await waitFor(() => expect(result.current.series.cpu).toEqual([7, 20]));
    await act(async () => releaseLive({ success: true, obj: [{ t: 96, v: 99 }] }));
    expect(result.current.series.cpu).toEqual([7, 20]);
    expect(result.current.series.swap).toEqual([7, 36]);
    expect(result.current.series.netUp).toEqual([7, 8, 9, 10]);
    expect(result.current.labels).toHaveLength(4);
  } finally {
    now.mockRestore();
  }
});

it.each([
  ['ahead', 2_300],
  ['behind', 1_700],
] as const)(
  'keeps live history ordered and bounded when the server clock is far %s',
  async (_, serverTime) => {
    const now = vi.spyOn(Date, 'now').mockReturnValue(2_001_000);
    try {
      get.mockResolvedValue({ success: true, obj: [{ t: serverTime, v: 99 }] });
      const sampledHost = sample('host', 20, 36, 10);
      const { result } = renderHook(() => useOverviewHistory(sampledHost, true));
      await act(async () => undefined);
      expect(liveRequests()).toHaveLength(metricKeys.length);
      expect(result.current.series.cpu).toEqual([20]);
      expect(result.current.series.swap).toEqual([36]);
      expect(result.current.series.netUp).toEqual([10]);
      expect(result.current.labels).toEqual([TimeFormatter.formatClock(2_001)]);
    } finally {
      now.mockRestore();
    }
  },
);
