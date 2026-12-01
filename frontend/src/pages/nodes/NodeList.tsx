import { useMemo, useState, type CSSProperties, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Badge,
  Button,
  Dropdown,
  Input,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Tooltip,
  Typography,
  theme,
} from 'antd';
import type { BadgeProps } from 'antd';
import type { ColumnType } from 'antd/es/table';
import {
  ApartmentOutlined,
  CloudDownloadOutlined,
  DeleteOutlined,
  EditOutlined,
  ExclamationCircleOutlined,
  EyeInvisibleOutlined,
  EyeOutlined,
  ExportOutlined,
  SearchOutlined,
  MoreOutlined,
  PlusOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  TeamOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';

import NodeHistoryPanel from './NodeHistoryPanel';
import { NetworkSpeedValues } from './NodeNetworkSpeed';
import {
  aggregateTelemetry,
  freshTelemetry,
  reportingSample,
  useTelemetryClock,
} from './fleetTelemetry';
import type { NodeTelemetry, NodeFleetCounts, NodeMasterView } from '@/generated/types';
import { SizeFormatter } from '@/utils';
import { withBasePath } from '@/api/http-init';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { isPanelUpdateAvailable } from '@/lib/panel-version';
import './NodeList.css';

interface NodeListProps {
  nodes: NodeRecord[];
  master?: NodeMasterView;
  fleet?: NodeFleetCounts;
  nodesUpdatedAt?: number;
  loading?: boolean;
  isMobile?: boolean;
  latestVersion?: string;
  selectedIds: number[];
  onSelectionChange: (ids: number[]) => void;
  onAdd: () => void;
  onMtls: () => void;
  onEdit: (node: NodeRecord) => void;
  onDelete: (node: NodeRecord) => void;
  onProbe: (node: NodeRecord) => void;
  onToggleEnable: (node: NodeRecord, next: boolean) => void;
  onUpdateNode: (node: NodeRecord) => void;
  onUpdateSelected: () => void;
  onRestart: (node: NodeRecord, target: 'xray' | 'panel') => void;
  restartingIds?: ReadonlySet<number>;
}

const noRestarts: ReadonlySet<number> = new Set();

function isUpdateEligible(n: NodeRecord): boolean {
  return !!n.enable && n.status === 'online';
}

// A node also serves clients on inbounds this panel does not sync; when it reports
// more online than the synced count, both show as "synced / total".
function onlineCounts(
  n: Pick<NodeRecord, 'onlineCount' | 'onlineTotalCount'>,
): { label: string; synced: number; total: number } | null {
  const synced = n.onlineCount || 0;
  const total = Math.max(n.onlineTotalCount || 0, synced);
  if (!total) return null;
  return { label: total > synced ? `${synced} / ${total}` : String(synced), synced, total };
}

function badgeStatus(status?: string): BadgeProps['status'] {
  switch (status) {
    case 'online':
      return 'success';
    case 'offline':
      return 'error';
    default:
      return 'default';
  }
}

interface HealthProps {
  status?: string;
  xrayState?: string;
  xrayError?: string;
}

// Purple: the node's panel API is reachable (status=online) but its Xray core
// has failed or been stopped. Distinct from a normal offline/unknown node.
const XRAY_ERROR_COLOR = '#722ED1';

// True when the panel is online but Xray itself reports error/stop.
function hasXrayProblem(status?: string, xrayState?: string): boolean {
  if (status !== 'online') return false;
  const xs = (xrayState || '').toLowerCase().trim();
  return xs === 'error' || xs === 'stop';
}

// Tooltip text + icon color for the status cell. A real probe error (lastError)
// is a warning and takes precedence; otherwise an Xray-core problem shows purple.
function statusIssue(record: Pick<NodeRecord, 'status' | 'xrayState' | 'xrayError' | 'lastError'>) {
  const tip =
    record.lastError ||
    (hasXrayProblem(record.status, record.xrayState) ? record.xrayError : '') ||
    '';
  const iconColor =
    !record.lastError && hasXrayProblem(record.status, record.xrayState)
      ? XRAY_ERROR_COLOR
      : 'var(--ant-color-warning)';
  return { tip, iconColor };
}

function StatusDot({ status, xrayState }: HealthProps) {
  if (status === 'online') {
    return hasXrayProblem(status, xrayState) ? (
      <span className="xray-error-dot" />
    ) : (
      <span className="online-dot" />
    );
  }
  return <Badge status={badgeStatus(status)} />;
}

function StatusLabel({ status, xrayState }: HealthProps) {
  const { t } = useTranslation();
  if (status === 'online') {
    const xs = (xrayState || '').toLowerCase().trim();
    if (xs === 'error' || xs === 'stop') {
      const detail =
        xs === 'error'
          ? t('pages.nodes.statusValues.xrayError')
          : t('pages.nodes.statusValues.xrayStopped');
      return (
        <span>
          {t('pages.nodes.statusValues.online')} ({detail})
        </span>
      );
    }
    return <span>{t('pages.nodes.statusValues.online')}</span>;
  }
  // A sub-node's status is free text from its parent node: show it as unknown, not as a key.
  return (
    <span>
      {t(`pages.nodes.statusValues.${status || 'unknown'}`, {
        defaultValue: t('pages.nodes.statusValues.unknown'),
      })}
    </span>
  );
}

function formatPct(p?: number | null, available = true): string {
  if (!available) return '—';
  if (typeof p !== 'number' || Number.isNaN(p)) return '-';
  return `${p.toFixed(1)}%`;
}

function formatUptime(secs?: number | null, available = true): string {
  if (!available) return '—';
  if (!secs) return '-';
  const days = Math.floor(secs / 86400);
  const hours = Math.floor((secs % 86400) / 3600);
  if (days > 0) return `${days}d ${hours}h`;
  const mins = Math.floor((secs % 3600) / 60);
  if (hours > 0) return `${hours}h ${mins}m`;
  return `${mins}m`;
}

// Stable per language: the columns memo depends on it, and a fresh function each
// render rebuilt every column, re-rendering all rows on each heartbeat push.
function useRelativeTime() {
  const { t } = useTranslation();
  return useMemo(
    () => (unixSeconds?: number) => {
      if (!unixSeconds) return t('pages.nodes.never');
      const diffSec = Math.max(0, Math.floor(Date.now() / 1000 - unixSeconds));
      if (diffSec < 5) return t('pages.nodes.justNow');
      if (diffSec < 60) return `${diffSec}s`;
      if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m`;
      if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h`;
      return `${Math.floor(diffSec / 86400)}d`;
    },
    [t],
  );
}

function OnlineTag({ node }: { node: Pick<NodeRecord, 'onlineCount' | 'onlineTotalCount'> }) {
  const { t } = useTranslation();
  const counts = onlineCounts(node);
  if (!counts) return null;
  const title =
    counts.total > counts.synced
      ? t('pages.nodes.onlineOnNode', { synced: counts.synced, total: counts.total })
      : t('online');
  return (
    <Tooltip title={title}>
      <Tag color="blue" style={{ color: 'var(--ant-color-text)' }}>
        {counts.label}
      </Tag>
    </Tooltip>
  );
}

type FleetRow =
  | { kind: 'remote'; key: string | number; node: NodeRecord; telemetry?: NodeTelemetry }
  | { kind: 'master'; key: 'master'; host: NodeMasterView; telemetry?: NodeTelemetry }
  | {
      kind: 'fleet';
      key: 'fleet';
      counts: NodeFleetCounts;
      telemetry: NodeTelemetry;
      reporting: number;
      registered: number;
      cpuHosts: number;
      memoryHosts: number;
      panelVersions: string[];
      xrayVersions: string[];
    };

function HealthStatus({
  node,
  relativeTime,
}: {
  node: HealthProps &
    Partial<Pick<NodeRecord, 'id' | 'enable' | 'lastError' | 'lastHeartbeat' | 'latencyMs'>>;
  relativeTime: (ts?: number) => string;
}) {
  const { t } = useTranslation();
  const status = node.enable === false ? 'disabled' : node.status;
  const { tip, iconColor } = statusIssue(node);
  return (
    <Tooltip
      trigger={['hover', 'focus', 'click']}
      title={
        <div className="node-status-tooltip">
          {node.id !== undefined && (
            <>
              <div>
                {t('pages.nodes.lastHeartbeat')} · {relativeTime(node.lastHeartbeat)}
              </div>
              <div>
                {t('pages.nodes.latency')} · {node.latencyMs ? node.latencyMs + ' ms' : '—'}
              </div>
            </>
          )}
          {node.xrayState && (
            <div>
              {t('pages.nodes.xrayVersion')} · {node.xrayState}
            </div>
          )}
          {tip && <div>{tip}</div>}
        </div>
      }
    >
      <button type="button" className="node-status-button">
        <StatusDot status={status} xrayState={node.xrayState} />
        {status === 'disabled' ? (
          t('disabled')
        ) : (
          <StatusLabel status={status} xrayState={node.xrayState} />
        )}
        {tip && <ExclamationCircleOutlined style={{ color: iconColor }} aria-label={tip} />}
      </button>
    </Tooltip>
  );
}

function Hardware({ sample, fleet }: { sample?: NodeTelemetry; fleet: boolean }) {
  const { t } = useTranslation();
  const total = sample?.memTotalBytes;
  const used = sample?.memUsedBytes;
  const hasMemory = used != null && total != null && total > 0 && used <= total;
  return (
    <div className="node-cell-stack node-hardware">
      <div className="node-cpu">
        {fleet ? t('pages.nodes.fleet.cpuAverage') : t('pages.nodes.cpu')}{' '}
        <bdi>{formatPct(sample?.cpuPct, sample?.cpuPct != null)}</bdi>
        {sample?.logicalCores != null && (
          <> · {t('pages.nodes.fleet.logicalCores', { cores: sample.logicalCores })}</>
        )}
      </div>
      <div className="node-ram">
        RAM{' '}
        {hasMemory ? (
          <bdi>
            {SizeFormatter.sizeFormat(used)} / {SizeFormatter.sizeFormat(total)} ·{' '}
            {formatPct((100 * used) / total)}
          </bdi>
        ) : (
          '—'
        )}
      </div>
      {hasMemory && (
        <span className="node-muted">
          {sample?.memAvailableBytes != null
            ? t('pages.nodes.fleet.availableMemory', {
                size: SizeFormatter.sizeFormat(sample?.memAvailableBytes),
              })
            : t('pages.nodes.fleet.remainingMemory', {
                size: SizeFormatter.sizeFormat(total - used),
              })}
        </span>
      )}
    </div>
  );
}

function Connections({ sample, fleet }: { sample?: NodeTelemetry; fleet: boolean }) {
  const { t, i18n } = useTranslation();
  const count = new Intl.NumberFormat(i18n.language);
  return (
    <div className="node-cell-stack">
      <span>
        TCP <bdi>{sample?.tcpCount == null ? '—' : count.format(sample.tcpCount)}</bdi>
      </span>
      <span>
        UDP <bdi>{sample?.udpCount == null ? '—' : count.format(sample.udpCount)}</bdi>
      </span>
      <span title={t('pages.nodes.fleet.loadWindow')}>
        {fleet ? t('pages.nodes.fleet.loadSum') : t('pages.nodes.fleet.load')}{' '}
        <bdi>
          {[sample?.load1, sample?.load5, sample?.load15]
            .map((v) => v?.toFixed(2) ?? '—')
            .join(' / ')}
        </bdi>
      </span>
    </div>
  );
}

function ClientCounts({
  counts,
}: {
  counts: Pick<
    NodeRecord,
    | 'clientCount'
    | 'activeCount'
    | 'disabledCount'
    | 'depletedCount'
    | 'onlineCount'
    | 'onlineTotalCount'
  >;
}) {
  const { t } = useTranslation();
  return (
    <div className="node-client-counts">
      <span>
        <TeamOutlined aria-hidden /> {counts.clientCount ?? 0}
      </span>
      <Space size={2} wrap>
        {!!counts.activeCount && (
          <Tooltip title={t('subscription.active')}>
            <Tag color="green" style={{ color: 'var(--ant-color-text)' }}>
              {counts.activeCount}
            </Tag>
          </Tooltip>
        )}
        {!!counts.disabledCount && (
          <Tooltip title={t('disabled')}>
            <Tag>{counts.disabledCount}</Tag>
          </Tooltip>
        )}
        {!!counts.depletedCount && (
          <Tooltip title={t('depleted')}>
            <Tag color="red" style={{ color: 'var(--ant-color-text)' }}>
              {counts.depletedCount}
            </Tag>
          </Tooltip>
        )}
        <OnlineTag node={counts} />
      </Space>
    </div>
  );
}

function panelUrl(node: NodeRecord) {
  if (
    (node.scheme !== 'https' && node.scheme !== 'http') ||
    !node.address ||
    !node.port ||
    !Number.isInteger(node.port) ||
    node.port < 1 ||
    node.port > 65535 ||
    /[\s/?#@\\]/.test(node.address)
  )
    return undefined;
  const address =
    node.address.includes(':') && !node.address.startsWith('[')
      ? '[' + node.address + ']'
      : node.address;
  try {
    const origin = new URL(node.scheme + '://' + address + ':' + node.port);
    const path = node.basePath || '/';
    if (!path.startsWith('/') || path.startsWith('//') || /[\\?#\p{Cc}]/u.test(path))
      return undefined;
    return origin.origin + path;
  } catch {
    return undefined;
  }
}

function sampleVersions(
  rows: (NodeRecord | NodeMasterView)[],
  key: 'panelVersion' | 'xrayVersion',
) {
  return [
    ...new Set(rows.map((row) => row[key]).filter((version): version is string => !!version)),
  ];
}

function MobileHistory({ node }: { node: NodeRecord }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  return (
    <details className="node-card-history" onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary>{t('pages.nodes.fleet.history')}</summary>
      {open && <NodeHistoryPanel node={node} />}
    </details>
  );
}

const editable = (row: FleetRow) => row.kind === 'remote' && !row.node.transitive;
const canSelect = (row: FleetRow) =>
  row.kind === 'remote' && !row.node.transitive && isUpdateEligible(row.node);

export default function NodeList({
  nodes,
  master,
  fleet,
  nodesUpdatedAt,
  loading = false,
  isMobile = false,
  latestVersion = '',
  selectedIds,
  onSelectionChange,
  onAdd,
  onMtls,
  onEdit,
  onDelete,
  onProbe,
  onToggleEnable,
  onUpdateNode,
  onUpdateSelected,
  onRestart,
  restartingIds = noRestarts,
}: NodeListProps) {
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const relativeTime = useRelativeTime();
  const [search, setSearch] = useState('');
  const [filter, setFilter] = useState('all');
  const [showAddress, setShowAddress] = useState(false);
  const samples = useMemo(
    () => [master?.telemetry, ...nodes.map((node) => node.telemetry)],
    [master, nodes],
  );
  const now = useTelemetryClock(samples, nodesUpdatedAt);

  const rows = useMemo<FleetRow[]>(() => {
    const masterTelemetry = freshTelemetry(master?.telemetry, now, nodesUpdatedAt);
    const remote = nodes.map((node): FleetRow & { kind: 'remote' } => ({
      kind: 'remote',
      key: node.transitive ? 't-' + node.guid : node.id,
      node,
      telemetry:
        node.enable && node.status === 'online'
          ? freshTelemetry(node.telemetry, now, nodesUpdatedAt)
          : undefined,
    }));
    const results: FleetRow[] = [];
    if (fleet && nodes.length) {
      const reported = remote.filter((row) => reportingSample(row.telemetry));
      const reportedSamples = [masterTelemetry, ...reported.map((row) => row.telemetry)].filter(
        reportingSample,
      );
      const hosts = [
        ...reported.map((row) => row.node),
        ...(master && reportingSample(masterTelemetry) ? [master] : []),
      ];
      results.push({
        kind: 'fleet',
        key: 'fleet',
        counts: fleet,
        registered: nodes.length + 1,
        reporting: reportedSamples.length,
        ...aggregateTelemetry(reportedSamples),
        panelVersions: sampleVersions(hosts, 'panelVersion'),
        xrayVersions: sampleVersions(hosts, 'xrayVersion'),
      });
    }
    if (master)
      results.push({ kind: 'master', key: 'master', host: master, telemetry: masterTelemetry });

    const word = search.trim().toLocaleLowerCase();
    const visible = remote.filter(
      ({ node }) =>
        (filter === 'all' ||
          (node.enable === false ? 'disabled' : (node.status ?? 'unknown')) === filter) &&
        (!word ||
          [node.name, node.remark, ...(showAddress ? [node.address] : [])].some((value) =>
            value?.toLocaleLowerCase().includes(word),
          )),
    );
    const children = new Map<string, typeof visible>();
    for (const row of visible) {
      if (!row.node.transitive || !row.node.parentGuid) continue;
      const group = children.get(row.node.parentGuid) ?? [];
      group.push(row);
      children.set(row.node.parentGuid, group);
    }
    const inserted = new Set<string | number>();
    for (const row of visible) {
      if (row.node.transitive) continue;
      results.push(row);
      if (!row.node.guid) continue;
      for (const child of children.get(row.node.guid) ?? []) {
        if (inserted.has(child.key)) continue;
        results.push(child);
        inserted.add(child.key);
      }
    }
    results.push(...visible.filter((row) => row.node.transitive && !inserted.has(row.key)));
    return results;
  }, [fleet, master, nodes, nodesUpdatedAt, now, search, filter, showAddress]);

  const nameByGuid = useMemo(
    () =>
      new Map(nodes.filter((n) => n.guid && !n.transitive).map((n) => [n.guid, n.name || n.guid])),
    [nodes],
  );

  const columns = useMemo<ColumnType<FleetRow>[]>(
    () => [
      {
        title: t('pages.nodes.actions'),
        width: '5%',
        render: (_, row) => {
          if (row.kind !== 'remote') return '—';
          const node = row.node;
          if (!editable(row))
            return (
              <Tooltip
                title={t('pages.nodes.subNodeTip', {
                  parent: nameByGuid.get(node.parentGuid) || '-',
                })}
              >
                <ApartmentOutlined aria-label={t('pages.nodes.subNode')} />
              </Tooltip>
            );
          const items = [
            {
              key: 'probe',
              label: t('pages.nodes.probe'),
              icon: <ThunderboltOutlined aria-hidden />,
              onClick: () => onProbe(node),
            },
            {
              key: 'edit',
              label: t('edit'),
              icon: <EditOutlined aria-hidden />,
              onClick: () => onEdit(node),
            },
            ...(isUpdateEligible(node)
              ? [
                  {
                    key: 'update',
                    label: t('pages.nodes.updatePanel'),
                    icon: <CloudDownloadOutlined aria-hidden />,
                    onClick: () => onUpdateNode(node),
                  },
                ]
              : []),
            ...(['xray', 'panel'] as const).map((target) => ({
              key: 'restart-' + target,
              label:
                target === 'xray' ? t('pages.nodes.restartXray') : t('pages.nodes.restartPanel'),
              icon: <ReloadOutlined aria-hidden />,
              disabled: !node.enable || restartingIds.has(node.id),
              onClick: () => onRestart(node, target),
            })),
            {
              key: 'delete',
              label: t('delete'),
              danger: true,
              icon: <DeleteOutlined aria-hidden />,
              onClick: () => onDelete(node),
            },
          ];
          return (
            <Dropdown trigger={['click']} menu={{ items }}>
              <Button
                type="text"
                size="small"
                icon={<MoreOutlined aria-hidden />}
                aria-label={t('more')}
              />
            </Dropdown>
          );
        },
      },
      {
        title: t('pages.nodes.enable'),
        width: '7%',
        render: (_, row) =>
          row.kind === 'remote' && editable(row) ? (
            <Switch
              size="small"
              checked={!!row.node.enable}
              aria-label={t('pages.nodes.enable')}
              onChange={(value) => onToggleEnable(row.node, value)}
            />
          ) : (
            '—'
          ),
      },
      {
        title: t('pages.nodes.name'),
        width: '12%',
        render: (_, row) => (
          <div
            className={
              'node-cell-stack name-cell' +
              (row.kind === 'remote' && row.node.transitive ? ' node-child-name' : '')
            }
          >
            <span className="name">
              {row.kind === 'fleet'
                ? t('pages.nodes.fleet.allNodes')
                : row.kind === 'master'
                  ? t('pages.nodes.fleet.master')
                  : row.node.name}
            </span>
            <span className="node-muted">
              {row.kind === 'fleet'
                ? t('pages.nodes.fleet.fleetScope', { remotes: row.registered - 1 })
                : row.kind === 'master'
                  ? t('pages.nodes.fleet.thisPanel')
                  : row.node.remark}
            </span>
          </div>
        ),
      },
      {
        title: t('pages.nodes.address'),
        width: '6%',
        render: (_, row) => {
          const url =
            row.kind === 'remote'
              ? panelUrl(row.node)
              : row.kind === 'master'
                ? withBasePath('/panel/')
                : undefined;
          return url ? (
            <Tooltip title={showAddress ? url : undefined}>
              <a href={url} target="_blank" rel="noopener noreferrer" className="node-open-link">
                {t('pages.nodes.fleet.open')} <ExportOutlined aria-hidden />
              </a>
            </Tooltip>
          ) : (
            '—'
          );
        },
      },
      {
        title: t('pages.nodes.status'),
        width: '10%',
        render: (_, row) =>
          row.kind === 'fleet' ? (
            <Tooltip
              trigger={['hover', 'focus', 'click']}
              title={
                <div>
                  <div>
                    {t('pages.nodes.cpu')} · {row.cpuHosts}/{row.registered}
                  </div>
                  <div>
                    RAM · {row.memoryHosts}/{row.registered}
                  </div>
                  <div>{t('pages.nodes.fleet.hostMetrics')}</div>
                </div>
              }
            >
              <button type="button" className="node-status-button">
                <Badge status={row.reporting === row.registered ? 'success' : 'warning'} />
                {t('pages.nodes.fleet.reporting', { live: row.reporting, total: row.registered })}
              </button>
            </Tooltip>
          ) : (
            <HealthStatus
              node={
                row.kind === 'remote'
                  ? row.node
                  : {
                      ...row.host,
                      status: row.telemetry ? 'online' : 'unknown',
                    }
              }
              relativeTime={relativeTime}
            />
          ),
      },
      {
        title: t('pages.nodes.fleet.hardware'),
        width: '15%',
        render: (_, row) => <Hardware sample={row.telemetry} fleet={row.kind === 'fleet'} />,
      },
      {
        title: t('pages.nodes.networkSpeed'),
        width: '9%',
        render: (_, row) => (
          <NetworkSpeedValues up={row.telemetry?.netUp} down={row.telemetry?.netDown} />
        ),
      },
      {
        title: t('pages.nodes.fleet.connections'),
        width: '10%',
        render: (_, row) => <Connections sample={row.telemetry} fleet={row.kind === 'fleet'} />,
      },
      {
        title: t('pages.nodes.fleet.runtime'),
        width: '10%',
        render: (_, row) => {
          if (row.kind === 'fleet') {
            const version = (values: string[]) =>
              values.length > 1 ? t('pages.nodes.fleet.mixed') : values[0] || '—';
            return (
              <div className="node-cell-stack">
                <span>
                  {t('pages.nodes.xrayVersion')} · {version(row.xrayVersions)}
                </span>
                <span>
                  {t('pages.nodes.panelVersion')} · {version(row.panelVersions)}
                </span>
              </div>
            );
          }
          const host = row.kind === 'remote' ? row.node : row.host;
          const canUpdate =
            row.kind === 'remote' &&
            !row.node.transitive &&
            isUpdateEligible(row.node) &&
            isPanelUpdateAvailable(latestVersion, host.panelVersion || '');
          return (
            <div className="node-cell-stack">
              <span>
                {t('pages.nodes.xrayVersion')} · <bdi>{host.xrayVersion || '—'}</bdi>
              </span>
              <span>
                {t('pages.nodes.panelVersion')} · <bdi>{host.panelVersion || '—'}</bdi>
              </span>
              <span>
                {t('pages.nodes.uptime')} ·{' '}
                <bdi>
                  {formatUptime(row.telemetry?.uptimeSecs, row.telemetry?.uptimeSecs != null)}
                </bdi>
              </span>
              {canUpdate && row.kind === 'remote' && (
                <Button
                  className="node-update-available"
                  type="text"
                  size="small"
                  onClick={() => onUpdateNode(row.node)}
                >
                  {t('pages.nodes.updateAvailable')}
                </Button>
              )}
            </div>
          );
        },
      },
      {
        title: t('clients'),
        width: '8%',
        render: (_, row) => (
          <ClientCounts
            counts={
              row.kind === 'remote'
                ? row.node
                : row.kind === 'master'
                  ? row.host.counts
                  : row.counts
            }
          />
        ),
      },
    ],
    [
      t,
      nameByGuid,
      latestVersion,
      onDelete,
      onEdit,
      onProbe,
      onRestart,
      onToggleEnable,
      onUpdateNode,
      relativeTime,
      restartingIds,
      showAddress,
    ],
  );

  const hasSelectable = rows.some(canSelect);
  const nodeTable = useMemo(
    () => (
      <Table<FleetRow>
        dataSource={rows}
        columns={columns}
        tableLayout="fixed"
        className="node-fleet-table"
        pagination={false}
        loading={loading}
        size="small"
        rowKey="key"
        rowClassName={(row) => 'node-row-' + row.kind}
        rowSelection={
          hasSelectable
            ? {
                columnWidth: 32,
                selectedRowKeys: selectedIds,
                renderCell: (_checked, row, _index, checkbox) => (editable(row) ? checkbox : null),
                getCheckboxProps: (row) => ({ disabled: !canSelect(row) }),
                onChange: (keys) =>
                  onSelectionChange(
                    keys.filter(
                      (key): key is number =>
                        typeof key === 'number' &&
                        rows.some((row) => row.key === key && canSelect(row)),
                    ),
                  ),
              }
            : undefined
        }
        expandable={
          rows.some(editable)
            ? {
                columnWidth: 30,
                columnTitle: (
                  <span className="node-visually-hidden">{t('pages.nodes.fleet.history')}</span>
                ),
                expandedRowRender: (row) =>
                  row.kind === 'remote' && <NodeHistoryPanel node={row.node} />,
                rowExpandable: editable,
              }
            : undefined
        }
      />
    ),
    [columns, hasSelectable, loading, onSelectionChange, rows, selectedIds, t],
  );

  const addressLabel = t('pages.index.toggleIpVisibility');
  const filterOptions = [
    { value: 'all', label: t('pages.nodes.fleet.allStatuses') },
    { value: 'online', label: t('pages.nodes.statusValues.online') },
    { value: 'offline', label: t('pages.nodes.statusValues.offline') },
    { value: 'disabled', label: t('disabled') },
    { value: 'unknown', label: t('pages.nodes.statusValues.unknown') },
  ];

  return (
    <section
      className="nodes-overview"
      aria-label={t('menu.nodes')}
      style={
        {
          fontFamily: token.fontFamily,
          fontSize: token.fontSize,
          color: token.colorText,
          '--node-text': token.colorText,
          '--node-muted': token.colorTextSecondary,
          '--node-border': token.colorBorderSecondary,
          '--node-fleet-bg': token.colorPrimaryBg,
          '--node-master-bg': token.colorSuccessBg,
          '--node-surface': token.colorBgContainer,
          '--node-radius': token.borderRadius + 'px',
          '--node-online-dot': token.colorSuccess,
        } as CSSProperties
      }
    >
      <header className="nodes-heading">
        <div>
          <Typography.Title level={2}>{t('menu.nodes')}</Typography.Title>
          <Typography.Text type="secondary">{t('pages.nodes.fleet.subtitle')}</Typography.Text>
        </div>
        <Space wrap>
          <Button type="primary" icon={<PlusOutlined aria-hidden />} onClick={onAdd}>
            {t('pages.nodes.addNode')}
          </Button>
          <Button icon={<SafetyCertificateOutlined aria-hidden />} onClick={onMtls}>
            {t('pages.nodes.mtls.title')}
          </Button>
        </Space>
      </header>
      <div className="nodes-toolbar">
        <Input
          type="search"
          prefix={<SearchOutlined aria-hidden />}
          aria-label={t('search')}
          placeholder={t('search')}
          allowClear
          value={search}
          onChange={(event) => setSearch(event.target.value)}
        />
        <Select
          aria-label={t('pages.nodes.status')}
          options={filterOptions}
          value={filter}
          onChange={setFilter}
        />
        <span className="node-muted">
          {t('pages.nodes.fleet.registered', {
            shown: rows.filter((row) => row.kind === 'remote').length,
            total: nodes.length,
          })}
        </span>
        <Button
          type="text"
          aria-label={addressLabel}
          aria-pressed={showAddress}
          title={addressLabel}
          icon={showAddress ? <EyeOutlined aria-hidden /> : <EyeInvisibleOutlined aria-hidden />}
          onClick={() => setShowAddress((visible) => !visible)}
        />
        {selectedIds.length > 0 && (
          <Button icon={<CloudDownloadOutlined aria-hidden />} onClick={onUpdateSelected}>
            {t('pages.nodes.updateSelected', { count: selectedIds.length })}
          </Button>
        )}
      </div>
      {isMobile ? (
        <div className="node-cards">
          {rows.map((row) => (
            <article className={'node-card node-row-' + row.kind} key={row.key}>
              <div className="node-card-heading">
                {columns.slice(2, 5).map((column, index) => (
                  <div key={index}>{column.render?.(null, row, index) as ReactNode}</div>
                ))}
                {editable(row) && (
                  <Space>
                    {columns.slice(0, 2).map((column, index) => (
                      <span key={index}>{column.render?.(null, row, index) as ReactNode}</span>
                    ))}
                  </Space>
                )}
              </div>
              <div className="node-card-metrics">
                {columns.slice(5).map((column, index) => (
                  <div key={index}>{column.render?.(null, row, index) as ReactNode}</div>
                ))}
              </div>
              {row.kind === 'remote' && editable(row) && <MobileHistory node={row.node} />}
            </article>
          ))}
        </div>
      ) : (
        nodeTable
      )}
    </section>
  );
}
