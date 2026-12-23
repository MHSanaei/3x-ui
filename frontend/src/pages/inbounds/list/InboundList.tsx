import { memo, useCallback, useMemo, useState } from 'react';
import { useLocation, useSearchParams } from 'react-router';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Card,
  Checkbox,
  Dropdown,
  Input,
  Select,
  Table,
  Tag,
  type MenuProps,
  type TableProps,
} from 'antd';
import {
  PlusOutlined,
  MenuOutlined,
  ExportOutlined,
  ImportOutlined,
  ReloadOutlined,
  DeleteOutlined,
  SearchOutlined,
} from '@ant-design/icons';

import { HttpUtil } from '@/utils';
import { useLiveCounterStore } from '@/hooks/useLiveCounters';
import { useMinuteClock } from '@/hooks/useMinuteClock';

import { useInboundColumns } from './useInboundColumns';
import { readInboundSort, writeInboundSort, type InboundSortState } from './sortState';
import { buildHostRemarksByInboundId } from './helpers';
import InboundCard from './InboundCard';
import InboundStatsModal from './InboundStatsModal';
import type { DBInboundRecord, GeneralAction, InboundListProps } from './types';
import './InboundList.css';

// A live tick re-renders the page but leaves these props alone, so the rows stay put.
const InboundTable = memo(function InboundTable(props: TableProps<DBInboundRecord>) {
  return <Table<DBInboundRecord> {...props} />;
});

export default function InboundList({
  dbInbounds,
  clientCount,
  clientCountsPending,
  lastOnlineMap: _lastOnlineMap,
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
  const [statsRecord, setStatsRecord] = useState<DBInboundRecord | null>(null);
  const [selectedRowKeys, setSelectedRowKeys] = useState<number[]>([]);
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

  const onSwitchEnable = useCallback(async (dbInbound: DBInboundRecord, next: boolean) => {
    const previous = dbInbound.enable;
    dbInbound.enable = next;
    try {
      const formData = new FormData();
      formData.append('enable', String(next));
      const msg = await HttpUtil.post(`/panel/api/inbounds/setEnable/${dbInbound.id}`, formData);
      if (!msg?.success) dbInbound.enable = previous;
    } catch {
      dbInbound.enable = previous;
    }
  }, []);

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
    setSelectedRowKeys((prev) => {
      const next = new Set(prev);
      if (checked) next.add(id);
      else next.delete(id);
      return Array.from(next);
    });
  }, []);

  const selectAll = useCallback(
    (checked: boolean) => {
      setSelectedRowKeys(checked ? visibleInbounds.map((i) => i.id) : []);
    },
    [visibleInbounds],
  );

  const allSelected =
    visibleInbounds.length > 0 && selectedRowKeys.length === visibleInbounds.length;
  const someSelected =
    selectedRowKeys.length > 0 && selectedRowKeys.length < visibleInbounds.length;

  const handleBulkDelete = useCallback(async () => {
    const ok = await onBulkDelete(selectedRowKeys);
    if (ok) setSelectedRowKeys([]);
  }, [onBulkDelete, selectedRowKeys]);

  const resetSort = useCallback(() => {
    setSortState(null);
    writeInboundSort(null);
  }, []);

  const speedStore = useLiveCounterStore(inboundSpeed);
  const showsExpiry = useMemo(
    () => !isMobile && dbInbounds.some((ib) => ib.expiryTime > 0),
    [isMobile, dbInbounds],
  );
  const now = useMinuteClock(showsExpiry);

  const columns = useInboundColumns({
    hasAnyRemark,
    hasAnySubSortIndex,
    hasActiveNode,
    nodesById,
    hostRemarksByInboundId,
    clientCount,
    clientCountsPending,
    speedStore,
    sortSpeed: sortState?.columnKey === 'speed' ? inboundSpeed : undefined,
    now,
    subEnable,
    expireDiff,
    trafficDiff,
    sortState,
    onRowAction,
    onSwitchEnable,
  });

  const tableScroll = useMemo(
    () => ({
      x: columns.reduce((sum, c) => sum + (typeof c.width === 'number' ? c.width : 0), 0),
    }),
    [columns],
  );

  const tablePagination = useMemo(
    () => ({
      pageSize: pageSize > 0 ? pageSize : visibleInbounds.length || 1,
      showSizeChanger: false,
      hideOnSinglePage: true,
    }),
    [pageSize, visibleInbounds.length],
  );

  const rowSelection = useMemo<TableProps<DBInboundRecord>['rowSelection']>(
    () => ({ selectedRowKeys, onChange: (keys) => setSelectedRowKeys(keys as number[]) }),
    [selectedRowKeys],
  );

  const onTableChange = useCallback<NonNullable<TableProps<DBInboundRecord>['onChange']>>(
    (_pagination, _filters, sorter, extra) => {
      if (extra.action !== 'sort') return;
      const one = Array.isArray(sorter) ? sorter[0] : sorter;
      const next =
        one?.order && one.columnKey != null
          ? { columnKey: String(one.columnKey), order: one.order }
          : null;
      setSortState(next);
      writeInboundSort(next);
    },
    [],
  );

  const tableLocale = useMemo(
    () => ({
      emptyText: (
        <div className="card-empty">
          <ImportOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
          <div>{t('noData')}</div>
        </div>
      ),
    }),
    [t],
  );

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
          {selectedRowKeys.length > 0 && (
            <>
              <Tag
                color="blue"
                closable
                onClose={() => setSelectedRowKeys([])}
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
                <InboundCard
                  key={record.id}
                  record={record}
                  hostRemarks={hostRemarksByInboundId.get(record.id)}
                  selected={selectedRowKeys.includes(record.id)}
                  subEnable={subEnable}
                  canMove={nodesById.size > 0}
                  hasClients={(clientCount[record.id]?.clients || 0) > 0}
                  onSelect={toggleSelect}
                  onShowStats={setStatsRecord}
                  onSwitchEnable={onSwitchEnable}
                  onRowAction={onRowAction}
                />
              ))}
            </>
          )}
        </div>
      ) : (
        <InboundTable
          columns={columns}
          dataSource={visibleInbounds}
          rowKey="id"
          rowSelection={rowSelection}
          onChange={onTableChange}
          pagination={tablePagination}
          scroll={tableScroll}
          size="small"
          locale={tableLocale}
        />
      )}

      <InboundStatsModal
        open={isMobile && !!statsRecord}
        record={statsRecord}
        hasActiveNode={hasActiveNode}
        nodesById={nodesById}
        clientCount={clientCount}
        speedStore={speedStore}
        trafficDiff={trafficDiff}
        expireDiff={expireDiff}
        onClose={() => setStatsRecord(null)}
      />
    </Card>
  );
}
