import { lazy, useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Card,
  Col,
  ConfigProvider,
  Dropdown,
  Form,
  Input,
  Layout,
  Modal,
  Pagination,
  Result,
  Row,
  Space,
  Spin,
  Statistic,
  Table,
  Tag,
  Tooltip,
  message,
} from 'antd';
import type { MenuProps, TableColumnsType } from 'antd';
import {
  ArrowDownOutlined,
  ArrowUpOutlined,
  ClockCircleOutlined,
  DeleteOutlined,
  EditOutlined,
  LinkOutlined,
  MoreOutlined,
  PartitionOutlined,
  PieChartOutlined,
  PlusOutlined,
  RetweetOutlined,
  TagsOutlined,
  TeamOutlined,
  UsergroupAddOutlined,
  UsergroupDeleteOutlined,
} from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';

import { useTheme } from '@/hooks/useTheme';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { usePageTitle } from '@/hooks/usePageTitle';
import { useClients } from '@/hooks/useClients';
import { usePanelPagination } from '@/hooks/usePanelPagination';
import { HttpUtil, SizeFormatter } from '@/utils';
import { setMessageInstance } from '@/utils/messageBus';
import AppSidebar from '@/layouts/AppSidebar';
import { LazyMount } from '@/components/utility';
import { keys } from '@/api/queryKeys';
import { fetchGroupClients, type GroupBulkScope } from '@/api/groupClients';
import { GroupSummaryListSchema, type GroupSummary } from '@/schemas/client';
import { parseMsg } from '@/utils/zodValidate';
import HostGroupSelect from './HostGroupSelect';
import './GroupsPage.css';

const SubLinksModal = lazy(() => import('../clients/SubLinksModal'));
const ClientBulkAdjustModal = lazy(() => import('../clients/ClientBulkAdjustModal'));
const GroupClientsModal = lazy(() => import('./GroupClientsModal'));
const GroupHostRulesModal = lazy(() => import('./GroupHostRulesModal'));

const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } } as const;

function sameIds(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false;
  const ids = new Set(a);
  return b.every((id) => ids.has(id));
}

async function fetchGroups(): Promise<GroupSummary[]> {
  const msg = await HttpUtil.get('/panel/api/clients/groups', undefined, { silent: true });
  if (!msg?.success) throw new Error(msg?.msg || 'Failed to load groups');
  const validated = parseMsg(msg, GroupSummaryListSchema, 'clients/groups');
  return validated.obj ?? [];
}

