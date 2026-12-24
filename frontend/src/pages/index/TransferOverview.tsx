import { ClusterOutlined, DownOutlined, GlobalOutlined } from '@ant-design/icons';
import { Button, Card, Tooltip } from 'antd';
import { useId, useState } from 'react';
import { Link } from 'react-router';
import { useTranslation } from 'react-i18next';

import type { OutboundTrafficCheck } from '@/api/outboundTrafficChecks';
import type { NodeRecord } from '@/schemas/node';

interface TransferOverviewProps {
  nodes?: NodeRecord[];
  outbounds?: OutboundTrafficCheck[];
}

const priority = { failed: 0, offline: 1, pending: 2, unknown: 3 };

interface TransferResult {
  id: string;
  name: string;
  monitored: boolean;
  state: keyof typeof priority | 'healthy';
}

function checkState(status?: string): TransferResult['state'] {
  return status === 'healthy' || status === 'failed' || status === 'pending' ? status : 'unknown';
}

function TransferIssues({ results }: { results: TransferResult[] }) {
  const { t, i18n } = useTranslation();
  const [expanded, setExpanded] = useState(false);
  const id = useId();
  const issues = results
    .filter(
      (row): row is TransferResult & { state: keyof typeof priority } =>
        row.state !== 'healthy' && (row.monitored || row.state === 'offline'),
    )
    .sort((a, b) => priority[a.state] - priority[b.state]);
  if (!issues.length) return null;
  const labels = {
    failed: t('pages.nodes.trafficMonitor.failed'),
    offline: t('pages.nodes.statusValues.offline'),
    pending: t('pages.nodes.trafficMonitor.pending'),
    unknown: t('pages.nodes.statusValues.unknown'),
  };
  const remaining = issues.slice(2);
  return (
    <div className="ov-transfer-issues">
      <ul id={id}>
        {(expanded ? issues : issues.slice(0, 2)).map(({ id: rowId, name, state }) => (
          <li key={rowId}>
            <bdi>{name}</bdi> <span data-state={state}>{labels[state]}</span>
          </li>
        ))}
      </ul>
      {remaining.length > 0 && (
        <Tooltip
          trigger={['hover', 'focus']}
          title={
            expanded
              ? null
              : remaining.slice(0, 5).map(({ id: rowId, name, state }) => (
                  <div key={rowId}>
                    <bdi>{name}</bdi> · {labels[state]}
                  </div>
                ))
          }
        >
          <Button
            type="link"
            size="small"
            aria-controls={id}
            aria-expanded={expanded}
            onClick={() => setExpanded((open) => !open)}
          >
            {expanded
              ? t('close')
              : `+${remaining.length.toLocaleString(i18n.language)} ${t('more')}`}
            <DownOutlined aria-hidden rotate={expanded ? 180 : 0} />
          </Button>
        </Tooltip>
      )}
    </div>
  );
}

interface TransferCardProps {
  kind: 'nodes' | 'outbounds';
  total: number;
  online?: number;
  results: TransferResult[];
}

