import { useEffect, useMemo, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import uPlot from 'uplot';
import 'uplot/dist/uPlot.min.css';
import { useTheme } from '@/hooks/useTheme';

export type BandwidthPeriod = '5m' | '15m' | '30m' | '1h' | '1d' | '1w' | '1mo';
export type BandwidthMode = 'total' | 'down' | 'up';
export type BandwidthPoint = { second: number; email: string; upMbps: number; downMbps: number };

const WINDOWS: Record<BandwidthPeriod, { seconds: number; bucket: number }> = {
  '5m': { seconds: 300, bucket: 5 },
  '15m': { seconds: 900, bucket: 5 },
  '30m': { seconds: 1800, bucket: 5 },
  '1h': { seconds: 3600, bucket: 5 },
  '1d': { seconds: 86400, bucket: 60 },
  '1w': { seconds: 604800, bucket: 300 },
  '1mo': { seconds: 2592000, bucket: 1800 },
};

const COLORS = [
  '#008e79',
  '#e35a4a',
  '#4472c4',
  '#b67918',
  '#9b58a6',
  '#238fba',
  '#bf456d',
  '#697d22',
  '#765dbb',
  '#9c6d43',
];

export function bandwidthColor(index: number): string {
  return COLORS[index % COLORS.length];
}

interface Props {
  emails: string[];
  points: BandwidthPoint[];
  period: BandwidthPeriod;
  mode: BandwidthMode;
  updatedAt: number;
}

export default function BandwidthChart({ emails, points, period, mode, updatedAt }: Props) {
  const { t } = useTranslation();
  const { isDark, isUltra } = useTheme();
  const containerRef = useRef<HTMLDivElement>(null);
  const chartData = useMemo(() => {
    const { seconds, bucket } = WINDOWS[period];
    const end = Math.floor(updatedAt / bucket) * bucket - bucket;
    const start = end - seconds + bucket;
    const times = Array.from({ length: seconds / bucket }, (_, i) => start + i * bucket);
    const byEmail = new Map(emails.map((email) => [email, new Map<number, number>()]));
    let lastSampleSecond = start;
    for (const point of points) {
      const series = byEmail.get(point.email);
      if (!series) continue;
      if (point.second >= start && point.second <= end) {
        lastSampleSecond = Math.max(lastSampleSecond, point.second);
      }
      const value =
        mode === 'up'
          ? point.upMbps
          : mode === 'down'
            ? point.downMbps
            : point.upMbps + point.downMbps;
      series.set(point.second, value);
    }
    const values = emails.map((email) =>
      times.map((second) => byEmail.get(email)?.get(second) ?? 0),
    );
    const max = Math.max(0, ...values.flat());
    const lastSampleIndex = Math.floor((lastSampleSecond - start) / bucket);
    return {
      aligned: [times, ...values] as uPlot.AlignedData,
      max: max > 0 ? max * 1.1 : 0.1,
      lastSampleSecond,
      lastValues: values.map((series) => series[lastSampleIndex] ?? 0),
    };
  }, [emails, points, period, mode, updatedAt]);

  useEffect(() => {
    const element = containerRef.current;
    if (!element || emails.length === 0) return;
    const dateFormat = new Intl.DateTimeFormat(
      undefined,
      period === '1w' || period === '1mo'
        ? { month: 'numeric', day: 'numeric' }
        : { hour: '2-digit', minute: '2-digit' },
    );
    const axisStroke = () =>
      getComputedStyle(element).getPropertyValue('--ant-color-text-secondary').trim() ||
      (isDark ? '#b4b4b4' : '#595959');
    const gridStroke = () =>
      getComputedStyle(element).getPropertyValue('--ant-color-border-secondary').trim() ||
      (isDark ? '#303236' : '#e8e8e8');
    const plot = new uPlot(
      {
        width: element.clientWidth || 600,
        height: 280,
        scales: { x: { time: true }, y: { range: () => [0, chartData.max] } },
        series: [
          {
            label: t('pages.abuse.time'),
            value: (_u, raw, _seriesIdx, idx) =>
              dateFormat.format(new Date((idx == null ? chartData.lastSampleSecond : raw) * 1000)),
          },
          ...emails.map((email, index) => ({
            label: email,
            stroke: bandwidthColor(index),
            width: 2,
            value: (_u: uPlot, raw: number, _seriesIdx: number, idx: number | null) =>
              `${(idx == null ? chartData.lastValues[index] : raw).toFixed(2)} Mbps`,
          })),
        ],
        axes: [
          {
            stroke: axisStroke,
            grid: { stroke: gridStroke },
            ticks: { stroke: axisStroke },
            values: (_u, splits) =>
              splits.map((value) => dateFormat.format(new Date(value * 1000))),
          },
          {
            stroke: axisStroke,
            grid: { stroke: gridStroke },
            ticks: { stroke: axisStroke },
            values: (_u, splits) =>
              splits.map((value) => `${value < 1 ? value.toFixed(2) : value.toFixed(1)} Mbps`),
            size: 78,
          },
        ],
        cursor: { show: true, x: true, y: true },
        legend: { show: true },
      },
      chartData.aligned,
      element,
    );
    const observer = new ResizeObserver(() => {
      if (element.clientWidth > 0) plot.setSize({ width: element.clientWidth, height: 280 });
    });
    observer.observe(element);
    return () => {
      observer.disconnect();
      plot.destroy();
    };
  }, [chartData, emails, isDark, isUltra, period, t]);

  return <div ref={containerRef} className="abuse-bandwidth-chart" />;
}