export default function GroupsPage() {
  usePageTitle();
  const { t } = useTranslation();
  const uid = useId();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { isMobile } = useMediaQuery();
  const [modal, modalContextHolder] = Modal.useModal();
  const [messageApi, messageContextHolder] = message.useMessage();
  useEffect(() => {
    setMessageInstance(messageApi);
  }, [messageApi]);
  const queryClient = useQueryClient();

  const { subSettings, bulkAdjust, bulkAddToGroup, bulkRemoveFromGroup, bulkDelete } = useClients({
    list: false,
  });

  const groupsQuery = useQuery({
    queryKey: keys.clients.groups(),
    queryFn: fetchGroups,
  });
  const groups = useMemo(() => groupsQuery.data ?? [], [groupsQuery.data]);
  const { pageItems: visibleGroups, pagination } = usePanelPagination(groups);
  const loading = groupsQuery.isFetching;
  const fetched = groupsQuery.data !== undefined || groupsQuery.isError;
  const fetchError = groupsQuery.isLoadingError ? groupsQuery.error.message : '';
  const refreshError = groupsQuery.isRefetchError ? groupsQuery.error.message : '';

  const invalidate = useCallback(() => {
    queryClient.invalidateQueries({ queryKey: keys.clients.root() });
  }, [queryClient]);

  const createMut = useMutation({
    mutationFn: (body: { name: string; hostGroupIds: string[] }) =>
      HttpUtil.post('/panel/api/clients/groups/create', body, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const editMut = useMutation({
    mutationFn: (body: { oldName: string; newName: string; hostGroupIds: string[] }) =>
      HttpUtil.post('/panel/api/clients/groups/rename', body, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const deleteMut = useMutation({
    mutationFn: (body: { name: string }) =>
      HttpUtil.post('/panel/api/clients/groups/delete', body, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const groupResetMut = useMutation({
    mutationFn: (body: { name: string }) =>
      HttpUtil.post('/panel/api/clients/groups/resetTraffic', body, JSON_HEADERS),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const [createOpen, setCreateOpen] = useState(false);
  const [createName, setCreateName] = useState('');
  const [createHostGroupIds, setCreateHostGroupIds] = useState<string[]>([]);

  const [editOpen, setEditOpen] = useState(false);
  const [editTarget, setEditTarget] = useState<GroupSummary | null>(null);
  const [editName, setEditName] = useState('');
  const [editHostGroupIds, setEditHostGroupIds] = useState<string[]>([]);

  const [subLinksOpen, setSubLinksOpen] = useState(false);
  const [hostRulesOpen, setHostRulesOpen] = useState(false);
  const [hostRulesGroup, setHostRulesGroup] = useState<GroupSummary | null>(null);
  const [adjustOpen, setAdjustOpen] = useState(false);
  const [addClientsOpen, setAddClientsOpen] = useState(false);
  const [removeClientsOpen, setRemoveClientsOpen] = useState(false);
  const [adjustScope, setAdjustScope] = useState<(GroupBulkScope & { count: number }) | null>(null);
  // Each action that opens a dialog takes a turn: a read one of them waits for opens nothing in a later one.
  const dialogTurn = useRef(0);
  const [groupForAction, setGroupForAction] = useState<GroupSummary | null>(null);

  const totalGroups = groups.length;
  const totalClients = useMemo(
    () => groups.reduce((acc, g) => acc + (g.clientCount || 0), 0),
    [groups],
  );
  const totalTraffic = useMemo(
    () => groups.reduce((acc, g) => acc + (g.trafficUsed || 0), 0),
    [groups],
  );
  const totalUpload = useMemo(() => groups.reduce((acc, g) => acc + (g.up || 0), 0), [groups]);
  const totalDownload = useMemo(() => groups.reduce((acc, g) => acc + (g.down || 0), 0), [groups]);

  function openCreate() {
    dialogTurn.current++;
    setCreateName('');
    setCreateHostGroupIds([]);
    setCreateOpen(true);
  }

  async function confirmCreate() {
    const name = createName.trim();
    if (!name) return;
    if (groups.some((g) => g.name.toLowerCase() === name.toLowerCase())) {
      messageApi.error(t('pages.groups.renameCollision', { name }));
      return;
    }
    const msg = await createMut.mutateAsync({ name, hostGroupIds: createHostGroupIds });
    if (msg?.success) {
      messageApi.success(t('pages.groups.createSuccess', { name }));
      setCreateOpen(false);
    }
  }

  function openEdit(g: GroupSummary) {
    dialogTurn.current++;
    setEditTarget(g);
    setEditName(g.name);
    setEditHostGroupIds(g.hostGroupIds ?? []);
    setEditOpen(true);
  }

  async function confirmEdit() {
    if (!editTarget) return;
    const next = editName.trim();
    if (!next) return;
    const nameChanged = next !== editTarget.name;
    if (
      nameChanged &&
      groups.some((g) => g.name !== editTarget.name && g.name.toLowerCase() === next.toLowerCase())
    ) {
      messageApi.error(t('pages.groups.renameCollision', { name: next }));
      return;
    }
    const previousHostGroupIds = editTarget.hostGroupIds ?? [];
    if (!nameChanged && sameIds(previousHostGroupIds, editHostGroupIds)) {
      setEditOpen(false);
      return;
    }
    const msg = await editMut.mutateAsync({
      oldName: editTarget.name,
      newName: next,
      hostGroupIds: editHostGroupIds,
    });
    if (msg?.success) {
      const affected = (msg.obj as { affected?: number } | undefined)?.affected ?? 0;
      if (nameChanged) {
        messageApi.success(t('pages.groups.renameSuccess', { count: affected }));
      } else {
        messageApi.success(t('pages.groups.hostRulesSaved', { name: next }));
      }
      setEditOpen(false);
    }
  }

  function onDelete(g: GroupSummary) {
    dialogTurn.current++;
    modal.confirm({
      title: t('pages.groups.deleteConfirmTitle', { name: g.name }),
      content: t('pages.groups.deleteConfirmContent', { count: g.clientCount }),
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await deleteMut.mutateAsync({ name: g.name });
        if (msg?.success) {
          const affected = (msg.obj as { affected?: number } | undefined)?.affected ?? 0;
          messageApi.success(t('pages.groups.deleteSuccess', { count: affected }));
        }
      },
    });
  }

  function openSubLinksFor(g: GroupSummary) {
    if (!g.clientCount) {
      messageApi.info(t('pages.groups.emptyForAction'));
      return;
    }
    dialogTurn.current++;
    setGroupForAction(g);
    setSubLinksOpen(true);
  }

  async function freezeGroup(g: GroupSummary) {
    if (!g.clientCount) {
      messageApi.info(t('pages.groups.emptyForAction'));
      return null;
    }
    const turn = ++dialogTurn.current;
    try {
      const result = await fetchGroupClients({ group: g.name, mode: 'remove', freeze: true });
      if (dialogTurn.current !== turn) return null;
      if (!result.total || !result.scopeToken) {
        messageApi.info(t('pages.groups.emptyForAction'));
        return null;
      }
      return { group: g.name, count: result.total, scopeToken: result.scopeToken };
    } catch (error) {
      if (dialogTurn.current === turn) {
        messageApi.error((error instanceof Error && error.message) || t('somethingWentWrong'));
      }
      return null;
    }
  }

  async function openAdjustFor(g: GroupSummary) {
    const scope = await freezeGroup(g);
    if (!scope) return;
    setAdjustScope(scope);
    setAdjustOpen(true);
  }

  function openAddClientsFor(g: GroupSummary) {
    dialogTurn.current++;
    setGroupForAction(g);
    setAddClientsOpen(true);
  }

  function openHostRulesFor(g: GroupSummary) {
    dialogTurn.current++;
    setHostRulesGroup(g);
    setHostRulesOpen(true);
  }

  async function saveHostRules(name: string, hostGroupIds: string[]): Promise<boolean> {
    // By body, not by path: a name with a slash in it matches no route.
    const msg = await editMut.mutateAsync({ oldName: name, newName: name, hostGroupIds });
    if (msg?.success) {
      messageApi.success(t('pages.groups.hostRulesSaved', { name }));
      return true;
    }
    messageApi.error(msg?.msg || t('somethingWentWrong'));
    return false;
  }

  function openRemoveClientsFor(g: GroupSummary) {
    if (!g.clientCount) {
      messageApi.info(t('pages.groups.emptyForAction'));
      return;
    }
    dialogTurn.current++;
    setGroupForAction(g);
    setRemoveClientsOpen(true);
  }

  async function onDeleteClients(g: GroupSummary) {
    const scope = await freezeGroup(g);
    if (!scope) return;
    modal.confirm({
      title: t('pages.groups.deleteClientsConfirmTitle', { name: g.name }),
      content: t('pages.groups.deleteClientsConfirmContent', { count: scope.count }),
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await bulkDelete({ group: scope.group, scopeToken: scope.scopeToken });
        if (msg?.success) {
          const ok = msg.obj?.deleted ?? 0;
          const skipped = msg.obj?.skipped ?? [];
          const failed = msg.obj?.skippedCount ?? skipped.length;
          if (failed === 0) {
            messageApi.success(t('pages.groups.deleteClientsSuccess', { count: ok }));
          } else {
            const firstError = skipped[0]?.reason ?? msg?.msg ?? '';
            messageApi.warning(
              firstError
                ? `${t('pages.groups.deleteClientsMixed', { ok, failed })} — ${firstError}`
                : t('pages.groups.deleteClientsMixed', { ok, failed }),
            );
          }
        }
      },
    });
  }

  function onResetTraffic(g: GroupSummary) {
    if (!g.clientCount) {
      messageApi.info(t('pages.groups.emptyForAction'));
      return;
    }
    dialogTurn.current++;
    modal.confirm({
      title: t('pages.groups.resetConfirmTitle', { name: g.name }),
      content: t('pages.groups.resetConfirmContent'),
      okText: t('reset'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: async () => {
        const msg = await groupResetMut.mutateAsync({ name: g.name });
        if (msg?.success) {
          messageApi.success(t('pages.groups.resetSuccess', { name: g.name }));
        }
      },
    });
  }

  function rowActions(row: GroupSummary): MenuProps['items'] {
    return [
      {
        key: 'subLinks',
        icon: <LinkOutlined aria-hidden />,
        label: t('pages.clients.subLinksSelected', { count: row.clientCount || 0 }),
        disabled: !row.clientCount,
        onClick: () => openSubLinksFor(row),
      },
      {
        key: 'adjust',
        icon: <ClockCircleOutlined aria-hidden />,
        label: t('pages.clients.adjustSelected', { count: row.clientCount || 0 }),
        disabled: !row.clientCount,
        onClick: () => openAdjustFor(row),
      },
      {
        key: 'reset',
        icon: <RetweetOutlined aria-hidden />,
        label: t('pages.groups.resetTraffic'),
        disabled: !row.clientCount,
        onClick: () => onResetTraffic(row),
      },
      {
        key: 'addClients',
        icon: <UsergroupAddOutlined aria-hidden />,
        label: t('pages.groups.addToGroup'),
        onClick: () => openAddClientsFor(row),
      },
      {
        key: 'hostRules',
        icon: <PartitionOutlined aria-hidden />,
        label: t('pages.groups.hostRules'),
        onClick: () => openHostRulesFor(row),
      },
      {
        key: 'edit',
        icon: <EditOutlined aria-hidden />,
        label: t('pages.groups.editGroup'),
        onClick: () => openEdit(row),
      },
      { type: 'divider' },
      {
        key: 'removeClients',
        icon: <UsergroupDeleteOutlined aria-hidden />,
        label: t('pages.groups.removeFromGroup'),
        danger: true,
        disabled: !row.clientCount,
        onClick: () => openRemoveClientsFor(row),
      },
      {
        key: 'deleteClients',
        icon: <DeleteOutlined aria-hidden />,
        label: t('pages.groups.deleteClients'),
        danger: true,
        disabled: !row.clientCount,
        onClick: () => onDeleteClients(row),
      },
      {
        key: 'delete',
        icon: <DeleteOutlined aria-hidden />,
        label: t('pages.groups.deleteGroupOnly'),
        danger: true,
        onClick: () => onDelete(row),
      },
    ];
  }

  const columns: TableColumnsType<GroupSummary> = [
    {
      title: t('pages.clients.actions'),
      key: 'actions',
      width: 130,
      render: (_v, row) => (
        <Space size={4}>
          <Dropdown trigger={['click']} menu={{ items: rowActions(row) }}>
            <Button
              aria-label={t('more')}
              size="small"
              type="text"
              style={{ fontSize: 16 }}
              icon={<MoreOutlined aria-hidden />}
            />
          </Dropdown>
          <Tooltip title={t('pages.groups.hostRules')}>
            <Button
              aria-label={`${t('pages.groups.hostRules')}: ${row.name}`}
              size="small"
              type="text"
              style={{ fontSize: 16 }}
              icon={<PartitionOutlined aria-hidden />}
              onClick={() => openHostRulesFor(row)}
            />
          </Tooltip>
          <Tooltip title={t('pages.groups.editGroup')}>
            <Button
              aria-label={`${t('pages.groups.editGroup')}: ${row.name}`}
              size="small"
              type="text"
              style={{ fontSize: 16 }}
              icon={<EditOutlined aria-hidden />}
              onClick={() => openEdit(row)}
            />
          </Tooltip>
        </Space>
      ),
    },
    {
      title: t('pages.groups.name'),
      dataIndex: 'name',
      key: 'name',
      render: (name: string) => (
        <Tag color="geekblue" style={{ margin: 0, fontSize: 13 }}>
          {name}
        </Tag>
      ),
    },
    {
      title: t('pages.groups.clientCount'),
      dataIndex: 'clientCount',
      key: 'clientCount',
      width: 180,
      render: (count: number) => <span>{count || 0}</span>,
    },
    {
      title: t('pages.groups.hostRules'),
      dataIndex: 'hostGroupIds',
      key: 'hostGroupIds',
      width: 140,
      render: (ids: string[] | null | undefined, row) => (
        <Button
          aria-label={`${t('pages.groups.hostRules')}: ${row.name}`}
          type="link"
          size="small"
          style={{ paddingInline: 0 }}
          onClick={() => openHostRulesFor(row)}
        >
          {ids?.length || 0}
        </Button>
      ),
    },
    {
      title: t('pages.groups.upload'),
      dataIndex: 'up',
      key: 'up',
      width: 140,
      render: (bytes: number) => <span>{SizeFormatter.sizeFormat(bytes || 0)}</span>,
    },
    {
      title: t('pages.groups.download'),
      dataIndex: 'down',
      key: 'down',
      width: 140,
      render: (bytes: number) => <span>{SizeFormatter.sizeFormat(bytes || 0)}</span>,
    },
    {
      title: t('pages.groups.trafficUsed'),
      dataIndex: 'trafficUsed',
      key: 'trafficUsed',
      width: 160,
      render: (bytes: number) => <span>{SizeFormatter.sizeFormat(bytes || 0)}</span>,
    },
  ];

  const pageClass = useMemo(() => {
    const classes = ['groups-page'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  const emptyState = (
    <div className="card-empty">
      <TagsOutlined aria-hidden style={{ fontSize: 32, marginBottom: 8 }} />
      <div>{t('noData')}</div>
    </div>
  );

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      {modalContextHolder}
      <Layout className={pageClass}>
        <AppSidebar />
        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area">
            <Spin
              aria-live="off"
              spinning={!fetched}
              delay={200}
              description={t('loading')}
              size="large"
            >
              {!fetched ? (
                <div className="loading-spacer" />
              ) : fetchError ? (
                <Result
                  status="error"
                  title={t('somethingWentWrong')}
                  subTitle={fetchError}
                  extra={
                    <Button type="primary" loading={loading} onClick={() => groupsQuery.refetch()}>
                      {t('refresh')}
                    </Button>
                  }
                />
              ) : (
                <Row gutter={[isMobile ? 8 : 16, isMobile ? 8 : 12]}>
                  {refreshError && (
                    <Col span={24}>
                      <Alert
                        type="warning"
                        showIcon
                        title={refreshError}
                        action={
                          <Button
                            size="small"
                            loading={loading}
                            onClick={() => groupsQuery.refetch()}
                          >
                            {t('refresh')}
                          </Button>
                        }
                      />
                    </Col>
                  )}
                  <Col span={24}>
                    <Card size="small" hoverable className="summary-card">
                      <Row gutter={[16, isMobile ? 16 : 12]}>
                        <Col xs={12} sm={12} md={6}>
                          <Statistic
                            title={t('pages.groups.totalGroups')}
                            value={String(totalGroups)}
                            prefix={<TagsOutlined aria-hidden />}
                          />
                        </Col>
                        <Col xs={12} sm={12} md={6}>
                          <Statistic
                            title={t('pages.groups.totalGroupedClients')}
                            value={String(totalClients)}
                            prefix={<TeamOutlined aria-hidden />}
                          />
                        </Col>
                        <Col xs={12} sm={12} md={6}>
                          <Statistic
                            title={t('pages.groups.totalUpDown')}
                            value={0}
                            formatter={() => (
                              <span>
                                <span className="nowrap">
                                  <ArrowUpOutlined aria-hidden />{' '}
                                  {SizeFormatter.sizeFormat(totalUpload)}
                                </span>
                                {' / '}
                                <span className="nowrap">
                                  <ArrowDownOutlined aria-hidden />{' '}
                                  {SizeFormatter.sizeFormat(totalDownload)}
                                </span>
                              </span>
                            )}
                          />
                        </Col>
                        <Col xs={12} sm={12} md={6}>
                          <Statistic
                            title={t('pages.groups.totalTraffic')}
                            value={SizeFormatter.sizeFormat(totalTraffic)}
                            prefix={<PieChartOutlined aria-hidden />}
                          />
                        </Col>
                      </Row>
                    </Card>
                  </Col>

                  <Col span={24}>
                    <Card
                      size="small"
                      hoverable
                      className="groups-card"
                      title={
                        <div className="card-toolbar">
                          <Button
                            aria-label={t('pages.groups.addGroup')}
                            type="primary"
                            icon={<PlusOutlined aria-hidden />}
                            onClick={openCreate}
                          >
                            {!isMobile && t('pages.groups.addGroup')}
                          </Button>
                        </div>
                      }
                    >
                      {isMobile ? (
                        <Spin aria-live="off" spinning={loading}>
                          <div className="group-cards">
                            {groups.length === 0
                              ? emptyState
                              : visibleGroups.map((row) => (
                                  <div key={row.name} className="group-card">
                                    <div className="group-card-head">
                                      <div className="group-card-title">
                                        <Tag color="geekblue" className="group-card-name">
                                          {row.name}
                                        </Tag>
                                      </div>
                                      <div className="group-card-actions">
                                        <Tooltip title={t('pages.groups.hostRules')}>
                                          <Button
                                            aria-label={`${t('pages.groups.hostRules')}: ${row.name}`}
                                            size="small"
                                            type="text"
                                            style={{ fontSize: 16 }}
                                            icon={<PartitionOutlined aria-hidden />}
                                            onClick={() => openHostRulesFor(row)}
                                          />
                                        </Tooltip>
                                        <Tooltip title={t('pages.groups.editGroup')}>
                                          <Button
                                            aria-label={`${t('pages.groups.editGroup')}: ${row.name}`}
                                            size="small"
                                            type="text"
                                            style={{ fontSize: 16 }}
                                            icon={<EditOutlined aria-hidden />}
                                            onClick={() => openEdit(row)}
                                          />
                                        </Tooltip>
                                        <Dropdown
                                          trigger={['click']}
                                          placement="bottomRight"
                                          menu={{ items: rowActions(row) }}
                                        >
                                          <Button
                                            aria-label={`${t('more')}: ${row.name}`}
                                            size="small"
                                            type="text"
                                            style={{ fontSize: 16 }}
                                            icon={<MoreOutlined aria-hidden />}
                                          />
                                        </Dropdown>
                                      </div>
                                    </div>

                                    <dl className="group-card-stats">
                                      <div>
                                        <dt>{t('pages.groups.clientCount')}</dt>
                                        <dd>{row.clientCount || 0}</dd>
                                      </div>
                                      <div>
                                        <dt>{t('pages.groups.hostRules')}</dt>
                                        <dd>
                                          <Button
                                            aria-label={`${t('pages.groups.hostRules')}: ${row.name}`}
                                            type="link"
                                            size="small"
                                            className="group-card-link"
                                            onClick={() => openHostRulesFor(row)}
                                          >
                                            {row.hostGroupIds?.length || 0}
                                          </Button>
                                        </dd>
                                      </div>
                                      <div>
                                        <dt>{t('pages.groups.trafficUsed')}</dt>
                                        <dd>{SizeFormatter.sizeFormat(row.trafficUsed || 0)}</dd>
                                        <dd className="group-card-traffic">
                                          <span title={t('pages.groups.upload')}>
                                            <ArrowUpOutlined aria-hidden />
                                            {SizeFormatter.sizeFormat(row.up || 0)}
                                          </span>
                                          <span title={t('pages.groups.download')}>
                                            <ArrowDownOutlined aria-hidden />
                                            {SizeFormatter.sizeFormat(row.down || 0)}
                                          </span>
                                        </dd>
                                      </div>
                                    </dl>
                                  </div>
                                ))}
                            <Pagination
                              {...pagination}
                              size="small"
                              style={{ marginTop: 12, textAlign: 'center' }}
                            />
                          </div>
                        </Spin>
                      ) : (
                        <Table<GroupSummary>
                          dataSource={visibleGroups}
                          columns={columns}
                          rowKey="name"
                          size="small"
                          pagination={pagination}
                          loading={loading}
                          scroll={{ x: 'max-content' }}
                          locale={{ emptyText: emptyState }}
                        />
                      )}
                    </Card>
                  </Col>
                </Row>
              )}
            </Spin>
          </Layout.Content>
        </Layout>

        <Modal
          open={createOpen}
          title={t('pages.groups.addGroup')}
          okText={t('create')}
          cancelText={t('cancel')}
          confirmLoading={createMut.isPending}
          onCancel={() => setCreateOpen(false)}
          onOk={confirmCreate}
          destroyOnHidden
        >
          <Form layout="vertical">
            <Form.Item label={t('pages.groups.name')} htmlFor={`${uid}-create-name`}>
              <Input
                id={`${uid}-create-name`}
                value={createName}
                onChange={(e) => setCreateName(e.target.value)}
                onPressEnter={confirmCreate}
                placeholder={t('pages.clients.groupPlaceholder')}
                autoFocus
              />
            </Form.Item>
            <Form.Item label={t('pages.groups.hostRules')} extra={t('pages.groups.hostRulesHint')}>
              <HostGroupSelect value={createHostGroupIds} onChange={setCreateHostGroupIds} />
            </Form.Item>
          </Form>
        </Modal>

        <Modal
          open={editOpen}
          title={editTarget ? t('pages.groups.editGroupTitle', { name: editTarget.name }) : ''}
          okText={t('save')}
          cancelText={t('cancel')}
          confirmLoading={editMut.isPending}
          onCancel={() => setEditOpen(false)}
          onOk={confirmEdit}
          destroyOnHidden
        >
          <Form layout="vertical">
            <Form.Item label={t('pages.groups.name')} htmlFor={`${uid}-edit-name`}>
              <Input
                id={`${uid}-edit-name`}
                value={editName}
                onChange={(e) => setEditName(e.target.value)}
                onPressEnter={confirmEdit}
                placeholder={t('pages.clients.groupPlaceholder')}
                autoFocus
              />
            </Form.Item>
            <Form.Item label={t('pages.groups.hostRules')} extra={t('pages.groups.hostRulesHint')}>
              <HostGroupSelect value={editHostGroupIds} onChange={setEditHostGroupIds} />
            </Form.Item>
          </Form>
        </Modal>

        <LazyMount when={hostRulesOpen}>
          <GroupHostRulesModal
            open={hostRulesOpen}
            group={hostRulesGroup}
            onOpenChange={setHostRulesOpen}
            save={saveHostRules}
          />
        </LazyMount>

        {subLinksOpen && groupForAction && (
          <LazyMount when={subLinksOpen}>
            <SubLinksModal
              key={groupForAction.name}
              open
              group={groupForAction.name}
              subSettings={subSettings}
              onOpenChange={setSubLinksOpen}
            />
          </LazyMount>
        )}

        {adjustOpen && adjustScope && (
          <LazyMount when={adjustOpen}>
            <ClientBulkAdjustModal
              open
              count={adjustScope.count}
              onOpenChange={setAdjustOpen}
              onSubmit={async (addDays, addBytes, flow, limitHwid, adTag, externalLinks) => {
                const { group, scopeToken } = adjustScope;
                const msg = await bulkAdjust(
                  { group, scopeToken },
                  addDays,
                  addBytes,
                  flow,
                  limitHwid,
                  adTag,
                  externalLinks,
                );
                return (msg?.success && msg.obj) || null;
              }}
            />
          </LazyMount>
        )}

        {(addClientsOpen || removeClientsOpen) && groupForAction && (
          <LazyMount when={addClientsOpen || removeClientsOpen}>
            <GroupClientsModal
              key={(addClientsOpen ? 'add:' : 'remove:') + groupForAction.name}
              mode={addClientsOpen ? 'add' : 'remove'}
              group={groupForAction.name}
              onClose={() => {
                setAddClientsOpen(false);
                setRemoveClientsOpen(false);
              }}
              onSubmit={async (selection) => {
                const group = groupForAction.name;
                const msg = addClientsOpen
                  ? await bulkAddToGroup(selection, group)
                  : await bulkRemoveFromGroup({ group, selection });
                return msg?.success
                  ? ((msg.obj as { affected?: number } | undefined) ?? { affected: 0 })
                  : null;
              }}
            />
          </LazyMount>
        )}
      </Layout>
    </ConfigProvider>
  );
}
