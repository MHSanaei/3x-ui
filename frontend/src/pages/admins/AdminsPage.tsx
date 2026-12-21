import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Card,
  Checkbox,
  Col,
  ConfigProvider,
  Input,
  Layout,
  Modal,
  Popconfirm,
  Result,
  Row,
  Select,
  Space,
  Spin,
  Statistic,
  Table,
  Tag,
  Tooltip,
  Typography,
  message,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  DeleteOutlined,
  EditOutlined,
  PlusOutlined,
  SafetyCertificateOutlined,
  SearchOutlined,
  TeamOutlined,
} from '@ant-design/icons';

import { useTheme } from '@/hooks/useTheme';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import AppSidebar from '@/layouts/AppSidebar';
import { useAdminsQuery } from '@/api/queries/useAdminsQuery';
import { useAdminMutations } from '@/api/queries/useAdminMutations';
import { useCurrentAdmin } from '@/api/queries/useCurrentAdmin';
import type { AdminView } from '@/schemas/api/admin';
import './AdminsPage.css';

type Role = 'full_access' | 'sudo' | 'reseller' | 'standard';

interface Draft {
  id?: number;
  username: string;
  password: string;
  role: Role;
  permissions: string[];
}

const ROLE_ORDER: Role[] = ['full_access', 'sudo', 'reseller', 'standard'];
const ROLE_COLORS: Record<Role, string> = {
  full_access: 'gold',
  sudo: 'purple',
  reseller: 'blue',
  standard: 'default',
};

const PERMISSION_GROUPS: { family: string; keys: string[] }[] = [
  { family: 'menu.dashboard', keys: ['dashboard.view'] },
  { family: 'menu.inbounds', keys: ['inbounds.view', 'inbounds.edit'] },
  { family: 'menu.clients', keys: ['clients.view', 'clients.edit'] },
  { family: 'menu.nodes', keys: ['nodes.view', 'nodes.edit'] },
  { family: 'menu.hosts', keys: ['hosts.view', 'hosts.edit'] },
  { family: 'menu.outbounds', keys: ['xray.view', 'xray.edit'] },
  { family: 'menu.settings', keys: ['settings.view', 'settings.edit'] },
  { family: 'pages.settings.externalApps', keys: ['external_apps.view', 'external_apps.edit'] },
  { family: 'menu.admins', keys: ['admins.view', 'admins.edit'] },
  { family: 'menu.apiDocs', keys: ['api_docs.view'] },
];

const ALL_PERMISSION_KEYS = PERMISSION_GROUPS.flatMap((group) => group.keys);

// Mirrors internal/web/permission.DefaultSet so a role switch starts from the
// same permissions the backend would assign when none are sent.
const ROLE_DEFAULTS: Record<Role, string[]> = {
  full_access: ALL_PERMISSION_KEYS,
  sudo: ALL_PERMISSION_KEYS,
  reseller: [
    'dashboard.view',
    'inbounds.view',
    'inbounds.edit',
    'clients.view',
    'clients.edit',
    'admins.view',
    'admins.edit',
  ],
  standard: ['dashboard.view', 'inbounds.view', 'clients.view', 'clients.edit'],
};

function roleLabelKey(role: Role): string {
  switch (role) {
    case 'full_access':
      return 'pages.admins.roleFullAccess';
    case 'sudo':
      return 'pages.admins.roleSudo';
    case 'reseller':
      return 'pages.admins.roleReseller';
    default:
      return 'pages.admins.roleStandard';
  }
}

function roleDescKey(role: Role): string {
  switch (role) {
    case 'full_access':
      return 'pages.admins.roleFullAccessDesc';
    case 'sudo':
      return 'pages.admins.roleSudoDesc';
    case 'reseller':
      return 'pages.admins.roleResellerDesc';
    default:
      return 'pages.admins.roleStandardDesc';
  }
}

const EMPTY_DRAFT: Draft = {
  username: '',
  password: '',
  role: 'standard',
  permissions: ROLE_DEFAULTS.standard,
};

