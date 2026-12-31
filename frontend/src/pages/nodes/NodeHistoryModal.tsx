import { useCallback, useEffect, useMemo, useState } from 'react';
import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Modal, Select, Tabs } from 'antd';
import { DashboardOutlined, DatabaseOutlined, GlobalOutlined } from '@ant-design/icons';

import { Sparkline } from '@/components/viz';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { useSpeedUnit } from '@/hooks/useSpeedUnit';
import {
  EMPTY_HISTORY_CHART,
  formatFullTimestamp,
  historyTooltipFormatter,
  historyValueFormatter,
  loadHistoryChart,
} from '@/lib/history-chart';
import type { HistoryChart } from '@/lib/history-chart';
import '../index/SystemHistoryModal.css';

interface NodeHistoryModalProps {
  node?: { id: number; name?: string };
  summary?: ReactNode;
  onClose: () => void;
}

interface MetricDef {
  key: string;
  key2?: string;
  tab: string;
  title: string;
  icon: ReactNode;
  valueMax: number | null;
  unit: string;
  stroke: string;
  stroke2?: string;
  name1?: string;
  name2?: string;
}

// The node heartbeat stores exactly these series (service.NodeMetricKeys).
const METRICS: MetricDef[] = [
  {
    key: 'cpu',
    tab: 'pages.index.cpu',
    title: 'pages.index.historyTitleCpu',
    icon: <DashboardOutlined aria-hidden />,
    valueMax: 100,
    unit: '%',
    stroke: '#008771',
  },
  {
    key: 'mem',
    tab: 'pages.index.memory',
    title: 'pages.index.historyTitleMem',
    icon: <DatabaseOutlined aria-hidden />,
    valueMax: 100,
    unit: '%',
    stroke: '#7c4dff',
  },
  {
    key: 'netUp',
    key2: 'netDown',
    tab: 'pages.index.historyTabBandwidth',
    title: 'pages.index.historyTitleNetwork',
    icon: <GlobalOutlined aria-hidden />,
    valueMax: null,
    unit: 'B/s',
    stroke: '#1890ff',
    stroke2: '#13c2c2',
    name1: 'pages.index.upload',
    name2: 'pages.index.download',
  },
];

// Heartbeats arrive every 5s, so the dashboard's 2-second bucket would chart gaps.
const BUCKETS = [
  { value: 30, label: '30m' },
  { value: 60, label: '1h' },
  { value: 180, label: '3h' },
  { value: 360, label: '6h' },
  { value: 720, label: '12h' },
  { value: 1440, label: '24h' },
  { value: 2880, label: '2d' },
  { value: 10080, label: '7d' },
];

export default function NodeHistoryModal({ node, summary, onClose }: NodeHistoryModalProps) {
  const { t } = useTranslation();
  const { isMobile } = useMediaQuery();
  const [activeKey, setActiveKey] = useState('cpu');
  const [bucket, setBucket] = useState(30);
  const [{ points, points2, labels, timestamps }, setChart] =
    useState<HistoryChart>(EMPTY_HISTORY_CHART);
  const nodeId = node?.id;

  const [shownId, setShownId] = useState(nodeId);
  if (nodeId !== shownId) {
    setShownId(nodeId);
    setActiveKey('cpu');
    setChart(EMPTY_HISTORY_CHART);
  }

  const metric = useMemo(() => METRICS.find((m) => m.key === activeKey) ?? METRICS[0], [activeKey]);
  const speedUnit = useSpeedUnit();
  const yFormatter = useMemo(
    () => historyValueFormatter(metric.unit, metric.key, speedUnit),
    [metric, speedUnit],
  );
  const timestampByLabel = useMemo(() => {
    const byLabel = new Map<string, number>();
    for (let i = 0; i < labels.length; i++) byLabel.set(labels[i], timestamps[i]);
    return byLabel;
  }, [labels, timestamps]);
  const tooltipLabelFormatter = useCallback(
    (label: string) => {
      const ts = timestampByLabel.get(label);
      return ts ? formatFullTimestamp(ts) : label;
    },
    [timestampByLabel],
  );

  useEffect(() => {
    if (nodeId === undefined) return undefined;
    let cancelled = false;
    const load = async () => {
      const next = await loadHistoryChart(
        (key) => `/panel/api/nodes/history/${nodeId}/${key}/${bucket}`,
        metric,
        bucket,
      );
      if (!cancelled) setChart(next);
    };
    void load();
    const timer = window.setInterval(load, bucket <= 30 ? 5000 : 15000);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [nodeId, metric, bucket]);

  return (
    <Modal
      open={node !== undefined}
      footer={null}
      width={isMobile ? '95vw' : 900}
      onCancel={onClose}
      destroyOnHidden
      title={
        <div className="metric-modal-title">
          <span>{node?.name}</span>
          <Select
            aria-label={t('pages.index.timeRange')}
            value={bucket}
            size="small"
            className="bucket-select"
            onChange={setBucket}
            options={BUCKETS}
          />
        </div>
      }
    >
      {summary}
      <Tabs
        activeKey={metric.key}
        onChange={(key) => {
          setActiveKey(key);
          setChart(EMPTY_HISTORY_CHART);
        }}
        size="small"
        className="history-tabs"
        items={METRICS.map((m) => ({
          key: m.key,
          label: isMobile ? (
            <span title={t(m.tab)} aria-label={t(m.tab)}>
              {m.icon}
            </span>
          ) : (
            t(m.tab)
          ),
        }))}
      />
      <div className="cpu-chart-wrap">
        <div className="history-chart-title">{t(metric.title)}</div>
        <Sparkline
          data={points}
          data2={metric.key2 ? points2 : undefined}
          stroke2={metric.stroke2}
          name1={metric.name1 && t(metric.name1)}
          name2={metric.name2 && t(metric.name2)}
          labels={labels}
          height={260}
          stroke={metric.stroke}
          strokeWidth={2.2}
          showGrid
          showAxes
          tickCountX={5}
          maxPoints={points.length || 1}
          fillOpacity={0.18}
          markerRadius={3.2}
          showTooltip
          valueMin={0}
          valueMax={metric.valueMax}
          yFormatter={yFormatter}
          tooltipFormatter={historyTooltipFormatter(metric.key, speedUnit)}
          tooltipLabelFormatter={tooltipLabelFormatter}
          extrema={{ show: !metric.key2, formatter: yFormatter }}
        />
      </div>
    </Modal>
  );
}
