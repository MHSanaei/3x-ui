import { useMemo, useState, type ReactElement } from 'react';
import { useTranslation } from 'react-i18next';
import { onlineStatusLabel } from './onlineStatusLabel';
import { Pagination, Popover, Switch, Tag, Tooltip, type TableColumnType } from 'antd';
import { TeamOutlined } from '@ant-design/icons';
import { useQuery, useQueryClient } from '@tanstack/react-query';

import { keys } from '@/api/queryKeys';
import { InboundBadgePageSchema } from '@/generated/zod';
import { SizeFormatter, IntlUtil, ColorUtils, HttpUtil } from '@/utils';
import { SUMMARY_REFRESH_INTERVAL_MS } from '../summaryQuery';
import { InfinityIcon } from '@/components/ui';
import TsubasaRecordedTraffic from '@/components/utility/TsubasaRecordedTraffic';
import { useDatepicker } from '@/hooks/useDatepicker';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { coerceInboundJsonField } from '@/models/dbinbound';

import { RowActionsCell } from './RowActions';
import type { InboundSortState } from './sortState';
import {
  SPEED_COLUMN_WIDTH,
  SPEED_TAG_CLASS_NAME,
  SPEED_TAG_STYLE,
} from '@/components/utility/speedTagStyle';
import { InboundSpeedTag, isActiveSpeed } from './InboundSpeedTag';
import {
  readStreamHints,
  tsubasaStatusKey,
  inboundPortLabel,
  tsubasaCarryPortLabel,
  tsubasaTransportLabel,
  networkLabel,
  networkL4,
  shadowsocksNetworkLabel,
  tunnelNetworkLabel,
  mixedNetworkLabel,
  formatHostRemarksLabel,
} from './helpers';
import type {
  ClientBadgeCategory,
  ClientCountEntry,
  DBInboundRecord,
  InboundSpeedEntry,
  RowAction,
} from './types';

function ClientBadgeEmails({ emails }: { emails: string[] }) {
  return (
    <div className="client-badge-emails">
      {emails.map((email, index) => (
        <div key={`${email}:${index}`}>{email}</div>
      ))}
    </div>
  );
}

function ClientBadgeDetails({ id, category }: { id: number; category: ClientBadgeCategory }) {
  const { t } = useTranslation();
  const [{ page, revision }, setPage] = useState({ page: 1, revision: '' });
  const details = useQuery({
    queryKey: keys.inbounds.badge(id, category, page, revision),
    queryFn: async ({ signal }) => {
      const msg = await HttpUtil.get(
        `/panel/api/inbounds/${id}/clients`,
        { category, page, ...(revision && { revision }) },
        { signal, silent: true },
      );
      if (!msg?.success) throw new Error(msg?.msg || 'Failed to fetch inbound badge');
      return InboundBadgePageSchema.parse(msg.obj);
    },
    gcTime: 0,
    refetchInterval: SUMMARY_REFRESH_INTERVAL_MS,
    refetchIntervalInBackground: false,
  });
  if (details.isPending) return <div role="status">{t('loading')}</div>;
  if (details.isError) return <div role="alert">{t('somethingWentWrong')}</div>;
  if (details.data.stale && page > 1) {
    setPage({ page: 1, revision: '' });
    return <div role="status">{t('loading')}</div>;
  }
  if (!details.data.available) return <div>{t('pages.nodes.statusValues.unknown')}</div>;
  const currentRevision = details.data.revision;
  return (
    <>
      <div className="client-badge-emails">
        {details.data.items.map((item, index) => (
          <div key={`${item.email}:${index}`} title={item.comment}>
            {item.email}
          </div>
        ))}
      </div>
      {(page > 1 || details.data.hasMore) && (
        <Pagination
          size="small"
          current={page}
          total={details.data.total}
          pageSize={details.data.pageSize}
          showSizeChanger={false}
          onChange={(next) => setPage({ page: next, revision: next === 1 ? '' : currentRevision })}
        />
      )}
    </>
  );
}

