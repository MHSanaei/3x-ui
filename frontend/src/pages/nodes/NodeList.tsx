import { useId, useMemo, useState, type ReactNode, type TdHTMLAttributes } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Badge,
  Button,
  Card,
  Checkbox,
  ConfigProvider,
  Descriptions,
  Dropdown,
  Input,
  Select,
  Switch,
  Table,
  Tag,
  Tooltip,
} from 'antd';
import type { BadgeProps, ThemeConfig } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  ApartmentOutlined,
  CheckSquareOutlined,
  ClockCircleOutlined,
  CloudDownloadOutlined,
  ClusterOutlined,
  DeleteOutlined,
  EditOutlined,
  ExclamationCircleOutlined,
  EyeInvisibleOutlined,
  EyeOutlined,
  InfoCircleOutlined,
  LineChartOutlined,
  MinusSquareOutlined,
  SearchOutlined,
  MoreOutlined,
  PlusOutlined,
  ReloadOutlined,
  NodeIndexOutlined,
  SafetyCertificateOutlined,
  TeamOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';

import NodeHistoryModal from './NodeHistoryModal';
import { NetworkSpeedValues } from './NodeNetworkSpeed';
import { liveTelemetry, useTelemetryClock } from './fleetTelemetry';
import { routingRefusalText } from './sharedRouting';
import type { NodeTelemetry } from '@/generated/types';
import { SizeFormatter } from '@/utils';
import { transferDefaults } from '@/schemas/node';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { isPanelUpdateAvailable } from '@/lib/panel-version';
import './NodeList.css';

