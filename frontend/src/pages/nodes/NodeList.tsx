import { Fragment, useMemo, useState, type CSSProperties, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Badge,
  Checkbox,
  Button,
  Dropdown,
  Input,
  Select,
  Switch,
  Tag,
  Tooltip,
  theme,
} from 'antd';
import type { BadgeProps } from 'antd';
import {
  ApartmentOutlined,
  CloudDownloadOutlined,
  ClusterOutlined,
  DeleteOutlined,
  EditOutlined,
  ExclamationCircleOutlined,
  EyeInvisibleOutlined,
  EyeOutlined,
  LockOutlined,
  InfoCircleOutlined,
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
      <Tag className="node-count-online">{counts.label}</Tag>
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
  const status = node.enable === false && node.status !== 'offline' ? 'disabled' : node.status;
  const { tip, iconColor } = statusIssue(node);
  return (
    <Tooltip
      classNames={{ root: 'node-status-popup' }}
      color="#2b2d32"
      trigger={['hover', 'focus', 'click']}
      title={
        <div className="node-status-tooltip">
          <h3>{t('pages.nodes.fleet.connectionDetails')}</h3>
          {node.id !== undefined && (
            <dl>
              <div>
                <dt>{t('pages.nodes.latency')}</dt>
                <dd>{node.latencyMs ? node.latencyMs + ' ms' : '—'}</dd>
              </div>
              <div>
                <dt>{t('pages.nodes.lastHeartbeat')}</dt>
                <dd>{relativeTime(node.lastHeartbeat)}</dd>
              </div>
            </dl>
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
      <button
        type="button"
        className="node-status-button"
        data-status={status}
        aria-label={
          status === 'online' && !hasXrayProblem(status, node.xrayState)
            ? t('pages.nodes.statusValues.online')
            : undefined
        }
      >
        <StatusDot status={status} xrayState={node.xrayState} />
        {status === 'disabled' ? (
          t('disabled')
        ) : (
          <StatusLabel status={status} xrayState={node.xrayState} />
        )}
        {tip ? (
          <ExclamationCircleOutlined style={{ color: iconColor }} aria-label={tip} />
        ) : (
          <InfoCircleOutlined className="node-status-info" aria-hidden />
        )}
      </button>
    </Tooltip>
  );
}

function Hardware({
  sample,
  fleet,
  system,
}: {
  sample?: NodeTelemetry;
  fleet: boolean;
  system: boolean;
}) {
  const { t, i18n } = useTranslation();
  const total = sample?.memTotalBytes;
  const used = sample?.memUsedBytes;
  const hasMemory = used != null && total != null && total > 0 && used <= total;
  const memorySize = (value: number) => {
    if (!total || total < SizeFormatter.ONE_GB) return SizeFormatter.sizeFormat(value);
    const useTB = total >= SizeFormatter.ONE_TB;
    return new Intl.NumberFormat(i18n.language, {
      maximumFractionDigits: 1,
      style: 'unit',
      unit: useTB ? 'terabyte' : 'gigabyte',
      unitDisplay: 'short',
    }).format(value / (useTB ? SizeFormatter.ONE_TB : SizeFormatter.ONE_GB));
  };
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
            {memorySize(used)} / {memorySize(total)} · {formatPct((100 * used) / total)}
          </bdi>
        ) : (
          '—'
        )}
      </div>
      {system && hasMemory && (
        <span className="node-memory-detail">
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
    <div className="node-cell-stack node-connections">
      <span>
        TCP <bdi>{sample?.tcpCount == null ? '—' : count.format(sample.tcpCount)}</bdi>
      </span>
      <span>
        UDP <bdi>{sample?.udpCount == null ? '—' : count.format(sample.udpCount)}</bdi>
      </span>
      <span className="node-connection-load" title={t('pages.nodes.fleet.loadWindow')}>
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
      <Tag className="node-count-total">
        <TeamOutlined aria-hidden /> {counts.clientCount ?? 0}
      </Tag>
      {!!counts.activeCount && (
        <Tooltip title={t('subscription.active')}>
          <Tag className="node-count-active">{counts.activeCount}</Tag>
        </Tooltip>
      )}
      {!!counts.disabledCount && (
        <Tooltip title={t('disabled')}>
          <Tag className="node-count-disabled">{counts.disabledCount}</Tag>
        </Tooltip>
      )}
      {!!counts.depletedCount && (
        <Tooltip title={t('depleted')}>
          <Tag className="node-count-depleted">{counts.depletedCount}</Tag>
        </Tooltip>
      )}
      <OnlineTag node={counts} />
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

const columnWidths = [
  { key: 'actions', px: 148 },
  { key: 'enabled', px: 52 },
  { key: 'node', px: 118 },
  { key: 'address', px: 54 },
  { key: 'status', px: 104 },
  { key: 'hardware', px: 160 },
  { key: 'traffic', px: 120 },
  { key: 'connections', px: 125 },
  { key: 'runtime', px: 145 },
  { key: 'clients', px: 200 },
];

function RowAction({
  label,
  icon,
  disabled,
  danger,
  onClick,
}: {
  label: string;
  icon: ReactNode;
  disabled?: boolean;
  danger?: boolean;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      className={'node-icon-action' + (danger ? ' node-icon-delete' : '')}
      aria-label={label}
      title={label}
      disabled={disabled}
      onClick={onClick}
    >
      {icon}
    </button>
  );
}

const canSelect = (row: FleetRow) =>
  row.kind === 'remote' && !row.node.transitive && isUpdateEligible(row.node);

export default function NodeList({
  nodes,
  master,
  fleet,
  nodesUpdatedAt,
  loading = false,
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
  const { t, i18n } = useTranslation();
  const { token } = theme.useToken();
  const relativeTime = useRelativeTime();
  const [search, setSearch] = useState('');
  const [filter, setFilter] = useState('all');
  const [opened, setOpened] = useState<ReadonlySet<number>>(() => new Set());
  const [showAddress, setShowAddress] = useState(false);
  const hasNodes = nodes.length > 0;
  const samples = useMemo(
    () => (nodes.length ? [master?.telemetry, ...nodes.map((node) => node.telemetry)] : []),
    [master, nodes],
  );
  const now = useTelemetryClock(samples, nodesUpdatedAt);

  const rows = useMemo<FleetRow[]>(() => {
    // Fleet monitoring, including Master, is shown only after a remote is registered.
    if (!nodes.length) return [];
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
    if (fleet) {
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

  const table = useMemo(() => {
    const nf = new Intl.NumberFormat(i18n.language);
    const headers = [
      t('pages.nodes.actions'),
      t('pages.nodes.enable'),
      t('pages.nodes.fleet.node'),
      t('pages.nodes.address'),
      t('pages.nodes.status'),
      t('pages.nodes.fleet.hardware'),
      t('pages.inbounds.traffic'),
      t('pages.nodes.fleet.connections'),
      t('pages.nodes.fleet.runtime'),
      t('clients'),
    ];
    const selectableIds = rows
      .filter(canSelect)
      .map((row) => (row.kind === 'remote' ? row.node.id : 0));
    const allSelected =
      selectableIds.length > 0 && selectableIds.every((id) => selectedIds.includes(id));
    const toggleAll = () => {
      if (allSelected) onSelectionChange(selectedIds.filter((id) => !selectableIds.includes(id)));
      else onSelectionChange([...new Set([...selectedIds, ...selectableIds])]);
    };
    return (
      <div className="nodes-table-card" aria-busy={loading}>
        <div className="nodes-table-scroll">
          <table className="node-fleet-table">
            <colgroup>
              {columnWidths.map((width) => (
                <col key={width.key} style={{ width: (width.px / 1226) * 100 + '%' }} />
              ))}
            </colgroup>
            <thead>
              <tr>
                {headers.map((title, index) => (
                  <th
                    key={columnWidths[index].key}
                    scope="col"
                    title={
                      columnWidths[index].key === 'traffic'
                        ? t('pages.nodes.networkSpeed')
                        : undefined
                    }
                  >
                    {index === 0 && selectableIds.length > 0 ? (
                      <Tooltip title={t('pages.clients.selectAll')} trigger={['hover', 'focus']}>
                        <button
                          type="button"
                          className="node-actions-heading"
                          aria-label={title + ' · ' + t('pages.clients.selectAll')}
                          aria-pressed={allSelected}
                          onClick={toggleAll}
                        >
                          {title}
                        </button>
                      </Tooltip>
                    ) : (
                      title
                    )}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.length === 0 && (
                <tr className="node-empty-row">
                  <td colSpan={headers.length}>
                    <div className="card-empty">
                      <ClusterOutlined aria-hidden style={{ fontSize: 32 }} />
                      <div>{t('noData')}</div>
                    </div>
                  </td>
                </tr>
              )}
              {rows.map((row) => {
                const remote = row.kind === 'remote' ? row.node : undefined;
                const managed = remote && !remote.transitive ? remote : undefined;
                const isFleet = row.kind === 'fleet';
                const name = isFleet
                  ? t('pages.nodes.fleet.allNodes')
                  : row.kind === 'master'
                    ? t('pages.nodes.fleet.master')
                    : row.node.name || t('pages.nodes.statusValues.unknown');
                const host =
                  row.kind === 'remote' ? row.node : row.kind === 'master' ? row.host : undefined;
                const url = remote
                  ? panelUrl(remote)
                  : row.kind === 'master'
                    ? withBasePath('/panel/')
                    : undefined;
                const expanded = managed != null && opened.has(managed.id);
                return (
                  <Fragment key={row.key}>
                    <tr className={'node-row-' + row.kind}>
                      <td>
                        {managed ? (
                          <div className="node-actions">
                            <button
                              type="button"
                              className="node-expander"
                              aria-expanded={expanded}
                              aria-label={t('pages.nodes.fleet.history') + ' · ' + managed.name}
                              onClick={() =>
                                setOpened((existing) => {
                                  const next = new Set(existing);
                                  if (next.has(managed.id)) next.delete(managed.id);
                                  else next.add(managed.id);
                                  return next;
                                })
                              }
                            >
                              {expanded ? '−' : '+'}
                            </button>
                            <Checkbox
                              checked={selectedIds.includes(managed.id)}
                              disabled={!canSelect(row)}
                              aria-label={t('pages.nodes.actions') + ' · ' + managed.name}
                              onChange={(event) =>
                                onSelectionChange(
                                  event.target.checked
                                    ? [...new Set([...selectedIds, managed.id])]
                                    : selectedIds.filter((id) => id !== managed.id),
                                )
                              }
                            />
                            <RowAction
                              label={t('pages.nodes.probe')}
                              icon={<ThunderboltOutlined aria-hidden />}
                              onClick={() => onProbe(managed)}
                            />
                            <RowAction
                              label={t('pages.nodes.updatePanel')}
                              icon={<CloudDownloadOutlined aria-hidden />}
                              disabled={!isUpdateEligible(managed)}
                              onClick={() => onUpdateNode(managed)}
                            />
                            <RowAction
                              label={t('edit')}
                              icon={<EditOutlined aria-hidden />}
                              onClick={() => onEdit(managed)}
                            />
                            <Dropdown
                              trigger={['click']}
                              menu={{
                                items: (['xray', 'panel'] as const).map((target) => ({
                                  key: target,
                                  label:
                                    target === 'xray'
                                      ? t('pages.nodes.restartXray')
                                      : t('pages.nodes.restartPanel'),
                                  icon: <ReloadOutlined aria-hidden />,
                                  disabled: !managed.enable || restartingIds.has(managed.id),
                                  onClick: () => onRestart(managed, target),
                                })),
                              }}
                            >
                              <button
                                type="button"
                                aria-label={t('more')}
                                className="node-icon-action"
                              >
                                <MoreOutlined aria-hidden />
                              </button>
                            </Dropdown>
                            <RowAction
                              label={t('delete')}
                              icon={<DeleteOutlined aria-hidden />}
                              danger
                              onClick={() => onDelete(managed)}
                            />
                          </div>
                        ) : remote ? (
                          <Tooltip
                            trigger={['hover', 'focus', 'click']}
                            title={t('pages.nodes.subNodeTip', {
                              parent: nameByGuid.get(remote.parentGuid) || '-',
                            })}
                          >
                            <button
                              type="button"
                              className="node-system-action node-readonly-action"
                            >
                              <ApartmentOutlined aria-hidden />
                              {t('pages.nodes.subNode')}
                            </button>
                          </Tooltip>
                        ) : (
                          <span className="node-system-action">
                            {isFleet ? (
                              <span className="node-sigma" aria-hidden>
                                Σ
                              </span>
                            ) : (
                              <LockOutlined aria-hidden />
                            )}
                            <span className="node-system-badge">
                              {isFleet ? t('all') : t('pages.nodes.fleet.master')}
                            </span>
                          </span>
                        )}
                      </td>
                      <td className="node-enabled" data-label={headers[1]}>
                        {managed ? (
                          <Switch
                            size="small"
                            checked={!!managed.enable}
                            aria-label={t('pages.nodes.enable')}
                            onChange={(enable) => onToggleEnable(managed, enable)}
                          />
                        ) : (
                          '—'
                        )}
                      </td>
                      <th scope="row" className="node-name-cell" aria-label={name}>
                        <div className="node-name">
                          <span title={remote?.name}>{name}</span>
                          <small title={remote?.remark}>
                            {isFleet
                              ? t('pages.nodes.fleet.fleetScope', { remotes: row.registered - 1 })
                              : row.kind === 'master'
                                ? t('pages.nodes.fleet.thisPanel')
                                : remote?.remark}
                          </small>
                        </div>
                      </th>
                      <td data-label={headers[3]}>
                        {url ? (
                          <Tooltip
                            title={showAddress ? url : undefined}
                            trigger={['hover', 'focus']}
                          >
                            <a
                              href={url}
                              target="_blank"
                              rel="noopener noreferrer"
                              className="node-open-link"
                            >
                              {t('pages.nodes.fleet.open')} <span aria-hidden>↗</span>
                            </a>
                          </Tooltip>
                        ) : (
                          '—'
                        )}
                      </td>
                      <td data-label={headers[4]}>
                        {isFleet ? (
                          <Tooltip
                            trigger={['hover', 'focus', 'click']}
                            title={
                              <div className="node-status-tooltip">
                                <div>
                                  {t('pages.nodes.fleet.reporting', {
                                    live: row.reporting,
                                    total: row.registered,
                                  })}
                                </div>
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
                            <button
                              type="button"
                              className="node-status-button"
                              data-status={row.reporting ? 'online' : 'unknown'}
                            >
                              <StatusDot status={row.reporting ? 'online' : 'unknown'} />
                              {t('pages.nodes.fleet.reporting', {
                                live: row.reporting,
                                total: row.registered,
                              })}
                            </button>
                          </Tooltip>
                        ) : (
                          <HealthStatus
                            node={
                              remote ?? {
                                xrayState: host?.xrayState,
                                xrayError: host?.xrayError,
                                status: row.telemetry ? 'online' : 'unknown',
                              }
                            }
                            relativeTime={relativeTime}
                          />
                        )}
                      </td>
                      <td data-label={headers[5]}>
                        <Hardware sample={row.telemetry} fleet={isFleet} system={!remote} />
                      </td>
                      <td data-label={headers[6]}>
                        <NetworkSpeedValues
                          up={row.telemetry?.netUp}
                          down={row.telemetry?.netDown}
                          uploadFirst
                        />
                      </td>
                      <td data-label={headers[7]}>
                        <Connections sample={row.telemetry} fleet={isFleet} />
                      </td>
                      <td data-label={headers[8]}>
                        {isFleet ? (
                          <div className="node-cell-stack node-runtime">
                            <strong>
                              {row.panelVersions.length > 1 || row.xrayVersions.length > 1
                                ? t('pages.nodes.fleet.mixed')
                                : [row.xrayVersions[0], row.panelVersions[0]]
                                    .filter(Boolean)
                                    .join(' / ') || '—'}
                            </strong>
                            <small>{t('pages.nodes.fleet.uptimeVaries')}</small>
                          </div>
                        ) : (
                          <div className="node-cell-stack node-runtime">
                            <span title={t('pages.nodes.xrayVersion')}>
                              Xray <bdi>{host?.xrayVersion || '—'}</bdi>
                            </span>
                            <span className="node-panel-line" title={t('pages.nodes.panelVersion')}>
                              {t('pages.nodes.fleet.panel')} <bdi>{host?.panelVersion || '—'}</bdi>
                              {managed &&
                                isUpdateEligible(managed) &&
                                isPanelUpdateAvailable(
                                  latestVersion,
                                  managed.panelVersion || '',
                                ) && (
                                  <RowAction
                                    label={t('pages.nodes.updateAvailable')}
                                    icon={<CloudDownloadOutlined aria-hidden />}
                                    onClick={() => onUpdateNode(managed)}
                                  />
                                )}
                            </span>
                            <small title={t('pages.nodes.uptime')}>
                              {t('pages.nodes.fleet.uptimeShort')}{' '}
                              <bdi>
                                {formatUptime(
                                  row.telemetry?.uptimeSecs,
                                  row.telemetry?.uptimeSecs != null,
                                )}
                              </bdi>
                            </small>
                          </div>
                        )}
                      </td>
                      <td data-label={headers[9]}>
                        {row.kind === 'remote' ? (
                          <ClientCounts counts={row.node} />
                        ) : (
                          <div className="node-cell-stack node-system-clients">
                            <strong>
                              {t('pages.nodes.fleet.clientRecords', {
                                records: nf.format(
                                  isFleet ? row.counts.clientCount : row.host.counts.clientCount,
                                ),
                              })}
                            </strong>
                            <small>
                              {isFleet
                                ? t('pages.nodes.fleet.acrossNodes', { total: row.registered })
                                : nf.format(row.host.counts.inboundCount) +
                                  ' ' +
                                  t('pages.nodes.inboundTags')}
                            </small>
                          </div>
                        )}
                      </td>
                    </tr>
                    {expanded && managed && (
                      <tr className="node-history-row">
                        <td colSpan={headers.length}>
                          <NodeHistoryPanel node={managed} />
                        </td>
                      </tr>
                    )}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      </div>
    );
  }, [
    i18n.language,
    latestVersion,
    loading,
    nameByGuid,
    onDelete,
    onEdit,
    onProbe,
    onRestart,
    onSelectionChange,
    onToggleEnable,
    onUpdateNode,
    opened,
    relativeTime,
    restartingIds,
    rows,
    selectedIds,
    showAddress,
    t,
  ]);

  const filterOptions = [
    { value: 'all', label: t('pages.nodes.fleet.allStatuses') },
    { value: 'online', label: t('pages.nodes.statusValues.online') },
    { value: 'offline', label: t('pages.nodes.statusValues.offline') },
    { value: 'disabled', label: t('disabled') },
    { value: 'unknown', label: t('pages.nodes.statusValues.unknown') },
  ];
  const summary = rows.find((row) => row.kind === 'fleet');

  return (
    <section
      className="nodes-overview"
      aria-label={t('menu.nodes')}
      style={
        {
          '--node-text': token.colorText,
          '--node-muted': token.colorTextSecondary,
          '--node-border': token.colorBorderSecondary,
          '--node-surface': token.colorBgContainer,
          '--node-header-bg': token.colorFillQuaternary,
          '--node-fleet-bg': token.colorFillSecondary,
          '--node-accent': token.colorPrimary,
        } as CSSProperties
      }
    >
      <header className="nodes-heading">
        <div>
          <h1>{t('menu.nodes')}</h1>
          {hasNodes && <p>{t('pages.nodes.fleet.subtitle')}</p>}
        </div>
        <div className="nodes-heading-actions">
          <Button
            type="primary"
            className="nodes-add"
            icon={<PlusOutlined aria-hidden />}
            onClick={onAdd}
          >
            {t('pages.nodes.addNode')}
          </Button>
          <Button
            className="nodes-mtls"
            icon={<SafetyCertificateOutlined aria-hidden />}
            onClick={onMtls}
          >
            {t('pages.nodes.mtls.title')}
          </Button>
        </div>
      </header>
      {hasNodes && (
        <div className="nodes-toolbar">
          <Input
            type="search"
            prefix={<SearchOutlined aria-hidden />}
            aria-label={t('search')}
            placeholder={t('pages.nodes.fleet.searchNodes')}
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
          {selectedIds.length > 0 && (
            <Button icon={<CloudDownloadOutlined aria-hidden />} onClick={onUpdateSelected}>
              {t('pages.nodes.updateSelected', { count: selectedIds.length })}
            </Button>
          )}
          <span className="node-registered">
            {t('pages.nodes.fleet.registered', {
              remotes: nodes.length,
              total: nodes.length + 1,
            })}
          </span>
        </div>
      )}
      {table}
      {hasNodes && (
        <div className="nodes-footnote">
          <span>
            {t('pages.nodes.fleet.footnote', {
              coverage: summary
                ? summary.reporting + '/' + summary.registered
                : rows.some((row) => row.kind === 'master' && reportingSample(row.telemetry))
                  ? '1/1'
                  : '0/1',
            })}
          </span>
          <button
            type="button"
            className="node-icon-action"
            aria-label={t('pages.index.toggleIpVisibility')}
            aria-pressed={showAddress}
            title={t('pages.index.toggleIpVisibility')}
            onClick={() => setShowAddress((visible) => !visible)}
          >
            {showAddress ? <EyeOutlined aria-hidden /> : <EyeInvisibleOutlined aria-hidden />}
          </button>
        </div>
      )}
    </section>
  );
}