function ClientEmailBadge({
  emails,
  title,
  color,
  suffix,
  count = emails.length,
  id,
  category,
  paged,
}: {
  emails: string[];
  title: string;
  color?: string;
  suffix?: string;
  count?: number;
  id: number;
  category: ClientBadgeCategory;
  paged: boolean;
}) {
  const [open, setOpen] = useState(false);
  const queryClient = useQueryClient();
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (!next && paged) {
      void queryClient.cancelQueries({ queryKey: keys.inbounds.badgeCategory(id, category) });
    }
  };
  const badge = (
    <Tag
      color={color}
      className="client-count-tag"
      style={{ margin: 0, marginRight: 4, padding: '0 2px' }}
      role={paged && count ? 'button' : undefined}
      tabIndex={paged && count ? 0 : undefined}
      aria-expanded={paged && count ? open : undefined}
      onKeyDown={(event) => {
        if (!paged || !count || !['Enter', ' ', 'Escape'].includes(event.key)) return;
        event.preventDefault();
        changeOpen(event.key !== 'Escape' && !open);
      }}
    >
      {count}
      {suffix && ` ${suffix}`}
    </Tag>
  );
  if (paged ? count === 0 : emails.length === 0) return badge;
  return (
    <Popover
      title={title}
      trigger={paged ? 'click' : 'hover'}
      open={open}
      onOpenChange={changeOpen}
      fresh={paged}
      destroyOnHidden
      content={
        open &&
        (paged ? (
          <ClientBadgeDetails key={`${id}:${category}`} id={id} category={category} />
        ) : (
          <ClientBadgeEmails emails={emails} />
        ))
      }
    >
      {badge}
    </Popover>
  );
}

interface UseInboundColumnsParams {
  hasAnyRemark: boolean;
  hasAnySubSortIndex: boolean;
  hasActiveNode: boolean;
  nodesById: Map<number, NodeRecord>;
  hostRemarksByInboundId: Map<number, string[]>;
  clientCount: Record<number, ClientCountEntry>;
  clientCountsPending: boolean;
  inboundSpeed: Record<number, InboundSpeedEntry>;
  subEnable: boolean;
  expireDiff: number;
  trafficDiff: number;
  sortState: InboundSortState | null;
  onRowAction: (action: { key: RowAction; dbInbound: DBInboundRecord }) => void;
  onSwitchEnable: (dbInbound: DBInboundRecord, next: boolean) => void;
}

