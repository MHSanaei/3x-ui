import { useCallback, useMemo, useState, type HTMLAttributes, type Key } from 'react';
import { useLocation, useSearchParams } from 'react-router';
import { useTranslation } from 'react-i18next';
import { useQueryClient } from '@tanstack/react-query';
import {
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
  type MenuProps,
} from 'antd';
import {
  PlusOutlined,
  MenuOutlined,
  MoreOutlined,
  ExportOutlined,
  ImportOutlined,
  ReloadOutlined,
  InfoCircleOutlined,
  DeleteOutlined,
  SearchOutlined,
} from '@ant-design/icons';

import { invalidateInboundQueries } from '@/api/inboundInvalidation';
import { HttpUtil } from '@/utils';
import { activateOnKey } from '@/utils/a11y';
import { canMoveInbound } from '@/lib/xray/node-protocols';

import ResizableHeaderCell from '@/pages/clients/ResizableHeaderCell';
import { buildRowActionsMenu } from './RowActions';
import { useInboundColumns } from './useInboundColumns';
import {
  INBOUND_COLUMN_SIZING,
  MAX_INBOUND_COLUMN_WIDTH,
  useInboundColumnWidths,
  type InboundColumnKey,
} from './useInboundColumnWidths';
import { readInboundSort, writeInboundSort, type InboundSortState } from './sortState';
import { buildHostRemarksByInboundId, formatHostRemarksLabel } from './helpers';
import InboundStatsModal from './InboundStatsModal';
import type { DBInboundRecord, GeneralAction, InboundListProps, RowAction } from './types';
import './InboundList.css';

function HostRemarksSuffix({ remarks }: { remarks: string[] }) {
  if (remarks.length === 0) return null;
  const { display, full } = formatHostRemarksLabel(remarks);
  return (
    <Tooltip title={full}>
      <span className="inbound-host-remarks"> ({display})</span>
    </Tooltip>
  );
}