export default function AdminsPage() {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { isMobile } = useMediaQuery();
  const { can, isFullAccess } = useCurrentAdmin();
  const mayView = can('admins.view');
  const mayEdit = can('admins.edit');
  const { admins, loading, fetched, fetchError, refetch } = useAdminsQuery(mayView);
  const { add, update, remove, saving } = useAdminMutations();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [search, setSearch] = useState('');

  const pageClass = useMemo(() => {
    const classes = ['admins-page'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  const counts = useMemo(() => {
    const result: Record<Role, number> = { full_access: 0, sudo: 0, reseller: 0, standard: 0 };
    for (const admin of admins) result[admin.role] = (result[admin.role] ?? 0) + 1;
    return result;
  }, [admins]);

  const visibleAdmins = useMemo(() => {
    const needle = search.trim().toLowerCase();
    if (!needle) return admins;
    return admins.filter((admin) => admin.username.toLowerCase().includes(needle));
  }, [admins, search]);

  const canManage = (row: AdminView) => {
    if (!mayEdit) return false;
    if (isFullAccess) return true;
    return row.role !== 'full_access' && row.role !== 'sudo';
  };

  const openCreate = () => {
    setDraft({ ...EMPTY_DRAFT, permissions: [...ROLE_DEFAULTS.standard] });
  };

  const openEdit = (row: AdminView) => {
    setDraft({
      id: row.id,
      username: row.username,
      password: '',
      role: row.role,
      permissions: [...row.permissions],
    });
  };

  const save = async () => {
    if (!draft) return;
    if (!draft.username.trim()) {
      messageApi.error(t('pages.admins.username'));
      return;
    }
    if (!draft.id && !draft.password) {
      messageApi.error(t('pages.admins.password'));
      return;
    }
    const payload = {
      username: draft.username.trim(),
      password: draft.password,
      role: draft.role,
      permissions: draft.role === 'full_access' ? [] : draft.permissions,
    };
    const res = draft.id ? await update(draft.id, payload) : await add(payload);
    if (res?.success) {
      messageApi.success(t(draft.id ? 'pages.admins.updated' : 'pages.admins.created'));
      setDraft(null);
    } else {
      messageApi.error(res?.msg || t('somethingWentWrong'));
    }
  };

  const del = async (id: number) => {
    const res = await remove(id);
    if (res?.success) messageApi.success(t('pages.admins.deleted'));
    else messageApi.error(res?.msg || t('somethingWentWrong'));
  };

  const columns: ColumnsType<AdminView> = [
    {
      title: t('pages.admins.username'),
      dataIndex: 'username',
      key: 'username',
      render: (value: string, row) => (
        <Space size={10}>
          <span className="admins-avatar" aria-hidden>
            <TeamOutlined aria-hidden />
          </span>
          <Space direction="vertical" size={0}>
            <Typography.Text strong>{value}</Typography.Text>
            <Typography.Text type="secondary" className="admins-id">
              #{row.id}
            </Typography.Text>
          </Space>
        </Space>
      ),
    },
    {
      title: t('pages.admins.role'),
      dataIndex: 'role',
      key: 'role',
      width: 170,
      render: (role: Role) => <Tag color={ROLE_COLORS[role]}>{t(roleLabelKey(role))}</Tag>,
    },
    {
      title: t('pages.admins.permissions'),
      dataIndex: 'permissions',
      key: 'permissions',
      render: (permissions: string[], row) =>
        row.role === 'full_access' ? (
          <Typography.Text type="secondary">{t('pages.admins.adminFullAccess')}</Typography.Text>
        ) : permissions.length === 0 ? (
          <Typography.Text type="secondary">—</Typography.Text>
        ) : (
          <Space size={[4, 4]} wrap>
            {permissions.slice(0, 4).map((key) => (
              <Tag key={key} className="admins-perm-tag">
                {key}
              </Tag>
            ))}
            {permissions.length > 4 && (
              <Tooltip title={permissions.join(', ')}>
                <Tag>+{permissions.length - 4}</Tag>
              </Tooltip>
            )}
          </Space>
        ),
    },
    {
      title: '',
      key: 'actions',
      width: 96,
      align: 'right',
      render: (_, row) => {
        const allowed = canManage(row);
        return (
          <Space size={4}>
            <Button
              size="small"
              type="text"
              aria-label={t('edit')}
              disabled={!allowed}
              icon={<EditOutlined aria-hidden />}
              onClick={() => openEdit(row)}
            />
            <Popconfirm
              title={t('pages.admins.deleteConfirm')}
              okText={t('pages.admins.delete')}
              cancelText={t('cancel')}
              onConfirm={() => void del(row.id)}
              disabled={!allowed}
            >
              <Button
                size="small"
                type="text"
                danger
                aria-label={t('delete')}
                icon={<DeleteOutlined aria-hidden />}
                disabled={!allowed}
              />
            </Popconfirm>
          </Space>
        );
      },
    },
  ];

  const roleOptions = ROLE_ORDER.filter(
    (role) => isFullAccess || (role !== 'full_access' && role !== 'sudo'),
  ).map((role) => ({ value: role, label: t(roleLabelKey(role)) }));

  const toolbar = (
    <div className="admins-toolbar">
      <div className="admins-toolbar-title">
        <SafetyCertificateOutlined aria-hidden />
        <span>{t('pages.admins.title')}</span>
      </div>
      <div className="admins-toolbar-actions">
        <Input
          allowClear
          size="small"
          className="admins-search"
          prefix={<SearchOutlined aria-hidden />}
          aria-label={t('pages.admins.searchPlaceholder')}
          placeholder={t('pages.admins.searchPlaceholder')}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        {mayEdit && (
          <Button type="primary" icon={<PlusOutlined aria-hidden />} onClick={openCreate}>
            {t('pages.admins.add')}
          </Button>
        )}
      </div>
    </div>
  );

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      <Layout className={pageClass}>
        <AppSidebar />
        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area">
            <Spin
              aria-live="off"
              spinning={!fetched && mayView}
              delay={200}
              description={t('loading')}
              size="large"
            >
              {!mayView ? (
                <Result status="403" title={t('pages.admins.noAccess')} />
              ) : fetchError ? (
                <Result
                  status="error"
                  title={t('somethingWentWrong')}
                  subTitle={fetchError}
                  extra={
                    <Button type="primary" onClick={() => void refetch()}>
                      {t('refresh')}
                    </Button>
                  }
                />
              ) : (
                <Row gutter={[isMobile ? 8 : 16, isMobile ? 8 : 12]}>
                  <Col span={24}>
                    <Card size="small" hoverable className="summary-card admins-summary">
                      <Row gutter={[16, 12]}>
                        {ROLE_ORDER.map((role) => (
                          <Col key={role} xs={12} md={6}>
                            <Statistic
                              title={t(
                                `pages.admins.summary${role === 'full_access' ? 'FullAccess' : role === 'sudo' ? 'Sudo' : role === 'reseller' ? 'Reseller' : 'Standard'}`,
                              )}
                              value={counts[role]}
                              prefix={<TeamOutlined aria-hidden />}
                            />
                          </Col>
                        ))}
                      </Row>
                    </Card>
                  </Col>
                  <Col span={24}>
                    <Card size="small" hoverable title={toolbar} className="admins-card">
                      <Table<AdminView>
                        rowKey="id"
                        columns={columns}
                        dataSource={visibleAdmins}
                        loading={loading}
                        pagination={false}
                        size="middle"
                        scroll={{ x: 720 }}
                      />
                    </Card>
                  </Col>
                </Row>
              )}
            </Spin>
          </Layout.Content>
        </Layout>
      </Layout>

      <Modal
        open={draft !== null}
        title={draft?.id ? t('pages.admins.editAdmin') : t('pages.admins.add')}
        onCancel={() => setDraft(null)}
        onOk={() => void save()}
        okText={t('pages.admins.save')}
        cancelText={t('pages.admins.cancel')}
        confirmLoading={saving}
        width={640}
        destroyOnHidden
      >
        {draft && (
          <Space direction="vertical" size="middle" style={{ width: '100%', paddingTop: 8 }}>
            <Row gutter={12}>
              <Col xs={24} sm={12}>
                <Typography.Text>{t('pages.admins.username')}</Typography.Text>
                <Input
                  aria-label={t('pages.admins.username')}
                  value={draft.username}
                  autoComplete="off"
                  onChange={(e) => setDraft({ ...draft, username: e.target.value })}
                />
              </Col>
              <Col xs={24} sm={12}>
                <Typography.Text>{t('pages.admins.password')}</Typography.Text>
                <Input.Password
                  aria-label={t('pages.admins.password')}
                  value={draft.password}
                  autoComplete="new-password"
                  placeholder={draft.id ? t('pages.admins.passwordHint') : undefined}
                  onChange={(e) => setDraft({ ...draft, password: e.target.value })}
                />
              </Col>
            </Row>
            <div>
              <Typography.Text>{t('pages.admins.role')}</Typography.Text>
              <Select<Role>
                aria-label={t('pages.admins.role')}
                style={{ width: '100%' }}
                value={draft.role}
                options={roleOptions}
                onChange={(role) =>
                  setDraft({
                    ...draft,
                    role,
                    permissions: [...ROLE_DEFAULTS[role]],
                  })
                }
              />
              <Typography.Text type="secondary" className="admins-role-hint">
                {t(roleDescKey(draft.role))}
              </Typography.Text>
            </div>
            <div>
              <Typography.Text>{t('pages.admins.permissions')}</Typography.Text>
              {draft.role === 'full_access' ? (
                <Alert
                  style={{ marginTop: 6 }}
                  type="info"
                  showIcon
                  title={t('pages.admins.adminFullAccess')}
                />
              ) : (
                <>
                  <Typography.Text type="secondary" className="admins-role-hint">
                    {t('pages.admins.defaultHint')}
                  </Typography.Text>
                  <div className="admins-permission-groups">
                    {PERMISSION_GROUPS.map((group) => (
                      <div key={group.family} className="admins-permission-group">
                        <Typography.Text strong>{t(group.family)}</Typography.Text>
                        <Checkbox.Group
                          value={draft.permissions}
                          onChange={(values) => {
                            const selected = values as string[];
                            const others = draft.permissions.filter(
                              (key) => !group.keys.includes(key),
                            );
                            setDraft({ ...draft, permissions: [...others, ...selected] });
                          }}
                        >
                          {group.keys.map((key) => (
                            <Checkbox key={key} value={key}>
                              {key.endsWith('.view')
                                ? t('pages.admins.view')
                                : t('pages.admins.manage')}
                            </Checkbox>
                          ))}
                        </Checkbox.Group>
                      </div>
                    ))}
                  </div>
                </>
              )}
            </div>
          </Space>
        )}
      </Modal>
    </ConfigProvider>
  );
}