function TransferCard({ kind, total, online, results }: TransferCardProps) {
  const { t, i18n } = useTranslation();
  const format = new Intl.NumberFormat(i18n.language).format;
  const ratio = (n: number, d: number) => (d ? `${format(n)} / ${format(d)}` : '—');
  const checks = results.filter((row) => row.monitored);
  const passed = checks.filter((row) => row.state === 'healthy').length;
  const failed = checks.filter((row) => row.state === 'failed').length;
  const monitored = checks.length;
  const digits = format(passed).length + format(monitored).length;
  const title = kind === 'nodes' ? t('menu.nodes') : t('menu.outbounds');
  const parts = [
    {
      label: t('pages.nodes.trafficMonitor.healthy'),
      count: passed,
      start: 0,
      color: 'var(--ant-color-success)',
    },
    {
      label: t('pages.nodes.trafficMonitor.failed'),
      count: failed,
      start: passed,
      color: 'var(--ant-color-error)',
    },
    {
      label: t('pages.index.transferOther'),
      count: monitored - passed - failed,
      start: passed + failed,
      color: 'var(--ant-color-text-quaternary)',
    },
  ];

  return (
    <Card role="region" aria-label={title} styles={{ body: { padding: 'var(--ov-pad)' } }}>
      <div className="ov-transfer-head">
        <Link className="ov-transfer-title" to={kind === 'nodes' ? '/nodes' : '/outbound'}>
          {kind === 'nodes' ? <ClusterOutlined aria-hidden /> : <GlobalOutlined aria-hidden />}
          {title}
        </Link>
        <span className="ov-legend-label">
          {kind === 'nodes' ? t('pages.index.transferOnline') : t('pages.index.transferCoverage')}{' '}
          <bdi dir="ltr" className="ov-legend-num">
            {ratio(online ?? monitored, total)}
          </bdi>
        </span>
      </div>
      {monitored === 0 ? (
        <div className="ov-sub">{t('pages.nodes.trafficMonitor.off')}</div>
      ) : (
        <div className="ov-transfer-body">
          <div
            className="ov-transfer-ring"
            role="img"
            aria-label={`${parts[0].label} ${ratio(passed, monitored)}`}
          >
            <svg viewBox="0 0 100 100" aria-hidden>
              {parts.map(({ label, count, start, color }) => {
                if (!count) return null;
                const length = (100 * count) / monitored;
                const gap = count === monitored ? 0 : Math.min(1.2, length / 4);
                return (
                  <circle
                    key={label}
                    cx="50"
                    cy="50"
                    r="44"
                    pathLength="100"
                    transform="rotate(-90 50 50)"
                    fill="none"
                    stroke={color}
                    strokeWidth="10"
                    strokeDasharray={`${length - gap} 100`}
                    strokeDashoffset={-(100 * start) / monitored - gap / 2}
                  />
                );
              })}
            </svg>
            <bdi
              dir="ltr"
              className="ov-transfer-fraction"
              style={{ fontSize: `min(27cqi, ${100 / digits}cqi)` }}
            >
              {format(passed)} <span>/ {format(monitored)}</span>
            </bdi>
          </div>
          <div className="ov-transfer-legend">
            <div className="ov-kicker">{t('pages.nodes.trafficMonitor.title')}</div>
            {parts.map(({ label, count, color }) => (
              <div className="ov-transfer-line" key={label}>
                <span aria-hidden className="ov-state-dot" style={{ background: color }} />
                {label} <bdi className="ov-legend-num">{format(count)}</bdi>
              </div>
            ))}
          </div>
        </div>
      )}
      <TransferIssues results={results} />
    </Card>
  );
}

export default function TransferOverview({ nodes = [], outbounds = [] }: TransferOverviewProps) {
  if (!nodes.length && !outbounds.length) return null;
  const enabled = nodes.filter((node) => node.enable);
  const nodeResults = enabled.map((node): TransferResult => {
    const current =
      node.status === 'online' &&
      node.trafficProbeTag &&
      node.trafficProbeTag === node.trafficCheck?.tag
        ? node.trafficCheck.status
        : undefined;
    return {
      id: node.transitive ? `child-${node.guid}` : String(node.id),
      name: node.name?.trim() || `#${node.id}`,
      monitored: !node.transitive && (node.trafficCheckInterval ?? 0) > 0,
      state: node.status === 'offline' ? 'offline' : checkState(current),
    };
  });
  const outboundResults = outbounds.map(
    ({ tag, trafficCheck, trafficCheckInterval }): TransferResult => ({
      id: tag,
      name: tag,
      monitored: trafficCheckInterval > 0,
      state: checkState(trafficCheck?.tag === tag ? trafficCheck.status : undefined),
    }),
  );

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
