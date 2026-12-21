import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Card,
  Checkbox,
  ConfigProvider,
  Input,
  Layout,
  Modal,
  Popconfirm,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Typography,
  message,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  DeleteOutlined,
  EditOutlined,
  PlusOutlined,
  SafetyCertificateOutlined,
} from '@ant-design/icons';

import { useTheme } from '@/hooks/useTheme';
import AppSidebar from '@/layouts/AppSidebar';
import { useAdminsQuery } from '@/api/queries/useAdminsQuery';
import { useAdminMutations } from '@/api/queries/useAdminMutations';
import { useCurrentAdmin } from '@/api/queries/useCurrentAdmin';
import type { AdminView } from '@/schemas/api/admin';
import './AdminsPage.css';

type Role = 'admin' | 'operator';

interface Draft {
  id?: number;
  username: string;
  password: string;
  role: Role;
  permissions: string[];
}

const EMPTY_DRAFT: Draft = { username: '', password: '', role: 'operator', permissions: [] };

const PERMISSION_GROUPS: { family: string; keys: string[] }[] = [
  { family: 'menu.dashboard', keys: ['dashboard.view'] },
  { family: 'menu.inbounds', keys: ['inbounds.view', 'inbounds.edit'] },
  { family: 'menu.clients', keys: ['clients.view', 'clients.edit'] },
  { family: 'menu.nodes', keys: ['nodes.view', 'nodes.edit'] },
  { family: 'menu.hosts', keys: ['hosts.view', 'hosts.edit'] },
  { family: 'menu.outbounds', keys: ['xray.view', 'xray.edit'] },
  { family: 'menu.settings', keys: ['settings.view', 'settings.edit'] },
  { family: 'menu.admins', keys: ['admins.view', 'admins.edit'] },
  { family: 'pages.settings.externalApps', keys: ['external_apps.view', 'external_apps.edit'] },
  { family: 'menu.tunnels', keys: ['virtual_tunnels.view', 'virtual_tunnels.edit'] },
  { family: 'menu.apiDocs', keys: ['api_docs.view'] },
];

