import { useMemo, useState, type ReactNode, type TdHTMLAttributes } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Badge,
  Button,
  Card,
  Checkbox,
  Dropdown,
  Input,
  Select,
  Switch,
  Table,
  Tag,
  Tooltip,
} from 'antd';
import type { BadgeProps } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  ApartmentOutlined,
  ClockCircleOutlined,
  CloudDownloadOutlined,
  ClusterOutlined,
  DeleteOutlined,
  EditOutlined,
  ExclamationCircleOutlined,
  EyeInvisibleOutlined,
  EyeOutlined,
  LockOutlined,
  InfoCircleOutlined,
  MinusSquareOutlined,
  SearchOutlined,
  MoreOutlined,
  PlusOutlined,
  PlusSquareOutlined,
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

function OnlineTag({
  node,
}: {
  node: Pick<NodeRecord, 'onlineCount' | 'onlineTotalCount' | 'onlineObservation'>;
}) {
  const { t, i18n } = useTranslation();
  const observation = node.onlineObservation;
  const stale = observation?.status === 'stale';
  const unavailable = observation?.status === 'unknown' || observation?.status === 'expired';
  const counts =
    observation?.status === 'fresh' || stale
      ? onlineCounts({ onlineCount: observation.synced, onlineTotalCount: observation.total })
      : onlineCounts(node);
  if (!observation && !counts) return null;
  const state = unavailable
    ? t('pages.nodes.onlineUnavailable')
    : stale
      ? t('pages.nodes.onlineStale')
      : t('online');
  const countTitle =
    !unavailable && counts && counts.total > counts.synced
      ? t('pages.nodes.onlineOnNode', { synced: counts.synced, total: counts.total })
      : null;
  const title = [
    stale || !countTitle ? state : null,
    countTitle,
    observation?.observedAt
      ? new Intl.DateTimeFormat(i18n.language, {
          dateStyle: 'short',
          timeStyle: 'medium',
        }).format(observation.observedAt)
      : null,
  ]
    .filter(Boolean)
    .join(' · ');
  return (
    <Tooltip title={title}>
      <Tag
        color={unavailable ? undefined : stale ? 'gold' : 'blue'}
        aria-label={title}
        tabIndex={0}
      >
        {stale && <ClockCircleOutlined aria-hidden />}
        {unavailable ? '—' : (counts?.label ?? '0')}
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
  const status = node.enable === false && node.status !== 'offline' ? 'disabled' : node.status;
  const { tip, iconColor } = statusIssue(node);
  return (
    <Tooltip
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
    | 'onlineObservation'
  >;
}) {
  const { t } = useTranslation();
  return (
    <div className="node-client-counts">
      <Tag>
        <TeamOutlined aria-hidden /> {counts.clientCount ?? 0}
      </Tag>
      {!!counts.activeCount && (
        <Tooltip title={t('subscription.active')}>
          <Tag color="green">{counts.activeCount}</Tag>
        </Tooltip>
      )}
      {!!counts.disabledCount && (
        <Tooltip title={t('disabled')}>
          <Tag>{counts.disabledCount}</Tag>
        </Tooltip>
      )}
      {!!counts.depletedCount && (
        <Tooltip title={t('depleted')}>
          <Tag color="red">{counts.depletedCount}</Tag>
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
    <Tooltip title={label}>
      <Button
        type="text"
        size="small"
        danger={danger}
        disabled={disabled}
        aria-label={label}
        icon={icon}
        onClick={onClick}
      />
    </Tooltip>
  );
}

const canSelect = (row: FleetRow) =>
  row.kind === 'remote' && !row.node.transitive && isUpdateEligible(row.node);

const managedNode = (row: FleetRow) =>
  row.kind === 'remote' && !row.node.transitive ? row.node : undefined;

// The stacked narrow layout prints each cell's column title from this attribute.
type LabelledCell = TdHTMLAttributes<HTMLTableCellElement> & { 'data-label': string };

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
    const selectableIds = rows
      .filter(canSelect)
      .map((row) => (row.kind === 'remote' ? row.node.id : 0));
    const allSelected =
      selectableIds.length > 0 && selectableIds.every((id) => selectedIds.includes(id));
    const toggleAll = () => {
      if (allSelected) onSelectionChange(selectedIds.filter((id) => !selectableIds.includes(id)));
      else onSelectionChange([...new Set([...selectedIds, ...selectableIds])]);
    };
    const labelled = (title: string) => (): LabelledCell => ({ 'data-label': title });
    const rowName = (row: FleetRow) =>
      row.kind === 'fleet'
        ? t('pages.nodes.fleet.allNodes')
        : row.kind === 'master'
          ? t('pages.nodes.fleet.master')
          : row.node.name || t('pages.nodes.statusValues.unknown');
    const actionsTitle = t('pages.nodes.actions');

    const columns: ColumnsType<FleetRow> = [
      {
        key: 'actions',
        title:
          selectableIds.length > 0 ? (
            <Tooltip title={t('pages.clients.selectAll')} trigger={['hover', 'focus']}>
              <button
                type="button"
                className="node-actions-heading"
                aria-label={actionsTitle + ' · ' + t('pages.clients.selectAll')}
                aria-pressed={allSelected}
                onClick={toggleAll}
              >
                {actionsTitle}
              </button>
            </Tooltip>
          ) : (
            actionsTitle
          ),
        render: (_value, row) => {
          const managed = managedNode(row);
          if (managed) {
            const expanded = opened.has(managed.id);
            return (
              <div className="node-actions">
                <Button
                  type="text"
                  size="small"
                  aria-expanded={expanded}
                  aria-label={t('pages.nodes.fleet.history') + ' · ' + managed.name}
                  icon={
                    expanded ? (
                      <MinusSquareOutlined aria-hidden />
                    ) : (
                      <PlusSquareOutlined aria-hidden />
                    )
                  }
                  onClick={() =>
                    setOpened((existing) => {
                      const next = new Set(existing);
                      if (next.has(managed.id)) next.delete(managed.id);
                      else next.add(managed.id);
                      return next;
                    })
                  }
                />
                <Checkbox
                  checked={selectedIds.includes(managed.id)}
                  disabled={!canSelect(row)}
                  aria-label={actionsTitle + ' · ' + managed.name}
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
                  <Button
                    type="text"
                    size="small"
                    aria-label={t('more')}
                    icon={<MoreOutlined aria-hidden />}
                  />
                </Dropdown>
                <RowAction
                  label={t('delete')}
                  icon={<DeleteOutlined aria-hidden />}
                  danger
                  onClick={() => onDelete(managed)}
                />
              </div>
            );
          }
          if (row.kind === 'remote') {
            return (
              <Tooltip
                trigger={['hover', 'focus', 'click']}
                title={t('pages.nodes.subNodeTip', {
                  parent: nameByGuid.get(row.node.parentGuid) || '-',
                })}
              >
                <button type="button" className="node-readonly-action">
                  <Tag icon={<ApartmentOutlined aria-hidden />}>{t('pages.nodes.subNode')}</Tag>
                </button>
              </Tooltip>
            );
          }
          return (
            <Tag
              className="node-system-tag"
              icon={
                row.kind === 'fleet' ? (
                  <bdi className="node-sigma" aria-hidden>
                    Σ
                  </bdi>
                ) : (
                  <LockOutlined aria-hidden />
                )
              }
            >
              {row.kind === 'fleet' ? t('all') : t('pages.nodes.fleet.master')}
            </Tag>
          );
        },
      },
      {
        key: 'enabled',
        title: t('pages.nodes.enable'),
        className: 'node-enabled',
        onCell: labelled(t('pages.nodes.enable')),
        render: (_value, row) => {
          const managed = managedNode(row);
          return managed ? (
            <Switch
              size="small"
              checked={!!managed.enable}
              aria-label={t('pages.nodes.enable')}
              onChange={(enable) => onToggleEnable(managed, enable)}
            />
          ) : (
            '—'
          );
        },
      },
      {
        key: 'node',
        title: t('pages.nodes.fleet.node'),
        rowScope: 'row',
        className: 'node-name-cell',
        onCell: (row) => ({ 'aria-label': rowName(row) }),
        render: (_value, row) => {
          const remote = row.kind === 'remote' ? row.node : undefined;
          return (
            <div className="node-name">
              <span title={remote?.name}>{rowName(row)}</span>
              <small title={remote?.remark}>
                {row.kind === 'fleet'
                  ? t('pages.nodes.fleet.fleetScope', { remotes: row.registered - 1 })
                  : row.kind === 'master'
                    ? t('pages.nodes.fleet.thisPanel')
                    : remote?.remark}
              </small>
            </div>
          );
        },
      },
      {
        key: 'address',
        title: t('pages.nodes.address'),
        onCell: labelled(t('pages.nodes.address')),
        render: (_value, row) => {
          const url =
            row.kind === 'remote'
              ? panelUrl(row.node)
              : row.kind === 'master'
                ? withBasePath('/panel/')
                : undefined;
          return url ? (
            <Tooltip title={showAddress ? url : undefined} trigger={['hover', 'focus']}>
              <Button
                color="primary"
                variant="link"
                size="small"
                className="node-open-link"
                href={url}
                target="_blank"
                rel="noopener noreferrer"
              >
                {t('pages.nodes.fleet.open')} <span aria-hidden>↗</span>
              </Button>
            </Tooltip>
          ) : (
            '—'
          );
        },
      },
      {
        key: 'status',
        title: t('pages.nodes.status'),
        onCell: labelled(t('pages.nodes.status')),
        render: (_value, row) => {
          if (row.kind !== 'fleet') {
            const host = row.kind === 'remote' ? row.node : row.host;
            return (
              <HealthStatus
                node={
                  row.kind === 'remote'
                    ? row.node
                    : {
                        xrayState: host.xrayState,
                        xrayError: host.xrayError,
                        status: row.telemetry ? 'online' : 'unknown',
                      }
                }
                relativeTime={relativeTime}
              />
            );
          }
          const reporting = t('pages.nodes.fleet.reporting', {
            live: row.reporting,
            total: row.registered,
          });
          return (
            <Tooltip
              trigger={['hover', 'focus', 'click']}
              title={
                <div className="node-status-tooltip">
                  <div>{reporting}</div>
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
                {reporting}
              </button>
            </Tooltip>
          );
        },
      },
      {
        key: 'hardware',
        title: t('pages.nodes.fleet.hardware'),
        onCell: labelled(t('pages.nodes.fleet.hardware')),
        render: (_value, row) => (
          <Hardware
            sample={row.telemetry}
            fleet={row.kind === 'fleet'}
            system={row.kind !== 'remote'}
          />
        ),
      },
      {
        key: 'traffic',
        title: t('pages.inbounds.traffic'),
        onHeaderCell: () => ({ title: t('pages.nodes.networkSpeed') }),
        onCell: labelled(t('pages.inbounds.traffic')),
        render: (_value, row) => (
          <NetworkSpeedValues up={row.telemetry?.netUp} down={row.telemetry?.netDown} uploadFirst />
        ),
      },
      {
        key: 'connections',
        title: t('pages.nodes.fleet.connections'),
        onCell: labelled(t('pages.nodes.fleet.connections')),
        render: (_value, row) => (
          <Connections sample={row.telemetry} fleet={row.kind === 'fleet'} />
        ),
      },
      {
        key: 'runtime',
        title: t('pages.nodes.fleet.runtime'),
        onCell: labelled(t('pages.nodes.fleet.runtime')),
        render: (_value, row) => {
          if (row.kind === 'fleet') {
            return (
              <div className="node-cell-stack node-runtime">
                <strong>
                  {row.panelVersions.length > 1 || row.xrayVersions.length > 1
                    ? t('pages.nodes.fleet.mixed')
                    : [row.xrayVersions[0], row.panelVersions[0]].filter(Boolean).join(' / ') ||
                      '—'}
                </strong>
                <small>{t('pages.nodes.fleet.uptimeVaries')}</small>
              </div>
            );
          }
          const host = row.kind === 'remote' ? row.node : row.host;
          const managed = managedNode(row);
          return (
            <div className="node-cell-stack node-runtime">
              <span title={t('pages.nodes.xrayVersion')}>
                Xray <bdi>{host.xrayVersion || '—'}</bdi>
              </span>
              <span className="node-panel-line" title={t('pages.nodes.panelVersion')}>
                {t('pages.nodes.fleet.panel')} <bdi>{host.panelVersion || '—'}</bdi>
                {managed &&
                  isUpdateEligible(managed) &&
                  isPanelUpdateAvailable(latestVersion, managed.panelVersion || '') && (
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
                  {formatUptime(row.telemetry?.uptimeSecs, row.telemetry?.uptimeSecs != null)}
                </bdi>
              </small>
            </div>
          );
        },
      },
      {
        key: 'clients',
        title: t('clients'),
        onCell: labelled(t('clients')),
        render: (_value, row) =>
          row.kind === 'remote' ? (
            <ClientCounts counts={row.node} />
          ) : (
            <div className="node-cell-stack node-system-clients">
              <strong>
                {t('pages.nodes.fleet.clientRecords', {
                  records: nf.format(
                    row.kind === 'fleet' ? row.counts.clientCount : row.host.counts.clientCount,
                  ),
                })}
              </strong>
              <small>
                {row.kind === 'fleet'
                  ? t('pages.nodes.fleet.acrossNodes', { total: row.registered })
                  : nf.format(row.host.counts.inboundCount) + ' ' + t('pages.nodes.inboundTags')}
              </small>
              {row.kind === 'fleet' && row.counts.onlineComplete === false && (
                <small>{t('pages.nodes.onlineIncomplete')}</small>
              )}
            </div>
          ),
      },
    ];

    return (
      <Table<FleetRow>
        className="nodes-table"
        rowKey="key"
        size="small"
        pagination={false}
        columns={columns}
        dataSource={rows}
        rowClassName={(row) => 'node-row-' + row.kind}
        expandable={{
          showExpandColumn: false,
          expandedRowKeys: [...opened],
          expandedRowClassName: 'node-history-row',
          rowExpandable: (row) => managedNode(row) !== undefined,
          expandedRowRender: (row) =>
            row.kind === 'remote' ? <NodeHistoryPanel node={row.node} /> : null,
        }}
        locale={{
          emptyText: (
            <div className="card-empty">
              <ClusterOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
              <div>{t('noData')}</div>
            </div>
          ),
        }}
      />
    );
  }, [
    i18n.language,
    latestVersion,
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

  const toolbar = (
    <div className="card-toolbar">
      <Button type="primary" icon={<PlusOutlined aria-hidden />} onClick={onAdd}>
        {t('pages.nodes.addNode')}
      </Button>
      <Button icon={<SafetyCertificateOutlined aria-hidden />} onClick={onMtls}>
        {t('pages.nodes.mtls.title')}
      </Button>
      {hasNodes && (
        <>
          <Input
            type="search"
            className="nodes-search"
            prefix={<SearchOutlined aria-hidden />}
            aria-label={t('search')}
            placeholder={t('pages.nodes.fleet.searchNodes')}
            allowClear
            value={search}
            onChange={(event) => setSearch(event.target.value)}
          />
          <Select
            className="nodes-status-filter"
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
        </>
      )}
    </div>
  );

  return (
    <section className="nodes-overview" aria-label={t('menu.nodes')}>
      <Card size="small" hoverable title={toolbar} className="nodes-card">
        <div className="nodes-table-scroll" aria-busy={loading}>
          {table}
        </div>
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
            <Tooltip title={t('pages.index.toggleIpVisibility')}>
              <Button
                type="text"
                size="small"
                aria-label={t('pages.index.toggleIpVisibility')}
                aria-pressed={showAddress}
                icon={
                  showAddress ? <EyeOutlined aria-hidden /> : <EyeInvisibleOutlined aria-hidden />
                }
                onClick={() => setShowAddress((visible) => !visible)}
              />
            </Tooltip>
          </div>
        )}
      </Card>
    </section>
  );
}
