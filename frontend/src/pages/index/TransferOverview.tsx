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
          <li key={rowId} data-state={state}>
            <bdi>{name}</bdi> <span>({labels[state]})</span>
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
  const checks = results.filter((row) => row.monitored);
  const passed = checks.filter((row) => row.state === 'healthy').length;
  const failed = checks.filter((row) => row.state === 'failed').length;
  const monitored = checks.length;
  const isNode = kind === 'nodes';
  const title = isNode ? t('menu.nodes') : t('menu.outbounds');
  const offline = results.filter((row) => row.state === 'offline').length;
  const disabled = total - results.length;
  const other = checks.filter((row) => row.state === 'pending' || row.state === 'unknown').length;

  return (
    <Card role="region" aria-label={title} styles={{ body: { padding: 0 } }}>
      <div className="ov-transfer-summary">
        <Link
          className="ov-kicker ov-kicker-icon ov-transfer-title"
          to={isNode ? '/nodes' : '/outbound'}
        >
          {isNode ? <ClusterOutlined aria-hidden /> : <GlobalOutlined aria-hidden />}
          {title}
        </Link>
        <div className="ov-transfer-line">
          <span>
            {t('pages.hosts.summary.total')} <bdi>{format(total)}</bdi>
          </span>
          {isNode ? (
            <>
              <span>
                {t('pages.nodes.onlineNodes')} <bdi data-state="healthy">{format(online ?? 0)}</bdi>
              </span>
              <span>
                {t('pages.nodes.offlineNodes')} <bdi data-state="offline">{format(offline)}</bdi>
              </span>
              {disabled > 0 && (
                <span>
                  {t('disabled')} <bdi>{format(disabled)}</bdi>
                </span>
              )}
            </>
          ) : (
            <span>
              {t('pages.index.transferMonitored')} <bdi>{format(monitored)}</bdi>
            </span>
          )}
        </div>
        <div className="ov-transfer-line">
          {monitored === 0 ? (
            <span>{t('pages.nodes.trafficMonitor.off')}</span>
          ) : (
            <>
              {isNode ? (
                <span>
                  {t('pages.nodes.trafficMonitor.title')}{' '}
                  <bdi dir="ltr" data-state={passed === monitored ? 'healthy' : undefined}>
                    {format(passed)} / {format(monitored)}
                  </bdi>
                </span>
              ) : (
                <span>
                  {t('pages.nodes.trafficMonitor.healthy')}{' '}
                  <bdi data-state="healthy">{format(passed)}</bdi>
                </span>
              )}
              {(!isNode || failed > 0) && (
                <span>
                  {t('pages.nodes.trafficMonitor.failed')}{' '}
                  <bdi data-state="failed">{format(failed)}</bdi>
                </span>
              )}
              {other > 0 && (
                <span>
                  {t('pages.index.transferOther')} <bdi data-state="pending">{format(other)}</bdi>
                </span>
              )}
            </>
          )}
        </div>
        <TransferIssues results={results} />
      </div>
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
          total={nodes.length}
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
