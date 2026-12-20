import { useEffect, useMemo, useState } from 'react';

import { HttpUtil, TimeFormatter } from '@/utils';
import type { Status } from '@/models/status';

const OVERVIEW_WINDOW = 72;
const SEED_BUCKET_SECONDS = 2;
// The server answers a ranged request with at most this many points per series.
const RANGED_POINTS = 60;

export const LIVE_BUCKET_SECONDS = 2;

const SERIES_KEYS = [
  'cpu',
  'mem',
  'swap',
  'diskUsage',
  'netUp',
  'netDown',
  'tcpCount',
  'udpCount',
] as const;

export type OverviewSeriesKey = (typeof SERIES_KEYS)[number];

export interface OverviewHistory {
  series: Record<OverviewSeriesKey, number[]>;
  labels: string[];
}

interface HistoryPoint {
  t: number;
  v: number;
}

interface HistoryWindow {
  series: Record<OverviewSeriesKey, number[]>;
  times: number[];
}

function emptySeries(): Record<OverviewSeriesKey, number[]> {
  return Object.fromEntries(SERIES_KEYS.map((key) => [key, [] as number[]])) as Record<
    OverviewSeriesKey,
    number[]
  >;
}

function emptyWindow(): HistoryWindow {
  return { series: emptySeries(), times: [] };
}

function sampleOf(status: Status): Record<OverviewSeriesKey, number> {
  return {
    cpu: status.cpu.percent,
    mem: status.mem.percent,
    swap: status.swap.percent,
    diskUsage: status.disk.percent,
    netUp: status.netIO.up,
    netDown: status.netIO.down,
    tcpCount: status.tcpCount,
    udpCount: status.udpCount,
  };
}

function tailWindow<T>(values: T[]): T[] {
  return values.slice(-OVERVIEW_WINDOW);
}

export function mean(values: number[]): number {
  if (values.length === 0) return 0;
  let total = 0;
  for (const v of values) total += v;
  return total / values.length;
}

export function peak(values: number[]): number {
  let max = 0;
  for (const v of values) if (v > max) max = v;
  return max;
}

/* the seed bucket must be in the backend's allowedHistoryBuckets whitelist;
   2s is the smallest and matches the status poll cadence */
interface LiveHistoryWindow extends HistoryWindow {
  scopeEpoch: number;
  scopeSeeded: boolean;
  unscopedSeeded: boolean;
  scopeSampledAt?: number;
}

function seedTimesBefore(times: Iterable<number>, firstSample: number, windowStart: number) {
  return [...new Set(times)]
    .filter((t) => t >= windowStart && t + SEED_BUCKET_SECONDS <= firstSample)
    .sort((a, b) => a - b);
}