interface NodeListProps {
  nodes: NodeRecord[];
  nodesUpdatedAt?: number;
  loading?: boolean;
  latestVersion?: string;
  selectedIds: number[];
  onSelectionChange: (ids: number[]) => void;
  onAdd: () => void;
  onMtls: () => void;
  onRouting?: () => void;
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

// True when the panel is online but Xray reports error/stop, or keeps serving
// the old config because the new one was rejected.
function hasXrayProblem(status?: string, xrayState?: string, xrayError?: string): boolean {
  if (status !== 'online') return false;
  const xs = (xrayState || '').toLowerCase().trim();
  return xs === 'error' || xs === 'stop' || (xs === 'running' && !!xrayError?.trim());
}

// Frozen errors of a disabled row are excluded from problem display: heartbeat stops
// probing it. Otherwise both errors join with " · "; icon color prefers the probe error.
function statusIssue(
  status: string | undefined,
  record: Pick<NodeRecord, 'xrayState' | 'xrayError' | 'lastError'>,
) {
  if (status === 'disabled') return { tip: '', iconColor: 'var(--ant-color-warning)' };
  const xrayTip = hasXrayProblem(status, record.xrayState, record.xrayError)
    ? record.xrayError || ''
    : '';
  const tip = [record.lastError, xrayTip].filter(Boolean).join(' · ');
  const iconColor = !record.lastError && xrayTip ? XRAY_ERROR_COLOR : 'var(--ant-color-warning)';
  return { tip, iconColor };
}

function StatusDot({ status, xrayState, xrayError }: HealthProps) {
  if (status === 'online') {
    return hasXrayProblem(status, xrayState, xrayError) ? (
      <span className="xray-error-dot" />
    ) : (
      <span className="online-dot" />
    );
  }
  return <Badge status={badgeStatus(status)} />;
}

function StatusLabel({ status, xrayState, xrayError }: HealthProps) {
  const { t } = useTranslation();
  if (status === 'online') {
    const xs = (xrayState || '').toLowerCase().trim();
    if (hasXrayProblem(status, xs, xrayError)) {
      const detail =
        xs === 'stop'
          ? t('pages.nodes.statusValues.xrayStopped')
          : t('pages.nodes.statusValues.xrayError');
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

// Keep the formatters (and the columns that use them) stable between heartbeats.
function useNodeTimes() {
  const { t, i18n } = useTranslation();
  return useMemo(() => {
    const unit = (unit: Intl.NumberFormatOptions['unit']) =>
      new Intl.NumberFormat(i18n.language, { style: 'unit', unit, unitDisplay: 'narrow' }).format;
    const day = unit('day');
    const hour = unit('hour');
    const minute = unit('minute');
    const second = unit('second');

    function duration(secs: number, withRemainder: boolean): string {
      const days = Math.floor(secs / 86400);
      const hours = Math.floor(secs / 3600);
      const mins = Math.floor(secs / 60);
      if (days) return withRemainder ? `${day(days)} ${hour(hours % 24)}` : day(days);
      if (hours) return withRemainder ? `${hour(hours)} ${minute(mins % 60)}` : hour(hours);
      return mins ? minute(mins) : second(Math.floor(secs));
    }

    return {
      formatUptime: (secs?: number | null) =>
        secs == null || !Number.isFinite(secs) || secs < 0 ? '—' : duration(secs, true),
      relativeTime: (unixSeconds?: number) => {
        if (!unixSeconds) return t('pages.nodes.never');
        const diffSec = Math.max(0, Math.floor(Date.now() / 1000 - unixSeconds));
        return diffSec < 5 ? t('pages.nodes.justNow') : duration(diffSec, false);
      },
    };
  }, [i18n.language, t]);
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

interface NodeRow {
  key: string | number;
  node: NodeRecord;
  telemetry?: NodeTelemetry;
}

type StatusFields = Pick<NodeRecord, 'status' | 'xrayState' | 'xrayError' | 'enable'>;

function effectiveStatus(node: StatusFields) {
  return node.enable === false && node.status !== 'offline' ? 'disabled' : node.status;
}

function StatusText({ node }: { node: StatusFields }) {
  const { t } = useTranslation();
  const status = effectiveStatus(node);
  return (
    <>
      <StatusDot status={status} xrayState={node.xrayState} xrayError={node.xrayError} />
      {status === 'disabled' ? (
        t('disabled')
      ) : (
        <StatusLabel status={status} xrayState={node.xrayState} xrayError={node.xrayError} />
      )}
    </>
  );
}

function HealthStatus({
  node,
  relativeTime,
}: {
  node: Pick<
    NodeRecord,
    | 'status'
    | 'xrayState'
    | 'xrayVersion'
    | 'xrayError'
    | 'transitive'
    | 'enable'
    | 'lastError'
    | 'lastHeartbeat'
    | 'latencyMs'
  >;
  relativeTime: (ts?: number) => string;
}) {
  const { t } = useTranslation();
  const status = effectiveStatus(node);
  const { tip, iconColor } = statusIssue(status, node);
  return (
    <Tooltip
      trigger={['hover', 'focus', 'click']}
      title={
        <div className="node-status-tooltip">
          <h3>{t('pages.nodes.fleet.connectionDetails')}</h3>
          {!node.transitive && (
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
          {status === 'online' && node.xrayVersion && (
            <div>
              {t('pages.nodes.xrayVersion')} · {node.xrayVersion}
            </div>
          )}
          {status === 'online' && node.xrayState && (
            <div>
              {t('pages.index.xrayStatus')} · {node.xrayState}
            </div>
          )}
          {tip && <div>{tip}</div>}
        </div>
      }
    >
      <button
        type="button"
        className={
          'node-status-button' +
          (status === 'online' && !hasXrayProblem(status, node.xrayState, node.xrayError)
            ? ' node-status-healthy'
            : '')
        }
        data-status={status}
        aria-label={
          status === 'online' && !hasXrayProblem(status, node.xrayState, node.xrayError)
            ? t('pages.nodes.statusValues.online')
            : undefined
        }
      >
        <StatusText node={node} />
        {tip ? (
          <ExclamationCircleOutlined style={{ color: iconColor }} aria-label={tip} />
        ) : (
          <InfoCircleOutlined className="node-status-info" aria-hidden />
        )}
      </button>
    </Tooltip>
  );
}

type ConfigStatusFields = Pick<
  NodeRecord,
  'status' | 'enable' | 'transitive' | 'xrayState' | 'xrayError' | 'configDirty'
>;

type ConfigStatusDetail =
  | { kind: 'key'; key: string; suffix?: string }
  | { kind: 'reason'; value: string };

interface ConfigStatusDerivation {
  labelKey: string;
  color: string | undefined;
  details: ConfigStatusDetail[];
  showSimultaneousPendingTag: boolean;
}

// One derivation feeds every render fact; paused/report outrank pending.
// Transitive nodes never own a queue fact, so pending/clear stay direct-only.
function deriveConfigStatus(node: ConfigStatusFields): ConfigStatusDerivation {
  const status = effectiveStatus(node);
  const xs = (node.xrayState || '').toLowerCase().trim();
  const reason = (node.xrayError || '').trim();
  const hasReport = status === 'online' && xs === 'running' && !!reason;
  const notOnlineTipKey =
    status === 'disabled'
      ? 'pages.nodes.configState.disabledTip'
      : status === 'offline'
        ? 'pages.nodes.configState.offlineTip'
        : 'pages.nodes.configState.noStateTip';
  const stoppedDetail: ConfigStatusDetail = {
    kind: 'key',
    key: 'pages.nodes.statusValues.xrayStopped',
    suffix: '.',
  };
  const unknown = 'pages.nodes.statusValues.unknown';

  if (!node.transitive && node.enable === false && node.configDirty) {
    return {
      labelKey: 'pages.nodes.configSyncPaused',
      color: undefined,
      details: [{ kind: 'key', key: 'pages.nodes.configState.pendingTip' }],
      showSimultaneousPendingTag: false,
    };
  }
  if (hasReport) {
    const details: ConfigStatusDetail[] = [{ kind: 'reason', value: reason }];
    if (node.transitive) {
      details.push({ kind: 'key', key: 'pages.nodes.configState.subNodeTip' });
    } else if (node.configDirty) {
      details.push({ kind: 'key', key: 'pages.nodes.configState.pendingTip' });
    }
    return {
      labelKey: 'pages.nodes.configState.xrayReport',
      color: 'error',
      details,
      showSimultaneousPendingTag: !node.transitive && node.enable !== false && !!node.configDirty,
    };
  }
  if (!node.transitive && node.configDirty) {
    return {
      labelKey: 'pages.nodes.configSyncPending',
      color: 'warning',
      details: [{ kind: 'key', key: 'pages.nodes.configState.pendingTip' }],
      showSimultaneousPendingTag: false,
    };
  }
  if (status !== 'online') {
    return {
      labelKey: unknown,
      color: undefined,
      details: [{ kind: 'key', key: notOnlineTipKey }],
      showSimultaneousPendingTag: false,
    };
  }
  if (xs === 'stop') {
    return {
      labelKey: unknown,
      color: undefined,
      details: [stoppedDetail],
      showSimultaneousPendingTag: false,
    };
  }
  if (node.transitive) {
    return {
      labelKey: unknown,
      color: undefined,
      details: [{ kind: 'key', key: 'pages.nodes.configState.subNodeTip' }],
      showSimultaneousPendingTag: false,
    };
  }
  if (node.configDirty === false) {
    return {
      labelKey: 'pages.nodes.configState.masterSyncClear',
      color: undefined,
      details: [{ kind: 'key', key: 'pages.nodes.configState.masterSyncClearTip' }],
      showSimultaneousPendingTag: false,
    };
  }
  return {
    labelKey: unknown,
    color: undefined,
    details: [
      {
        kind: 'key',
        key: xs ? 'pages.nodes.configState.noSyncStateTip' : 'pages.nodes.configState.noStateTip',
      },
    ],
    showSimultaneousPendingTag: false,
  };
}

function ConfigStatus({ node }: { node: ConfigStatusFields }) {
  const { t } = useTranslation();
  const descriptionId = useId();
  const [tooltipOpen, setTooltipOpen] = useState(false);
  const derivation = deriveConfigStatus(node);
  const label = t(derivation.labelKey);
  const details = derivation.details.map((detail) =>
    detail.kind === 'reason' ? detail.value : `${t(detail.key)}${detail.suffix ?? ''}`,
  );

  return (
    <div className="node-config-status">
      <span id={descriptionId} hidden>
        {details.join(' ')}
      </span>
      <Tooltip
        id={`${descriptionId}-tooltip`}
        trigger={['hover', 'focus', 'click']}
        open={tooltipOpen}
        onOpenChange={setTooltipOpen}
        title={
          <div>
            {details.map((detail) => (
              <div key={detail}>{detail}</div>
            ))}
          </div>
        }
      >
        <Tag
          color={derivation.color}
          tabIndex={0}
          role="img"
          aria-label={label}
          aria-describedby={tooltipOpen ? undefined : descriptionId}
        >
          {label}
        </Tag>
      </Tooltip>
      {derivation.showSimultaneousPendingTag && (
        <Tag color="warning">{t('pages.nodes.configSyncPending')}</Tag>
      )}
    </div>
  );
}

const checkColors = {
  healthy: 'success',
  failed: 'error',
  pending: 'warning',
  unknown: 'default',
  disabled: 'default',
} as const;

const transferReasons = ['timeout', 'connection', 'partial', 'response', 'tester', 'route'];

function TrafficStatus({ node }: { node: NodeRecord }) {
  const { t, i18n } = useTranslation();
  if (node.transitive) return null;
  const disabled = !node.trafficCheckInterval || !node.enable;
  const tag = disabled ? undefined : node.trafficProbeTag;
  const check =
    node.status === 'online' && tag && node.trafficCheck?.tag === tag
      ? node.trafficCheck
      : undefined;
  const status = check?.status;
  const reason = check?.reason;
  const httpStatus = check?.httpStatus;
  const state = disabled
    ? 'disabled'
    : status === 'healthy' || status === 'failed' || status === 'pending'
      ? status
      : 'unknown';
  const labels = {
    healthy: t('pages.nodes.trafficMonitor.healthy'),
    failed: t('pages.nodes.trafficMonitor.failed'),
    pending: t('pages.nodes.trafficMonitor.pending'),
    unknown: t('pages.nodes.statusValues.unknown'),
    disabled: t('pages.nodes.trafficMonitor.off'),
  };
  const title = t('pages.nodes.trafficMonitor.title');
  const time = (unix?: number) =>
    unix ? new Date(unix * 1000).toLocaleString(i18n.language) : t('pages.nodes.never');
  const dot = (key: keyof typeof labels) => <Badge status={checkColors[key]} />;
  return (
    <Tooltip
      trigger={['hover', 'focus']}
      styles={{ root: { maxWidth: 'min(360px, calc(100vw - 24px))' } }}
      title={() => (
        <div className="node-status-tooltip node-traffic-tooltip">
          <h3>
            {title}
            {tag && (
              <>
                {' '}
                · <bdi>{tag}</bdi>
              </>
            )}
          </h3>
          {reason && transferReasons.includes(reason) && (
            <div>
              <strong>{t(`pages.nodes.trafficMonitor.reasons.${reason}`)}</strong>
            </div>
          )}
          {!!httpStatus && (
            <div>
              <strong>
                {t('pages.nodes.trafficMonitor.reasons.http', { status: httpStatus })}
              </strong>
            </div>
          )}
          <div>{t('pages.nodes.trafficMonitor.method')}</div>
          {(['healthy', 'failed', 'pending', 'unknown', 'disabled'] as const).map((key) => (
            <div key={key}>
              {dot(key)} <strong>{labels[key]}</strong> ·{' '}
              {t(`pages.nodes.trafficMonitor.${key}Tip`)}
            </div>
          ))}
          {!disabled && (
            <dl>
              <div>
                <dt>{t('pages.nodes.trafficMonitor.interval')}</dt>
                <dd>{node.trafficCheckInterval}</dd>
              </div>
              {state !== 'unknown' && check && (
                <>
                  <div>
                    <dt>{t('pages.nodes.trafficMonitor.failures')}</dt>
                    <dd>
                      {check.failures ?? 0} /{' '}
                      {node.trafficFailureThreshold || transferDefaults.trafficFailureThreshold}
                    </dd>
                  </div>
                  <div>
                    <dt>{t('pages.nodes.trafficMonitor.lastSuccess')}</dt>
                    <dd>{time(check.lastSuccess)}</dd>
                  </div>
                  <div>
                    <dt>{t('pages.nodes.trafficMonitor.lastCheck')}</dt>
                    <dd>{time(check.lastCheck)}</dd>
                  </div>
                </>
              )}
            </dl>
          )}
        </div>
      )}
    >
      <button
        type="button"
        className={'node-status-button node-traffic-status node-status-' + state}
        onClick={(event) => event.currentTarget.focus()}
        aria-label={title + ' · ' + labels[state]}
      >
        {dot(state)}
        {labels[state]}
        <InfoCircleOutlined className="node-status-info" aria-hidden />
      </button>
    </Tooltip>
  );
}

function CpuCell({ sample }: { sample?: NodeTelemetry }) {
  const { t } = useTranslation();
  return (
    <div className="node-cell-stack node-metric">
      <bdi>{formatPct(sample?.cpuPct, sample?.cpuPct != null)}</bdi>
      {sample?.logicalCores != null && (
        <small>{t('pages.nodes.fleet.logicalCores', { cores: sample.logicalCores })}</small>
      )}
    </div>
  );
}

function MemoryCell({ sample }: { sample?: NodeTelemetry }) {
  const { i18n } = useTranslation();
  const total = sample?.memTotalBytes;
  const used = sample?.memUsedBytes;
  if (used == null || total == null || total <= 0 || used > total) return '—';
  const memorySize = (value: number) => {
    if (total < SizeFormatter.ONE_GB) return SizeFormatter.sizeFormat(value);
    const useTB = total >= SizeFormatter.ONE_TB;
    return new Intl.NumberFormat(i18n.language, {
      maximumFractionDigits: 1,
      style: 'unit',
      unit: useTB ? 'terabyte' : 'gigabyte',
      unitDisplay: 'short',
    }).format(value / (useTB ? SizeFormatter.ONE_TB : SizeFormatter.ONE_GB));
  };
  return (
    <div className="node-cell-stack node-metric">
      <bdi>{formatPct((100 * used) / total)}</bdi>
      <small>
        <bdi>
          {memorySize(used)} / {memorySize(total)}
        </bdi>
      </small>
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

const canSelect = (row: NodeRow) => !row.node.transitive && isUpdateEligible(row.node);

// Fifteen content-sized columns have to fit beside the pinned sidebar at 1920px in every platform
// font, so each cell gives up 2px a side: the one-line configuration badge (#7717) took the slack.
const NODE_TABLE_THEME: ThemeConfig = { components: { Table: { cellPaddingInlineSM: 6 } } };

const managedNode = (row: NodeRow) => (row.node.transitive ? undefined : row.node);

// The stacked narrow layout prints each cell's column title from this attribute.
type LabelledCell = TdHTMLAttributes<HTMLTableCellElement> & { 'data-label': string };

export default function NodeList({
  nodes,
  nodesUpdatedAt,
  loading = false,
  latestVersion = '',
  selectedIds,
  onSelectionChange,
  onAdd,
  onMtls,
  onRouting,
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
  const { formatUptime, relativeTime } = useNodeTimes();
  const [search, setSearch] = useState('');
  const [filter, setFilter] = useState('all');
  const [historyId, setHistoryId] = useState<number>();
  const [showAddress, setShowAddress] = useState(false);
  const hasNodes = nodes.length > 0;
  const showTrafficStatus = nodes.some((node) => !node.transitive && node.trafficCheckInterval);
  const samples = useMemo(() => nodes.map((node) => node.telemetry), [nodes]);
  const now = useTelemetryClock(samples, nodesUpdatedAt);

  const rows = useMemo<NodeRow[]>(() => {
    const all = nodes.map((node): NodeRow => ({
      key: node.transitive ? 't-' + node.guid : node.id,
      node,
      telemetry: liveTelemetry(node, now, nodesUpdatedAt),
    }));
    const results: NodeRow[] = [];
    const word = search.trim().toLocaleLowerCase();
    const visible = all.filter(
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
  }, [nodes, nodesUpdatedAt, now, search, filter, showAddress]);

  const nameByGuid = useMemo(
    () =>
      new Map(nodes.filter((n) => n.guid && !n.transitive).map((n) => [n.guid, n.name || n.guid])),
    [nodes],
  );

  // One node needs no bulk selection: its row already has the update action.
  const selectable = useMemo(() => nodes.filter((node) => !node.transitive).length > 1, [nodes]);
  const selectableIds = useMemo(() => rows.filter(canSelect).map((row) => row.node.id), [rows]);
  const allSelected =
    selectableIds.length > 0 && selectableIds.every((id) => selectedIds.includes(id));
  const toggleAll = () =>
    onSelectionChange(
      allSelected
        ? selectedIds.filter((id) => !selectableIds.includes(id))
        : [...new Set([...selectedIds, ...selectableIds])],
    );

  const table = useMemo(() => {
    const nf = new Intl.NumberFormat(i18n.language);
    const labelled = (title: string) => (): LabelledCell => ({ 'data-label': title });
    const rowName = (row: NodeRow) => row.node.name || t('pages.nodes.statusValues.unknown');
    const actionsTitle = t('pages.nodes.actions');

    const columns: ColumnsType<NodeRow> = [
      {
        key: 'actions',
        title: actionsTitle,
        render: (_value, row) => {
          const managed = managedNode(row);
          if (managed) {
            return (
              <div className="node-actions">
                <RowAction
                  label={t('pages.nodes.fleet.history')}
                  icon={<LineChartOutlined aria-hidden />}
                  onClick={() => setHistoryId(managed.id)}
                />
                {selectable && (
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
                )}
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
        render: (_value, row) => (
          <div className="node-name">
            <span title={row.node.name}>{rowName(row)}</span>
            <small title={row.node.remark}>{row.node.remark}</small>
            {row.node.routingError && (
              <Tooltip title={routingRefusalText(row.node.routingError, t)}>
                <Tag color="red">{t('pages.nodes.routing.refused')}</Tag>
              </Tooltip>
            )}
          </div>
        ),
      },
      {
        key: 'address',
        title: (
          <span className="node-address-heading">
            {t('pages.nodes.address')}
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
          </span>
        ),
        onCell: labelled(t('pages.nodes.address')),
        render: (_value, row) => {
          const url = panelUrl(row.node);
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
        render: (_value, row) => (
          <div className="node-cell-stack">
            <HealthStatus node={row.node} relativeTime={relativeTime} />
            {showTrafficStatus && <TrafficStatus node={row.node} />}
          </div>
        ),
      },
      {
        key: 'config',
        title: t('pages.nodes.configState.title'),
        onCell: labelled(t('pages.nodes.configState.title')),
        render: (_value, row) => <ConfigStatus node={row.node} />,
      },
      {
        key: 'cpu',
        title: t('pages.nodes.cpu'),
        onCell: labelled(t('pages.nodes.cpu')),
        render: (_value, row) => <CpuCell sample={row.telemetry} />,
      },
      {
        key: 'memory',
        title: t('pages.nodes.mem'),
        onCell: labelled(t('pages.nodes.mem')),
        render: (_value, row) => <MemoryCell sample={row.telemetry} />,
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
        title: 'TCP / UDP',
        onCell: labelled('TCP / UDP'),
        render: (_value, row) => (
          <bdi className="node-metric">
            {[row.telemetry?.tcpCount, row.telemetry?.udpCount]
              .map((count) => (count == null ? '—' : nf.format(count)))
              .join(' / ')}
          </bdi>
        ),
      },
      {
        key: 'load',
        title: t('pages.nodes.fleet.load'),
        onHeaderCell: () => ({ title: t('pages.nodes.fleet.loadWindow') }),
        onCell: labelled(t('pages.nodes.fleet.load')),
        render: (_value, row) => (
          <bdi className="node-metric">
            {[row.telemetry?.load1, row.telemetry?.load5, row.telemetry?.load15]
              .map((load) => load?.toFixed(2) ?? '—')
              .join(' / ')}
          </bdi>
        ),
      },
      {
        key: 'xray',
        title: t('pages.nodes.xrayVersion'),
        onCell: labelled(t('pages.nodes.xrayVersion')),
        render: (_value, row) => <bdi>{row.node.xrayVersion || '—'}</bdi>,
      },
      {
        key: 'panel',
        title: t('pages.nodes.panelVersion'),
        onCell: labelled(t('pages.nodes.panelVersion')),
        render: (_value, row) => {
          const managed = managedNode(row);
          return (
            <span className="node-panel-line">
              <bdi>{row.node.panelVersion || '—'}</bdi>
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
          );
        },
      },
      {
        key: 'uptime',
        title: t('pages.nodes.uptime'),
        onCell: labelled(t('pages.nodes.uptime')),
        render: (_value, row) => <bdi>{formatUptime(row.telemetry?.uptimeSecs)}</bdi>,
      },
      {
        key: 'clients',
        title: t('clients'),
        onCell: labelled(t('clients')),
        render: (_value, row) => <ClientCounts counts={row.node} />,
      },
    ];

    return (
      <ConfigProvider theme={NODE_TABLE_THEME}>
        <Table<NodeRow>
          className="nodes-table"
          rowKey="key"
          size="small"
          pagination={false}
          columns={columns}
          dataSource={rows}
          locale={{
            emptyText: (
              <div className="card-empty">
                <ClusterOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
                <div>{t('noData')}</div>
              </div>
            ),
          }}
        />
      </ConfigProvider>
    );
  }, [
    formatUptime,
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
    relativeTime,
    restartingIds,
    rows,
    selectable,
    selectedIds,
    showAddress,
    showTrafficStatus,
    t,
  ]);

  const historyNode = nodes.find((node) => node.id === historyId && !node.transitive);
  const filterOptions = [
    { value: 'all', label: t('pages.nodes.fleet.allStatuses') },
    { value: 'online', label: t('pages.nodes.statusValues.online') },
    { value: 'offline', label: t('pages.nodes.statusValues.offline') },
    { value: 'disabled', label: t('disabled') },
    { value: 'unknown', label: t('pages.nodes.statusValues.unknown') },
  ];

  const toolbar = (
    <div className="card-toolbar">
      <Button type="primary" icon={<PlusOutlined aria-hidden />} onClick={onAdd}>
        {t('pages.nodes.addNode')}
      </Button>
      <Button icon={<SafetyCertificateOutlined aria-hidden />} onClick={onMtls}>
        {t('pages.nodes.mtls.title')}
      </Button>
      {hasNodes && onRouting && (
        <Button icon={<NodeIndexOutlined aria-hidden />} onClick={onRouting}>
          {t('pages.nodes.routing.title')}
        </Button>
      )}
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
          {selectable && selectableIds.length > 0 && (
            <Button
              icon={
                allSelected ? (
                  <MinusSquareOutlined aria-hidden />
                ) : (
                  <CheckSquareOutlined aria-hidden />
                )
              }
              onClick={toggleAll}
            >
              {allSelected
                ? t('pages.inbounds.attachClearSelection')
                : t('pages.clients.selectAll')}
            </Button>
          )}
          {selectedIds.length > 0 && (
            <Button icon={<CloudDownloadOutlined aria-hidden />} onClick={onUpdateSelected}>
              {t('pages.nodes.updateSelected', { count: selectedIds.length })}
            </Button>
          )}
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
      </Card>
      <NodeHistoryModal
        node={historyNode}
        onClose={() => setHistoryId(undefined)}
        summary={
          historyNode && (
            <Descriptions
              size="small"
              className="node-history-summary"
              column={{ xs: 2, sm: 3, md: 5 }}
              items={[
                {
                  key: 'status',
                  label: t('pages.nodes.status'),
                  children: (
                    <span className="node-status-text">
                      <StatusText node={historyNode} />
                    </span>
                  ),
                },
                {
                  key: 'latency',
                  label: t('pages.nodes.latency'),
                  children: historyNode.latencyMs ? historyNode.latencyMs + ' ms' : '—',
                },
                {
                  key: 'heartbeat',
                  label: t('pages.nodes.lastHeartbeat'),
                  children: relativeTime(historyNode.lastHeartbeat),
                },
                {
                  key: 'xray',
                  label: t('pages.nodes.xrayVersion'),
                  children: <bdi>{historyNode.xrayVersion || '—'}</bdi>,
                },
                {
                  key: 'panel',
                  label: t('pages.nodes.panelVersion'),
                  children: <bdi>{historyNode.panelVersion || '—'}</bdi>,
                },
              ]}
            />
          )
        }
      />
    </section>
  );
}