export default function AdminsPage() {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { can } = useCurrentAdmin();
  const mayEdit = can('admins.edit');
  const { admins, loading, fetched, fetchError } = useAdminsQuery();
  const { add, update, remove, saving } = useAdminMutations();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [draft, setDraft] = useState<Draft | null>(null);

  const pageClass = useMemo(() => {
    const classes = ['admins-page'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  const togglePermission = (key: string, checked: boolean) => {
    setDraft((prev) =>
      prev
        ? {
            ...prev,
            permissions: checked
              ? [...prev.permissions.filter((k) => k !== key), key]
              : prev.permissions.filter((k) => k !== key),
          }
        : prev,
    );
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
      permissions: draft.role === 'admin' ? [] : draft.permissions,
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
      render: (value: string) => <Typography.Text strong>{value}</Typography.Text>,
    },
    {
      title: t('pages.admins.role'),
      dataIndex: 'role',
      key: 'role',
      render: (role: Role) => (
        <Tag color={role === 'admin' ? 'gold' : 'blue'}>
          {t(role === 'admin' ? 'pages.admins.roleAdmin' : 'pages.admins.roleOperator')}
        </Tag>
      ),
    },
    {
      title: t('pages.admins.permissions'),
      dataIndex: 'permissions',
      key: 'permissions',
      render: (permissions: string[], row) =>
        row.role === 'admin' ? (
          <Typography.Text type="secondary">{t('pages.admins.adminFullAccess')}</Typography.Text>
        ) : (
          <Space size={[4, 4]} wrap>
            {permissions.length === 0 ? (
              <Typography.Text type="secondary">—</Typography.Text>
            ) : (
              permissions.map((key) => <Tag key={key}>{key}</Tag>)
            )}
          </Space>
        ),
    },
    {
      title: '',
      key: 'actions',
      width: 110,
      render: (_, row) => (
        <Space>
          <Button
            size="small"
            icon={<EditOutlined aria-hidden />}
            disabled={!mayEdit}
            onClick={() =>
              setDraft({
                id: row.id,
                username: row.username,
                password: '',
                role: row.role,
                permissions: [...row.permissions],
              })
            }
          />
          <Popconfirm
            title={t('pages.admins.deleteConfirm')}
            okText={t('pages.admins.delete')}
            onConfirm={() => void del(row.id)}
            disabled={!mayEdit}
          >
            <Button size="small" danger icon={<DeleteOutlined aria-hidden />} disabled={!mayEdit} />
          </Popconfirm>
        </Space>
      ),
    },
  ];

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      <Layout className={pageClass}>
        <AppSidebar />
        <Layout className="content-shell">
          <Layout.Content className="content-area">
            <div className="admins-inner">
              <div className="admins-header">
                <div>
                  <Typography.Title level={3} className="admins-title">
                    <SafetyCertificateOutlined aria-hidden className="admins-title-icon" />{' '}
                    {t('pages.admins.title')}
                  </Typography.Title>
                  <Typography.Text type="secondary">{t('pages.admins.intro')}</Typography.Text>
                </div>
                <Button
                  type="primary"
                  icon={<PlusOutlined aria-hidden />}
                  disabled={!mayEdit}
                  onClick={() => setDraft({ ...EMPTY_DRAFT })}
                >
                  {t('pages.admins.add')}
                </Button>
              </div>

              <Spin aria-live="off" spinning={!fetched || loading} delay={200}>
                {fetchError ? (
                  <Typography.Text type="danger">{fetchError}</Typography.Text>
                ) : (
                  <Table<AdminView>
                    rowKey="id"
                    columns={columns}
                    dataSource={admins}
                    pagination={false}
                    size="middle"
                    scroll={{ x: true }}
                  />
                )}
              </Spin>
            </div>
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
        destroyOnHidden
      >
        {draft && (
          <Space direction="vertical" size="middle" style={{ width: '100%', paddingTop: 8 }}>
            <div>
              <Typography.Text>{t('pages.admins.username')}</Typography.Text>
              <Input
                aria-label={t('pages.admins.username')}
                value={draft.username}
                autoComplete="off"
                onChange={(e) => setDraft({ ...draft, username: e.target.value })}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.admins.password')}</Typography.Text>
              <Input.Password
                aria-label={t('pages.admins.password')}
                value={draft.password}
                autoComplete="new-password"
                placeholder={draft.id ? t('pages.admins.passwordHint') : undefined}
                onChange={(e) => setDraft({ ...draft, password: e.target.value })}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.admins.role')}</Typography.Text>
              <Select<Role>
                aria-label={t('pages.admins.role')}
                style={{ width: '100%' }}
                value={draft.role}
                onChange={(role) => setDraft({ ...draft, role })}
                options={[
                  { value: 'operator', label: t('pages.admins.roleOperator') },
                  { value: 'admin', label: t('pages.admins.roleAdmin') },
                ]}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.admins.permissions')}</Typography.Text>
              {draft.role === 'admin' ? (
                <div>
                  <Typography.Text type="secondary">
                    {t('pages.admins.adminFullAccess')}
                  </Typography.Text>
                </div>
              ) : (
                <Card size="small" styles={{ body: { padding: 12 } }}>
                  {PERMISSION_GROUPS.map((group) => (
                    <div key={group.family} className="admins-permission-group">
                      <Typography.Text strong>{t(group.family)}</Typography.Text>
                      <div>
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
                            <Checkbox
                              key={key}
                              value={key}
                              onChange={(e) => togglePermission(key, e.target.checked)}
                            >
                              {key.endsWith('.view')
                                ? t('pages.admins.view')
                                : t('pages.admins.manage')}
                            </Checkbox>
                          ))}
                        </Checkbox.Group>
                      </div>
                    </div>
                  ))}
                </Card>
              )}
            </div>
          </Space>
        )}
      </Modal>
    </ConfigProvider>
  );
}