export function useInboundColumns({
  hasAnyRemark,
  hasAnySubSortIndex,
  hasActiveNode,
  nodesById,
  hostRemarksByInboundId,
  clientCount,
  clientCountsPending,
  inboundSpeed,
  subEnable,
  expireDiff,
  trafficDiff,
  sortState,
  onRowAction,
  onSwitchEnable,
}: UseInboundColumnsParams): TableColumnType<DBInboundRecord>[] {
  const { t } = useTranslation();
  const { datepicker } = useDatepicker();

  return useMemo(() => {
    const compareText = (a: string | undefined | null, b: string | undefined | null) =>
      (a || '').localeCompare(b || '', undefined, { numeric: true, sensitivity: 'base' });

    const nodeName = (record: DBInboundRecord) => {
      if (record.nodeId == null) return t('pages.inbounds.localPanel');
      return nodesById.get(record.nodeId)?.name || `node #${record.nodeId}`;
    };

    const clientTotal = (record: DBInboundRecord) =>
      clientCountsPending
        ? 0
        : ((clientCount[record.id] || fallbackClientCount(record))?.clients ?? 0);

    const speedTotal = (record: DBInboundRecord) => {
      const speed = inboundSpeed[record.id];
      return speed ? speed.up + speed.down : 0;
    };

    const expirySortValue = (record: DBInboundRecord) =>
      record.expiryTime > 0 ? record.expiryTime : Number.MAX_SAFE_INTEGER;

    const fallbackClientCount = (record: DBInboundRecord): ClientCountEntry | null => {
      const settings = coerceInboundJsonField(record.settings) as {
        clients?: { email?: string; enable?: boolean }[];
      };
      const clients = Array.isArray(settings.clients) ? settings.clients : [];
      if (clients.length === 0) return null;
      const active = clients
        .filter((client) => client.email && client.enable !== false)
        .map((client) => client.email!);
      const deactive = clients
        .filter((client) => client.email && client.enable === false)
        .map((client) => client.email!);
      return {
        clients: clients.length,
        active,
        deactive,
        depleted: [],
        expiring: [],
        online: [],
      };
    };

    const cols: TableColumnType<DBInboundRecord>[] = [
      {
        title: 'ID',
        dataIndex: 'id',
        key: 'id',
        align: 'right',
        width: 60,
        sorter: (a, b) => a.id - b.id,
      },
      {
        title: t('pages.inbounds.operate'),
        key: 'action',
        align: 'center',
        width: 70,
        render: (_, record) => (
          <RowActionsCell
            record={record}
            subEnable={subEnable}
            canMove={nodesById.size > 0}
            hasClients={(clientCount[record.id]?.clients || 0) > 0}
            onClick={(key) => onRowAction({ key, dbInbound: record })}
          />
        ),
      },
      {
        title: t('pages.inbounds.enable'),
        key: 'enable',
        align: 'center',
        width: 80,
        render: (_, record) => (
          <Switch
            aria-label={t('pages.inbounds.enable')}
            checked={record.enable}
            onChange={(next) => onSwitchEnable(record, next)}
          />
        ),
      },
    ];

    if (hasAnyRemark) {
      cols.push({
        title: t('pages.inbounds.remark'),
        dataIndex: 'remark',
        key: 'remark',
        align: 'center',
        width: 140,
        sorter: (a, b) => compareText(a.remark, b.remark),
        render: (_, record) => {
          const hostRemarks = hostRemarksByInboundId.get(record.id) ?? [];
          if (hostRemarks.length === 0) {
            return record.remark || null;
          }
          const { display, full } = formatHostRemarksLabel(hostRemarks);
          return (
            <div className="inbound-remark-cell">
              <div className="inbound-remark">{record.remark}</div>
              <Tooltip title={full}>
                <div className="inbound-host-remarks">({display})</div>
              </Tooltip>
            </div>
          );
        },
      });
    }

    if (hasActiveNode) {
      cols.push({
        title: t('pages.inbounds.node'),
        key: 'node',
        align: 'center',
        width: 130,
        sorter: (a, b) => compareText(nodeName(a), nodeName(b)),
        render: (_, record) => {
          if (record.nodeId == null) {
            return <Tag color="default">{t('pages.inbounds.localPanel')}</Tag>;
          }
          const node = nodesById.get(record.nodeId);
          if (!node) {
            return <Tag color="orange">node #{record.nodeId}</Tag>;
          }
          return <Tag color={node.status === 'online' ? 'blue' : 'red'}>{node.name}</Tag>;
        },
      });
    }

    if (hasAnySubSortIndex) {
      cols.push({
        title: (
          <Tooltip title={t('pages.inbounds.form.subSortIndex')}>
            {t('pages.inbounds.subSortIndex')}
          </Tooltip>
        ),
        dataIndex: 'subSortIndex',
        key: 'subSortIndex',
        align: 'right',
        width: 90,
        sorter: (a, b) => (a.subSortIndex ?? 1) - (b.subSortIndex ?? 1),
      });
    }

    cols.push(
      {
        title: t('pages.inbounds.port'),
        dataIndex: 'port',
        key: 'port',
        align: 'center',
        width: 80,
        sorter: (a, b) => a.port - b.port,
        render: (_, record) => {
          const carry = tsubasaCarryPortLabel(record);
          return carry ? (
            <div>
              <div>{inboundPortLabel(record)}</div>
              <Tooltip title={t('pages.inbounds.tsubasa.carryConfiguredHelp')}>
                <div>
                  {t('pages.inbounds.tsubasa.carryConfigured')}: {carry}
                </div>
              </Tooltip>
            </div>
          ) : (
            inboundPortLabel(record)
          );
        },
      },
      {
        title: t('pages.inbounds.protocol'),
        key: 'protocol',
        align: 'left',
        width: 190,
        sorter: (a, b) => compareText(a.protocol, b.protocol),
        render: (_, record) => {
          const tags: ReactElement[] = [
            <Tag key="p" color="purple">
              {record.protocol}
            </Tag>,
          ];
          if (record.isWireguard || record.isAmneziawg || record.isHysteria || record.isTuic) {
            tags.push(
              <Tag key="n" color="green">
                UDP
              </Tag>,
            );
          } else if (record.protocol === 'tsubasa') {
            tags.push(
              <Tag key="n" title={t('pages.inbounds.tsubasa.configuredTransport')}>
                {tsubasaTransportLabel(record.settings)}
              </Tag>,
            );
          } else if (record.isSS) {
            const stream = readStreamHints(record.streamSettings);
            tags.push(
              <Tag key="n" color="green">
                {shadowsocksNetworkLabel(record.settings)}
              </Tag>,
            );
            if (stream.isTls)
              tags.push(
                <Tag key="tls" color="blue">
                  TLS
                </Tag>,
              );
          } else if (record.isTunnel) {
            tags.push(
              <Tag key="n" color="green">
                {tunnelNetworkLabel(record.settings)}
              </Tag>,
            );
          } else if (record.isMixed || record.isHTTP) {
            if (record.isMixed)
              tags.push(
                <Tag key="n" color="green">
                  {mixedNetworkLabel(record.settings)}
                </Tag>,
              );
            if (readStreamHints(record.streamSettings).isTls)
              tags.push(
                <Tag key="tls" color="blue">
                  TLS
                </Tag>,
              );
          } else if (record.isVMess || record.isVLess || record.isTrojan) {
            const stream = readStreamHints(record.streamSettings);
            tags.push(
              <Tag key="n" color="green">
                {networkLabel(stream.network)}
              </Tag>,
            );
            const l4 = networkL4(stream.network);
            if (l4)
              tags.push(
                <Tag key="l4" color="green">
                  {l4}
                </Tag>,
              );
            if (stream.isTls)
              tags.push(
                <Tag key="tls" color="blue">
                  TLS
                </Tag>,
              );
            if (stream.isReality)
              tags.push(
                <Tag key="reality" color="blue">
                  Reality
                </Tag>,
              );
          }
          if (record.protocol === 'tsubasa') {
            tags.push(
              <Tag key="core" color={record.tsubasaRunning ? 'green' : 'default'}>
                {t(tsubasaStatusKey(record))}
              </Tag>,
            );
          }
          return <div className="protocol-tags">{tags}</div>;
        },
      },
      {
        title: t('clients'),
        key: 'clients',
        align: 'left',
        width: 200,
        sorter: (a, b) => clientTotal(a) - clientTotal(b),
        render: (_, record) => {
          if (clientCountsPending) return t('loading');
          const cc = clientCount[record.id] || fallbackClientCount(record);
          if (!cc) return null;
          const onlineScope =
            cc.onlineAttribution === 'node' ? `(${t('pages.inbounds.node')})` : undefined;
          const disabled = cc.summary?.disabled ?? cc.deactive.length;
          const depleted = cc.summary?.depleted ?? cc.depleted.length;
          const online = (cc.summary ? cc.onlineTotal : cc.online.length) ?? 0;
          return (
            <>
              <Tag
                className="client-count-tag"
                style={{ margin: 0, marginRight: 4, padding: '0 2px' }}
              >
                <TeamOutlined aria-hidden /> {cc.clients}
              </Tag>
              <ClientEmailBadge
                id={record.id}
                category="active"
                paged={!!cc.summary}
                count={cc.summary?.active}
                emails={cc.active}
                color="green"
                title={t('subscription.active')}
              />
              {disabled > 0 && (
                <ClientEmailBadge
                  id={record.id}
                  category="disabled"
                  paged={!!cc.summary}
                  count={disabled}
                  emails={cc.deactive}
                  title={t('disabled')}
                />
              )}
              {depleted > 0 && (
                <ClientEmailBadge
                  id={record.id}
                  category="depleted"
                  paged={!!cc.summary}
                  count={depleted}
                  emails={cc.depleted}
                  color="red"
                  title={t('depleted')}
                />
              )}
              {record.protocol !== 'tsubasa' && cc.onlineAttribution && online === 0 && (
                <Tag className="client-count-tag" style={{ margin: 0, padding: '0 2px' }}>
                  {t('online')}: {onlineStatusLabel(cc, t)}
                </Tag>
              )}
              {record.protocol !== 'tsubasa' && online > 0 && (
                <ClientEmailBadge
                  id={record.id}
                  category="online"
                  paged={!!cc.summary}
                  count={online}
                  emails={cc.online}
                  color="blue"
                  title={`${t('online')}${onlineScope ? ` ${onlineScope}` : ''}`}
                  suffix={onlineScope}
                />
              )}
            </>
          );
        },
      },
      {
        title: t('pages.inbounds.traffic'),
        key: 'traffic',
        align: 'center',
        width: 140,
        sorter: (a, b) => a.up + a.down - (b.up + b.down),
        render: (_, record) =>
          record.protocol === 'tsubasa' ? (
            <TsubasaRecordedTraffic up={record.up} down={record.down} cap={record.total} />
          ) : (
            <Popover
              content={
                <table cellPadding={2}>
                  <tbody>
                    <tr>
                      <td>↑ {SizeFormatter.sizeFormat(record.up)}</td>
                      <td>↓ {SizeFormatter.sizeFormat(record.down)}</td>
                    </tr>
                    {record.total > 0 && record.up + record.down < record.total && (
                      <tr>
                        <td>{t('remained')}</td>
                        <td>{SizeFormatter.sizeFormat(record.total - record.up - record.down)}</td>
                      </tr>
                    )}
                  </tbody>
                </table>
              }
            >
              <Tag
                color={ColorUtils.usageColor(record.up + record.down, trafficDiff, record.total)}
              >
                {SizeFormatter.sizeFormat(record.up + record.down)} /{' '}
                {record.total > 0 ? SizeFormatter.sizeFormat(record.total) : <InfinityIcon />}
              </Tag>
            </Popover>
          ),
      },
      {
        title: t('pages.inbounds.speed'),
        key: 'speed',
        align: 'center',
        width: SPEED_COLUMN_WIDTH,
        sorter: (a, b) => speedTotal(a) - speedTotal(b),
        render: (_, record) => {
          const speed = inboundSpeed[record.id];
          if (record.protocol === 'tsubasa' || !isActiveSpeed(speed)) {
            return (
              <Tag color="default" className={SPEED_TAG_CLASS_NAME} style={SPEED_TAG_STYLE}>
                —
              </Tag>
            );
          }
          return <InboundSpeedTag speed={speed} withTooltip tableCell />;
        },
      },
      {
        title: t('pages.inbounds.expireDate'),
        key: 'expiryTime',
        align: 'center',
        width: 100,
        sorter: (a, b) => expirySortValue(a) - expirySortValue(b),
        render: (_, record) => {
          if (record.expiryTime > 0) {
            return (
              <Popover content={IntlUtil.formatDate(record.expiryTime, datepicker)}>
                <Tag
                  color={ColorUtils.usageColor(Date.now(), expireDiff, record._expiryTime)}
                  style={{ minWidth: 50 }}
                >
                  {IntlUtil.formatRelativeTime(record.expiryTime)}
                </Tag>
              </Popover>
            );
          }
          return (
            <Tag color="purple">
              <InfinityIcon />
            </Tag>
          );
        },
      },
    );

    // Controlled sortOrder lets the page restore a saved sort. A saved key whose
    // column is not shown (e.g. node with no nodes) simply matches nothing.
    return cols.map((col) =>
      col.sorter
        ? {
            ...col,
            sortOrder: sortState && sortState.columnKey === col.key ? sortState.order : null,
          }
        : col,
    );
  }, [
    t,
    hasAnyRemark,
    hasAnySubSortIndex,
    hasActiveNode,
    nodesById,
    hostRemarksByInboundId,
    clientCount,
    clientCountsPending,
    inboundSpeed,
    subEnable,
    expireDiff,
    trafficDiff,
    datepicker,
    sortState,
    onRowAction,
    onSwitchEnable,
  ]);
}