function useLiveTrend(status: Status, hasData: boolean, enabled: boolean): OverviewHistory {
  const [trend, setTrend] = useState<LiveHistoryWindow>(() => ({
    ...emptyWindow(),
    scopeEpoch: 0,
    scopeSeeded: false,
    unscopedSeeded: false,
  }));
  const { scopeEpoch, scopeSeeded, unscopedSeeded } = trend;
  const scope = status.resourceScope;

  useEffect(() => {
    // The placeholder has no resource scope. Wait for the first real status,
    // then seed each scope once even if polling temporarily loses data.
    if (!enabled || !hasData || scopeSeeded) return;
    let cancelled = false;
    const keys = unscopedSeeded ? (['cpu', 'swap'] as const) : SERIES_KEYS;

    const seed = async () => {
      const responses = new Map<OverviewSeriesKey, HistoryPoint[]>();
      await Promise.all(
        keys.map(async (key) => {
          const msg = await HttpUtil.get<HistoryPoint[]>(
            `/panel/api/server/history/${key}/${SEED_BUCKET_SECONDS}`,
            undefined,
            { silent: true },
          );
          if (msg?.success && Array.isArray(msg.obj)) responses.set(key, msg.obj);
        }),
      );
      if (cancelled || responses.size === 0) return;

      let axis: HistoryPoint[] = [];
      for (const points of responses.values()) {
        if (points.length > axis.length) axis = points;
      }
      const axisTimes = axis.map((p) => Number(p.t));
      setTrend((prev) => {
        if (prev.scopeEpoch !== scopeEpoch) return prev;
        // With no server timestamp on live samples, only join buckets inside the browser's window.
        const windowStart =
          prev.times[prev.times.length - 1] - OVERVIEW_WINDOW * LIVE_BUCKET_SECONDS;
        const unscopedTimes = unscopedSeeded
          ? []
          : seedTimesBefore(axisTimes, prev.times[0], windowStart);
        const firstScopedSample = prev.scopeSampledAt ?? prev.times[0];
        const merged = {
          ...prev,
          scopeSeeded: true,
          unscopedSeeded: true,
          times: unscopedTimes.length ? tailWindow(unscopedTimes.concat(prev.times)) : prev.times,
          series: { ...prev.series },
        };
        for (const key of keys) {
          const scoped = key === 'cpu' || key === 'swap';
          const byTime = new Map(
            (responses.get(key) ?? []).map((p) => [Number(p.t), Number(p.v) || 0]),
          );
          const seedTimes = scoped
            ? seedTimesBefore(
                scope ? byTime.keys() : [...axisTimes, ...byTime.keys()],
                firstScopedSample,
                windowStart,
              )
            : unscopedTimes;
          if (seedTimes.length) {
            merged.series[key] = tailWindow(
              seedTimes.map((t) => byTime.get(t) ?? 0).concat(prev.series[key]),
            );
          }
        }
        return merged;
      });
    };

    seed().catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, [enabled, hasData, scope, scopeEpoch, scopeSeeded, unscopedSeeded]);

  // Each polled status is appended during render; an effect would show the
  // chart one sample behind the numbers beside it.
  const [sampledStatus, setSampledStatus] = useState<Status | null>(null);
  if (hasData && status !== sampledStatus) {
    setSampledStatus(status);
    setTrend((prev) => {
      const sampledAt = Math.floor(Date.now() / 1000);
      const scopeChanged = sampledStatus !== null && sampledStatus.resourceScope !== scope;
      const point = sampleOf(status);
      const next = {
        ...prev,
        series: emptySeries(),
        scopeEpoch: prev.scopeEpoch + Number(scopeChanged),
        scopeSeeded: prev.scopeSeeded && !scopeChanged,
        scopeSampledAt: scopeChanged ? sampledAt : (prev.scopeSampledAt ?? sampledAt),
      };
      next.times = tailWindow(prev.times.concat(sampledAt));
      for (const key of SERIES_KEYS) {
        const scoped = key === 'cpu' || key === 'swap';
        const previous = scoped && scopeChanged ? [] : prev.series[key];
        next.series[key] = status.metricAvailable(key)
          ? tailWindow(previous.concat(point[key]))
          : previous;
      }
      return next;
    });
  }

  const labels = useMemo(() => trend.times.map(TimeFormatter.formatClock), [trend.times]);

  return useMemo(() => ({ series: trend.series, labels }), [trend.series, labels]);
}

interface RangedWindow extends HistoryWindow {
  scope: string;
  bucketSeconds: number;
}

function rangedLabels(times: number[]): string[] {
  if (times.length === 0) return [];
  const first = new Date(times[0] * 1000);
  const last = new Date(times[times.length - 1] * 1000);
  const sameDay = first.toDateString() === last.toDateString();
  const two = (n: number) => String(n).padStart(2, '0');
  return times.map((timestamp) => {
    const d = new Date(timestamp * 1000);
    const clock = `${two(d.getHours())}:${two(d.getMinutes())}`;
    return sameDay ? clock : `${two(d.getMonth() + 1)}/${two(d.getDate())} ${clock}`;
  });
}

function rangedWindow(
  obj: Partial<Record<OverviewSeriesKey, HistoryPoint[]>>,
  scope: string,
  bucketSeconds: number,
): RangedWindow {
  const points = new Map<OverviewSeriesKey, Map<number, number>>();
  for (const key of SERIES_KEYS) {
    const byTime = new Map<number, number>();
    for (const p of Array.isArray(obj[key]) ? obj[key] : []) {
      const t = Number(p.t);
      const v = Number(p.v);
      if (Number.isFinite(t) && Number.isFinite(v)) byTime.set(t, v);
    }
    points.set(key, byTime);
  }
  const times = [...new Set([...points.values()].flatMap((byTime) => [...byTime.keys()]))]
    .sort((a, b) => a - b)
    .slice(-RANGED_POINTS);
  const series = emptySeries();
  for (const key of SERIES_KEYS) {
    const byTime = points.get(key)!;
    // A metric this host cannot report stays empty; a zero line would read as an idle one.
    if (byTime.size === 0) continue;
    series[key] =
      key === 'cpu' || key === 'swap'
        ? times.flatMap((t) => (byTime.has(t) ? [byTime.get(t)!] : []))
        : times.map((t) => byTime.get(t) ?? 0);
  }
  return { series, times, scope, bucketSeconds };
}

function useRangedHistory(status: Status, enabled: boolean, bucketSeconds: number) {
  const [trend, setTrend] = useState<RangedWindow | null>(null);
  const scope = status.resourceScope;

  useEffect(() => {
    if (!enabled) return undefined;
    let cancelled = false;
    let timeout: number | undefined;
    const refresh = async () => {
      const msg = await HttpUtil.get<Partial<Record<OverviewSeriesKey, HistoryPoint[]>>>(
        `/panel/api/server/overviewHistory/${bucketSeconds}`,
        undefined,
        { silent: true },
      ).catch(() => null);
      if (cancelled) return;
      // A failed request keeps the last window on screen.
      if (msg?.success && msg.obj) setTrend(rangedWindow(msg.obj, scope, bucketSeconds));
      timeout = window.setTimeout(refresh, Math.min(60_000, bucketSeconds * 1000));
    };
    void refresh();
    return () => {
      cancelled = true;
      if (timeout !== undefined) window.clearTimeout(timeout);
    };
  }, [enabled, scope, bucketSeconds]);

  // A window fetched for another range or scope is not this one's data.
  const current = trend && trend.scope === scope && trend.bucketSeconds === bucketSeconds;
  const times = current ? trend.times : undefined;
  const series = current ? trend.series : undefined;
  const labels = useMemo(() => rangedLabels(times ?? []), [times]);
  return useMemo(() => ({ series: series ?? emptySeries(), labels }), [series, labels]);
}

/* The default range is the live trend, appended from every status poll. A longer
   range is read from the server's rollups, one point per bucket. */
export function useOverviewHistory(
  status: Status,
  hasData: boolean,
  bucketSeconds: number = LIVE_BUCKET_SECONDS,
): OverviewHistory {
  const live = useLiveTrend(status, hasData, bucketSeconds === LIVE_BUCKET_SECONDS);
  const ranged = useRangedHistory(
    status,
    hasData && bucketSeconds !== LIVE_BUCKET_SECONDS,
    bucketSeconds,
  );
  return bucketSeconds === LIVE_BUCKET_SECONDS ? live : ranged;
}