export default function InboundList({
  dbInbounds,
  clientCount,
  clientCountsPending,
  inboundSpeed,
  expireDiff,
  trafficDiff,
  pageSize,
  isMobile,
  subEnable,
  nodesById,
  hasActiveNode,
  hosts,
  onAddInbound,
  onGeneralAction,
  onRowAction,
  onBulkDelete,
}: InboundListProps) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [statsRecord, setStatsRecord] = useState<DBInboundRecord | null>(null);
  const [pickedRowKeys, setPickedRowKeys] = useState<number[]>([]);
  const [sortState, setSortState] = useState<InboundSortState | null>(readInboundSort);
  // Node filter (#4997): 'all' shows everything, 0 is the local-panel
  // sentinel (inbounds without a nodeId), otherwise a node id. Session-only.
  const [nodeFilter, setNodeFilter] = useState<number | 'all'>('all');
  const location = useLocation();
  const [searchParams] = useSearchParams();
  const searchParam = searchParams.get('search');
  const [searchKey, setSearchKey] = useState(() => searchParam || '');
  const [prevLocationKey, setPrevLocationKey] = useState(location.key);

  if (location.key !== prevLocationKey) {
    setPrevLocationKey(location.key);
    if (searchParam !== null) {
      setSearchKey(searchParam);
    }
  }

  const showNodeFilter = useMemo(
    () => nodesById.size > 0 || dbInbounds.some((ib) => ib.nodeId != null),
    [nodesById, dbInbounds],
  );

  const nodeFilterOptions = useMemo(
    () => [
      { value: 'all' as const, label: t('pages.clients.filters.nodes') },
      { value: 0, label: t('pages.clients.filters.localPanel') },
      ...Array.from(nodesById.values()).map((n) => ({ value: n.id, label: n.name || `#${n.id}` })),
    ],
    [nodesById, t],
  );

  const hostRemarksByInboundId = useMemo(() => buildHostRemarksByInboundId(hosts), [hosts]);

  const visibleInbounds = useMemo(() => {
    let list = dbInbounds;
    if (nodeFilter === 0) list = list.filter((ib) => ib.nodeId == null);
    else if (nodeFilter !== 'all') list = list.filter((ib) => ib.nodeId === nodeFilter);
    const q = searchKey.trim().toLowerCase();
    if (!q) return list;
    return list.filter((ib) => {
      if ((ib.remark || '').toLowerCase().includes(q)) return true;
      if (String(ib.port).includes(q)) return true;
      if ((ib.protocol || '').toLowerCase().includes(q)) return true;
      const hostRemarks = hostRemarksByInboundId.get(ib.id) ?? [];
      return hostRemarks.some((remark) => remark.toLowerCase().includes(q));
    });
  }, [dbInbounds, nodeFilter, searchKey, hostRemarksByInboundId]);

  // A picked row can be filtered out or deleted elsewhere; bulk actions reach only what is shown.
  const selectedRowKeys = useMemo(() => {
    const visible = new Set(visibleInbounds.map((ib) => ib.id));
    return pickedRowKeys.filter((id) => visible.has(id));
  }, [pickedRowKeys, visibleInbounds]);

  const onSwitchEnable = useCallback(
    async (dbInbound: DBInboundRecord, next: boolean) => {
      const formData = new FormData();
      formData.append('enable', String(next));
      const msg = await HttpUtil.post(`/panel/api/inbounds/setEnable/${dbInbound.id}`, formData);
      if (msg?.success) await invalidateInboundQueries(queryClient);
    },
    [queryClient],
  );

  const hasAnyRemark = useMemo(
    () =>
      dbInbounds.some((i) => typeof i.remark === 'string' && i.remark.trim() !== '') ||
      dbInbounds.some((i) => (hostRemarksByInboundId.get(i.id)?.length ?? 0) > 0),
    [dbInbounds, hostRemarksByInboundId],
  );

  const hasAnySubSortIndex = useMemo(
    () => dbInbounds.some((i) => (i.subSortIndex ?? 1) !== 1),
    [dbInbounds],
  );

  const toggleSelect = useCallback((id: number, checked: boolean) => {
    setPickedRowKeys((prev) => {
      const next = new Set(prev);
      if (checked) next.add(id);
      else next.delete(id);
      return Array.from(next);
    });
  }, []);

  const selectAll = useCallback(
    (checked: boolean) => {
      setPickedRowKeys(checked ? visibleInbounds.map((i) => i.id) : []);
    },
    [visibleInbounds],
  );

  const allSelected =
    visibleInbounds.length > 0 && selectedRowKeys.length === visibleInbounds.length;
  const someSelected =
    selectedRowKeys.length > 0 && selectedRowKeys.length < visibleInbounds.length;

  const handleBulkDelete = useCallback(async () => {
    const ok = await onBulkDelete(selectedRowKeys);
    if (ok) setPickedRowKeys([]);
  }, [onBulkDelete, selectedRowKeys]);

  const resetSort = useCallback(() => {
    setSortState(null);
    writeInboundSort(null);
  }, []);

  const { hasCustomWidths, widthFor, commitColumnWidth, resetColumnWidth, resetAllWidths } =
    useInboundColumnWidths(hasAnyRemark);

  const headerCellFor = useCallback(
    (key: InboundColumnKey, columnLabel: string) => () =>
      ({
        columnKey: key,
        resizeLabel: t('pages.clients.resizeColumn', { column: columnLabel }),
        minWidth: INBOUND_COLUMN_SIZING[key].minWidth,
        maxWidth: MAX_INBOUND_COLUMN_WIDTH,
        onResizeEnd: (width: number) => commitColumnWidth(key, width),
        onResetWidth: () => resetColumnWidth(key),
      }) as HTMLAttributes<HTMLElement>,
    [t, commitColumnWidth, resetColumnWidth],
  );

  const tableComponents = useMemo(() => ({ header: { cell: ResizableHeaderCell } }), []);

  const columns = useInboundColumns({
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
    widthFor,
    headerCellFor,
    onRowAction,
    onSwitchEnable,
  });

  // Explicit numeric scroll.x preserves fixed table layout and local narrow-screen scrolling.
  const tableScrollX = useMemo(() => {
    let totalWidth = 32;
    for (const c of columns) {
      if (typeof c.width === 'number') {
        totalWidth += c.width;
      } else if (typeof c.key === 'string' && c.key in INBOUND_COLUMN_SIZING) {
        totalWidth += INBOUND_COLUMN_SIZING[c.key as InboundColumnKey].minWidth;
      }
    }
    return totalWidth;
  }, [columns]);

  const paginationFor = (rows: DBInboundRecord[]) => {
    const size = pageSize > 0 ? pageSize : rows.length || 1;
    return { pageSize: size, showSizeChanger: false, hideOnSinglePage: true };
  };

  const generalActionsMenu: MenuProps = {
    items: [
      {
        key: 'import',
        icon: <ImportOutlined aria-hidden />,
        label: t('pages.inbounds.importInbound'),
      },
      { key: 'export', icon: <ExportOutlined aria-hidden />, label: t('pages.inbounds.export') },
      ...(subEnable
        ? [
            {
              key: 'subs',
              icon: <ExportOutlined aria-hidden />,
              label: `${t('pages.inbounds.export')} — ${t('pages.settings.subSettings')}`,
            },
          ]
        : []),
      {
        key: 'resetInbounds',
        icon: <ReloadOutlined aria-hidden />,
        label: t('pages.inbounds.resetAllTraffic'),
      },
    ],
    onClick: ({ key }) => onGeneralAction(key as GeneralAction),
  };

  return (
    <Card
      size="small"
      hoverable
      title={
        <div className="card-toolbar">
          <Button
            type="primary"
            onClick={onAddInbound}
            icon={<PlusOutlined aria-hidden />}
            aria-label={t('pages.inbounds.addInbound')}
          >
            {!isMobile && t('pages.inbounds.addInbound')}
          </Button>
          <Dropdown trigger={['click']} menu={generalActionsMenu}>
            <Button
              type="primary"
              icon={<MenuOutlined aria-hidden />}
              aria-label={t('pages.inbounds.generalActions')}
            >
              {!isMobile && t('pages.inbounds.generalActions')}
            </Button>
          </Dropdown>
          {showNodeFilter && (
            <Select
              value={nodeFilter}
              onChange={(v) => setNodeFilter(v)}
              options={nodeFilterOptions}
              showSearch
              popupMatchSelectWidth={false}
              style={{ minWidth: isMobile ? 90 : 140 }}
              aria-label={t('pages.clients.filters.nodes')}
            />
          )}
          <Input
            value={searchKey}
            onChange={(e) => setSearchKey(e.target.value)}
            placeholder={t('search')}
            allowClear
            prefix={<SearchOutlined aria-hidden />}
            style={{ maxWidth: isMobile ? 110 : 200 }}
            aria-label={t('search')}
          />
          {!isMobile && sortState !== null && (
            <Button
              size="small"
              icon={<ReloadOutlined aria-hidden />}
              onClick={resetSort}
              data-testid="inbound-reset-sort"
            >
              {t('pages.inbounds.resetSortOrder')}
            </Button>
          )}
          {!isMobile && hasCustomWidths && (
            <Button
              size="small"
              icon={<ReloadOutlined aria-hidden />}
              onClick={resetAllWidths}
              data-testid="inbound-reset-widths"
            >
              {t('pages.clients.resetColumnWidths')}
            </Button>
          )}
          {selectedRowKeys.length > 0 && (
            <>
              <Tag
                color="blue"
                closable
                onClose={() => setPickedRowKeys([])}
                style={{ marginInlineEnd: 0 }}
              >
                {t('pages.inbounds.selectedCount', { count: selectedRowKeys.length })}
              </Tag>
              <Button
                danger
                icon={<DeleteOutlined aria-hidden />}
                onClick={handleBulkDelete}
                aria-label={t('delete')}
              >
                {!isMobile && t('delete')}
              </Button>
            </>
          )}
        </div>
      }
    >
      {isMobile ? (
        <div className="inbound-cards">
          {visibleInbounds.length === 0 ? (
            <div className="card-empty">
              <ImportOutlined aria-hidden style={{ fontSize: 28, opacity: 0.5 }} />
              <div>{t('noData')}</div>
            </div>
          ) : (
            <>
              <div className="card-bulk-bar">
                <Checkbox
                  checked={allSelected}
                  indeterminate={someSelected}
                  onChange={(e) => selectAll(e.target.checked)}
                >
                  {t('pages.inbounds.selectAll')}
                </Checkbox>
                {selectedRowKeys.length > 0 && (
                  <span className="bulk-count">{selectedRowKeys.length}</span>
                )}
              </div>
              {visibleInbounds.map((record) => (
                <div
                  key={record.id}
                  className={`inbound-card${selectedRowKeys.includes(record.id) ? ' is-selected' : ''}`}
                >
                  <div className="card-head">
                    <Checkbox
                      checked={selectedRowKeys.includes(record.id)}
                      onChange={(e) => toggleSelect(record.id, e.target.checked)}
                    />
                    <span className="card-id">#{record.id}</span>
                    <span className="tag-name">
                      <span className="inbound-remark">{record.remark}</span>
                      <HostRemarksSuffix remarks={hostRemarksByInboundId.get(record.id) ?? []} />
                    </span>
                    <div className="card-actions">
                      <Tooltip title={t('pages.inbounds.inboundInfo')}>
                        <InfoCircleOutlined
                          className="row-action-trigger"
                          role="button"
                          tabIndex={0}
                          aria-label={t('pages.inbounds.inboundInfo')}
                          onClick={() => setStatsRecord(record)}
                          onKeyDown={activateOnKey(() => setStatsRecord(record))}
                        />
                      </Tooltip>
                      <Switch
                        aria-label={t('pages.inbounds.enable')}
                        checked={record.enable}
                        size="small"
                        onChange={(next) => onSwitchEnable(record, next)}
                      />
                      <Dropdown
                        trigger={['click']}
                        placement="bottomRight"
                        menu={{
                          items: buildRowActionsMenu({
                            record,
                            subEnable,
                            t,
                            isMobile: true,
                            canMove: canMoveInbound(record, nodesById.size > 0),
                            hasClients: (clientCount[record.id]?.clients || 0) > 0,
                          }),
                          onClick: ({ key }) =>
                            onRowAction({ key: key as RowAction, dbInbound: record }),
                        }}
                      >
                        <Button
                          type="text"
                          size="small"
                          className="row-action-trigger"
                          icon={<MoreOutlined aria-hidden />}
                          aria-label={t('more')}
                        />
                      </Dropdown>
                    </div>
                  </div>
                </div>
              ))}
            </>
          )}
        </div>
      ) : (
        <Table
          columns={columns}
          components={tableComponents}
          dataSource={visibleInbounds}
          rowKey={(r) => r.id}
          rowSelection={{
            selectedRowKeys,
            onChange: (keys: Key[]) => setPickedRowKeys(keys as number[]),
          }}
          onChange={(_pagination, _filters, sorter, extra) => {
            if (extra.action !== 'sort') return;
            const one = Array.isArray(sorter) ? sorter[0] : sorter;
            const next =
              one?.order && one.columnKey != null
                ? { columnKey: String(one.columnKey), order: one.order }
                : null;
            setSortState(next);
            writeInboundSort(next);
          }}
          pagination={paginationFor(visibleInbounds)}
          tableLayout="fixed"
          scroll={{ x: tableScrollX }}
          size="small"
          locale={{
            emptyText: (
              <div className="card-empty">
                <ImportOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
                <div>{t('noData')}</div>
              </div>
            ),
          }}
        />
      )}

      <InboundStatsModal
        open={isMobile && !!statsRecord}
        record={statsRecord}
        hasActiveNode={hasActiveNode}
        nodesById={nodesById}
        clientCount={clientCount}
        inboundSpeed={inboundSpeed}
        trafficDiff={trafficDiff}
        expireDiff={expireDiff}
        onClose={() => setStatsRecord(null)}
      />
    </Card>
  );
}
