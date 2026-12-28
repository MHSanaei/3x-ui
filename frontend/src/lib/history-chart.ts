import i18next from 'i18next';

import type { SpeedUnit } from '@/hooks/useSpeedUnit';
import { HttpUtil, SizeFormatter } from '@/utils';

function isBitRate(activeKey: string, speedUnit: SpeedUnit) {
  return speedUnit === 'bits' && activeKey === 'netUp';
}

export function historyTooltipFormatter(activeKey: string, speedUnit: SpeedUnit) {
  return isBitRate(activeKey, speedUnit) ? SizeFormatter.bitSpeedFormat : null;
}

export function historyValueFormatter(
  unit: string,
  activeKey: string,
  speedUnit: SpeedUnit = 'bytes',
): (v: number) => string {
  if (unit === 'B/s') {
    // The preference covers network rates only; three significant digits fit the chart's axis gutter.
    if (isBitRate(activeKey, speedUnit)) {
      return (v) =>
        SizeFormatter.bitSpeedFormat(v).replace(/^[\d.]+/, (n) =>
          String(Number(Number(n).toPrecision(3))),
        );
    }
    return (v) => SizeFormatter.speedFormat(Math.max(0, Number(v) || 0)).replace(/\.\d+/, '');
  }
  if (unit === 'pkt/s') {
    return (v) => `${Math.round(Math.max(0, Number(v) || 0)).toLocaleString(i18next.language)}/s`;
  }
  if (unit === '%') {
    return (v) => `${Number(v).toFixed(1)}%`;
  }
  return (v) => {
    const n = Number(v) || 0;
    if (activeKey === 'online' || activeKey === 'tcpCount' || activeKey === 'udpCount') {
      return Math.round(n).toLocaleString(i18next.language);
    }
    return n.toFixed(2);
  };
}

export function formatFullTimestamp(unixSec: number): string {
  const d = new Date(unixSec * 1000);
  const today = new Date();
  const sameDay =
    d.getFullYear() === today.getFullYear() &&
    d.getMonth() === today.getMonth() &&
    d.getDate() === today.getDate();
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  const ss = String(d.getSeconds()).padStart(2, '0');
  const time = `${hh}:${mm}:${ss}`;
  if (sameDay) return time;
  const MM = String(d.getMonth() + 1).padStart(2, '0');
  const DD = String(d.getDate()).padStart(2, '0');
  return `${MM}-${DD} ${time}`;
}

export interface HistoryChart {
  points: number[];
  points2: number[];
  points3: number[];
  labels: string[];
  timestamps: number[];
}

export const EMPTY_HISTORY_CHART: HistoryChart = {
  points: [],
  points2: [],
  points3: [],
  labels: [],
  timestamps: [],
};

export interface HistorySeriesKeys {
  key: string;
  key2?: string;
  key3?: string;
}

export async function loadHistoryChart(
  urlFor: (key: string) => string,
  metric: HistorySeriesKeys,
  bucket: number,
): Promise<HistoryChart> {
  try {
    const msg = await HttpUtil.get(urlFor(metric.key));
    if (!msg?.success || !Array.isArray(msg.obj)) return EMPTY_HISTORY_CHART;
    const points: number[] = [];
    const labels: string[] = [];
    const timestamps: number[] = [];
    for (const p of msg.obj) {
      const d = new Date(p.t * 1000);
      const MM = String(d.getMonth() + 1).padStart(2, '0');
      const DD = String(d.getDate()).padStart(2, '0');
      const hh = String(d.getHours()).padStart(2, '0');
      const mm = String(d.getMinutes()).padStart(2, '0');
      const ss = String(d.getSeconds()).padStart(2, '0');
      labels.push(
        bucket >= 2880
          ? `${MM}-${DD} ${hh}:${mm}`
          : bucket >= 60
            ? `${hh}:${mm}`
            : `${hh}:${mm}:${ss}`,
      );
      points.push(Number(p.v) || 0);
      timestamps.push(Number(p.t) || 0);
    }
    const fetchAligned = async (key?: string): Promise<number[]> => {
      if (!key) return [];
      const m = await HttpUtil.get(urlFor(key));
      if (!m?.success || !Array.isArray(m.obj)) return [];
      const byTs = new Map<number, number>();
      for (const p of m.obj) byTs.set(Number(p.t) || 0, Number(p.v) || 0);
      return timestamps.map((ts) => byTs.get(ts) ?? 0);
    };
    return {
      labels,
      points,
      timestamps,
      points2: await fetchAligned(metric.key2),
      points3: await fetchAligned(metric.key3),
    };
  } catch (e) {
    console.error('Failed to fetch history bucket', e);
    return EMPTY_HISTORY_CHART;
  }
}
