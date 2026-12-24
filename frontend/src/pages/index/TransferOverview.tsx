import { Card } from 'antd';
import { useTranslation } from 'react-i18next';

import type { OutboundTrafficCheck } from '@/api/outboundTrafficChecks';
import type { NodeRecord } from '@/schemas/node';

interface TransferOverviewProps {
  nodes?: NodeRecord[];
  outbounds?: OutboundTrafficCheck[];
}

interface TransferCardProps {
  kind: 'nodes' | 'outbounds';
  total: number;
  online?: number;
  results: (string | undefined)[];
}

function TransferCard({ kind, total, online, results }: TransferCardProps) {
  const { t, i18n } = useTranslation();
  const format = new Intl.NumberFormat(i18n.language).format;
  const ratio = (n: number, d: number) => (d ? `${format(n)} / ${format(d)}` : '—');
  const passed = results.filter((status) => status === 'healthy').length;
  const failed = results.filter((status) => status === 'failed').length;
  const monitored = results.length;
  const title = kind === 'nodes' ? t('menu.nodes') : t('menu.outbounds');
  const parts = [
    {
      label: t('pages.nodes.trafficMonitor.healthy'),
      count: passed,
      color: 'var(--ant-color-success)',
      value: ratio(passed, monitored),
    },
    {
      label: t('pages.nodes.trafficMonitor.failed'),
      count: failed,
      color: 'var(--ant-color-error)',
    },
    {
      label: t('pages.index.transferOther'),
      count: monitored - passed - failed,
      color: 'var(--ant-color-text-tertiary)',
    },
  ];

  return (
    <Card role="region" aria-label={title} styles={{ body: { padding: 'var(--ov-pad)' } }}>
      <div className="ov-transfer-row ov-transfer-head">
        <div className="ov-kicker">
          {title} · {t('pages.nodes.trafficMonitor.title')}
        </div>
        <span className="ov-legend-label">
          {kind === 'nodes' ? t('pages.index.transferOnline') : t('pages.index.transferCoverage')}{' '}
          <bdi dir="ltr" className="ov-legend-num">
            {ratio(online ?? monitored, total)}
          </bdi>
        </span>
      </div>
      <div className="ov-transfer-bar" aria-hidden>
        {parts.map(
          ({ label, count, color }) =>
            count > 0 && <span key={label} style={{ flex: count, background: color }} />,
        )}
      </div>
      <div className="ov-transfer-row">
        {monitored === 0 ? (
          <span className="ov-legend-label">{t('pages.nodes.trafficMonitor.off')}</span>
        ) : (
          parts.map(({ label, count, color, value }) => (
            <span className="ov-legend-label" key={label}>
              <span aria-hidden className="ov-state-dot" style={{ background: color }} />
              {label}{' '}
              <bdi dir="ltr" className="ov-legend-num">
                {value ?? format(count)}
              </bdi>
            </span>
          ))
        )}
      </div>
    </Card>
  );
}

export default function TransferOverview({ nodes = [], outbounds = [] }: TransferOverviewProps) {
  if (!nodes.length && !outbounds.length) return null;
  const enabled = nodes.filter((node) => node.enable);
  const nodeResults = enabled
    .filter((node) => !node.transitive && (node.trafficCheckInterval ?? 0) > 0)
    .map((node) =>
      node.status === 'online' &&
      node.trafficProbeTag &&
      node.trafficProbeTag === node.trafficCheck?.tag
        ? node.trafficCheck.status
        : undefined,
    );
  const outboundResults = outbounds
    .filter((outbound) => outbound.trafficCheckInterval > 0)
    .map(({ tag, trafficCheck }) => (trafficCheck?.tag === tag ? trafficCheck.status : undefined));

  return (
    <div className="ov-transfers">
      {nodes.length > 0 && (
        <TransferCard
          kind="nodes"
          total={enabled.length}
          online={enabled.filter((node) => node.status === 'online').length}
          results={nodeResults}
        />
      )}
      {outbounds.length > 0 && (
        <TransferCard kind="outbounds" total={outbounds.length} results={outboundResults} />
      )}
    </div>
  );
}
