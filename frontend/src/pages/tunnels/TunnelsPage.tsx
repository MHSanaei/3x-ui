import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  ConfigProvider,
  Input,
  InputNumber,
  Layout,
  Modal,
  Popconfirm,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Tooltip,
  Typography,
  message,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  CaretRightOutlined,
  DeleteOutlined,
  EditOutlined,
  FileTextOutlined,
  PlusOutlined,
  ReloadOutlined,
  StopOutlined,
} from '@ant-design/icons';

import { useTheme } from '@/hooks/useTheme';
import AppSidebar from '@/layouts/AppSidebar';
import { useCurrentAdmin } from '@/api/queries/useCurrentAdmin';
import { useVirtualTunnelsQuery, useVirtualTunnelLogs } from '@/api/queries/useVirtualTunnelsQuery';
import {
  useVirtualTunnelMutations,
  type VirtualTunnelPayload,
} from '@/api/queries/useVirtualTunnelMutations';
import type { VirtualTunnel } from '@/schemas/api/virtualTunnel';
import './TunnelsPage.css';

type FieldType = 'number' | 'text' | 'password' | 'select';

interface FieldDef {
  key: string;
  type: FieldType;
  options?: string[];
  fallback: string | number;
}

const PROTOCOLS = ['openvpn', 'l2tp', 'pptp', 'ikev2', 'anyconnect'] as const;

const PROTOCOL_COLORS: Record<string, string> = {
  openvpn: 'green',
  l2tp: 'blue',
  pptp: 'orange',
  ikev2: 'purple',
  anyconnect: 'cyan',
};

const PROTOCOL_FIELDS: Record<string, FieldDef[]> = {
  openvpn: [
    { key: 'port', type: 'number', fallback: 11940 },
    { key: 'transport', type: 'select', options: ['udp', 'tcp'], fallback: 'udp' },
    { key: 'ipv4PoolCidr', type: 'text', fallback: '10.66.0.0/16' },
    { key: 'dnsServers', type: 'text', fallback: '1.1.1.1' },
  ],
  l2tp: [
    { key: 'ipv4PoolCidr', type: 'text', fallback: '10.67.0.0/16' },
    { key: 'dnsServers', type: 'text', fallback: '1.1.1.1' },
    { key: 'username', type: 'text', fallback: 'vpnuser' },
    { key: 'password', type: 'password', fallback: '' },
    { key: 'ipsecPsk', type: 'password', fallback: '' },
  ],
  pptp: [
    { key: 'ipv4PoolCidr', type: 'text', fallback: '10.68.0.0/24' },
    { key: 'dnsServers', type: 'text', fallback: '1.1.1.1' },
    { key: 'username', type: 'text', fallback: 'vpnuser' },
    { key: 'password', type: 'password', fallback: '' },
  ],
  ikev2: [
    { key: 'ipv4PoolCidr', type: 'text', fallback: '10.70.0.0/16' },
    { key: 'dnsServers', type: 'text', fallback: '1.1.1.1' },
    { key: 'username', type: 'text', fallback: 'vpnuser' },
    { key: 'password', type: 'password', fallback: '' },
    { key: 'psk', type: 'password', fallback: '' },
  ],
  anyconnect: [
    { key: 'port', type: 'number', fallback: 44430 },
    { key: 'ipv4PoolCidr', type: 'text', fallback: '10.71.0.0/16' },
    { key: 'dnsServers', type: 'text', fallback: '1.1.1.1' },
    { key: 'username', type: 'text', fallback: 'vpnuser' },
    { key: 'password', type: 'password', fallback: '' },
  ],
};

interface Draft {
  id?: number;
  name: string;
  protocol: string;
  autoStart: boolean;
  values: Record<string, string>;
}

function randomPassword(): string {
  const bytes = new Uint8Array(12);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(36).padStart(2, '0'))
    .join('')
    .slice(0, 16);
}

function defaultsFor(protocol: string): Record<string, string> {
  const values: Record<string, string> = {};
  for (const field of PROTOCOL_FIELDS[protocol] ?? []) {
    values[field.key] = field.type === 'password' ? randomPassword() : String(field.fallback);
  }
  return values;
}

export default function TunnelsPage() {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { can } = useCurrentAdmin();
  const mayEdit = can('virtual_tunnels.edit');
  const { tunnels, statuses, loading, fetched, fetchError } = useVirtualTunnelsQuery();
  const { start, stop, restart, add, update, remove } = useVirtualTunnelMutations();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [logsId, setLogsId] = useState<number | null>(null);
  const { log, loading: logsLoading } = useVirtualTunnelLogs(logsId);

  const statusById = useMemo(
    () => new Map(statuses.map((status) => [status.id, status])),
    [statuses],
  );

  const pageClass = useMemo(() => {
    const classes = ['tunnels-page'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  const act = async (
    run: () => Promise<{ success?: boolean; msg?: string } | undefined>,
    okKey: string,
  ) => {
    const res = await run();
    if (res?.success) messageApi.success(t(okKey));
    else messageApi.error(res?.msg || t('somethingWentWrong'));
  };

  const save = async () => {
    if (!draft) return;
    if (!draft.name.trim()) {
      messageApi.error(t('pages.tunnels.name'));
      return;
    }
    const config: Record<string, unknown> = {};
    for (const field of PROTOCOL_FIELDS[draft.protocol] ?? []) {
      const raw = draft.values[field.key] ?? '';
      config[field.key] = field.type === 'number' ? Number(raw) : raw;
    }
    const payload: VirtualTunnelPayload = {
      name: draft.name.trim(),
      protocol: draft.protocol,
      config: JSON.stringify(config),
      autoStart: draft.autoStart,
    };
    const res = draft.id ? await update(draft.id, payload) : await add(payload);
    if (res?.success) {
      messageApi.success(t(draft.id ? 'pages.tunnels.updated' : 'pages.tunnels.created'));
      setDraft(null);
    } else {
      messageApi.error(res?.msg || t('somethingWentWrong'));
    }
  };

  const edit = (row: VirtualTunnel) => {
    let parsed: Record<string, unknown> = {};
    try {
      parsed = JSON.parse(row.config || '{}') as Record<string, unknown>;
    } catch {
      parsed = {};
    }
    const values = defaultsFor(row.protocol);
    for (const field of PROTOCOL_FIELDS[row.protocol] ?? []) {
      const value = parsed[field.key];
      if (value !== undefined && value !== null && value !== '') values[field.key] = String(value);
    }
    setDraft({
      id: row.id,
      name: row.name,
      protocol: row.protocol,
      autoStart: row.autoStart,
      values,
    });
  };

  const columns: ColumnsType<VirtualTunnel> = [
    {
      title: t('pages.tunnels.name'),
      dataIndex: 'name',
      key: 'name',
      render: (value: string, row) => (
        <Space direction="vertical" size={0}>
          <Typography.Text strong>{value}</Typography.Text>
          <Tag color={PROTOCOL_COLORS[row.protocol] ?? 'default'}>{row.protocol}</Tag>
        </Space>
      ),
    },
    {
      title: t('pages.tunnels.status'),
      key: 'status',
      width: 170,
      render: (_, row) => {
        const status = statusById.get(row.id);
        if (!status?.running) {
          return (
            <Space direction="vertical" size={0}>
              <Tag>{t('pages.tunnels.stopped')}</Tag>
              {status && status.exitCode !== 0 && (
                <Typography.Text type="danger" className="tunnels-mono">
                  exit {status.exitCode}
                </Typography.Text>
              )}
            </Space>
          );
        }
        return (
          <Tag color="green">
            {t('pages.tunnels.running')} · pid {status.pid}
          </Tag>
        );
      },
    },
    {
      title: t('pages.tunnels.autoStart'),
      dataIndex: 'autoStart',
      key: 'autoStart',
      width: 110,
      render: (value: boolean) => (value ? <Tag color="blue">{t('enable')}</Tag> : '—'),
    },
    {
      title: '',
      key: 'actions',
      width: 280,
      render: (_, row) => {
        const running = statusById.get(row.id)?.running ?? false;
        return (
          <Space wrap>
            {running ? (
              <Button
                size="small"
                icon={<StopOutlined aria-hidden />}
                disabled={!mayEdit}
                onClick={() => void act(() => stop(row.id), 'pages.tunnels.stoppedMsg')}
              >
                {t('pages.tunnels.stop')}
              </Button>
            ) : (
              <Button
                size="small"
                type="primary"
                icon={<CaretRightOutlined aria-hidden />}
                disabled={!mayEdit}
                onClick={() => void act(() => start(row.id), 'pages.tunnels.started')}
              >
                {t('pages.tunnels.start')}
              </Button>
            )}
            <Tooltip title={t('pages.tunnels.restart')}>
              <Button
                size="small"
                icon={<ReloadOutlined aria-hidden />}
                disabled={!mayEdit}
                onClick={() => void act(() => restart(row.id), 'pages.tunnels.restarted')}
              />
            </Tooltip>
            <Tooltip title={t('pages.tunnels.logs')}>
              <Button
                size="small"
                icon={<FileTextOutlined aria-hidden />}
                onClick={() => setLogsId(row.id)}
              />
            </Tooltip>
            <Button
              size="small"
              icon={<EditOutlined aria-hidden />}
              disabled={!mayEdit}
              onClick={() => edit(row)}
            />
            <Popconfirm
              title={t('pages.tunnels.deleteConfirm')}
              okText={t('delete')}
              onConfirm={() => void act(() => remove(row.id), 'pages.tunnels.deleted')}
              disabled={!mayEdit}
            >
              <Button
                size="small"
                danger
                icon={<DeleteOutlined aria-hidden />}
                disabled={!mayEdit}
              />
            </Popconfirm>
          </Space>
        );
      },
    },
  ];

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      <Layout className={pageClass}>
        <AppSidebar />
        <Layout className="content-shell">
          <Layout.Content className="content-area">
            <div className="tunnels-inner">
              <div className="tunnels-header">
                <div>
                  <Typography.Title level={3} className="tunnels-title">
                    {t('pages.tunnels.title')}
                  </Typography.Title>
                  <Typography.Text type="secondary">{t('pages.tunnels.intro')}</Typography.Text>
                </div>
                <Button
                  type="primary"
                  icon={<PlusOutlined aria-hidden />}
                  disabled={!mayEdit}
                  onClick={() =>
                    setDraft({
                      name: '',
                      protocol: 'openvpn',
                      autoStart: false,
                      values: defaultsFor('openvpn'),
                    })
                  }
                >
                  {t('pages.tunnels.add')}
                </Button>
              </div>

              {fetchError && <Typography.Text type="danger">{fetchError}</Typography.Text>}
              <Table<VirtualTunnel>
                rowKey="id"
                loading={!fetched || loading}
                columns={columns}
                dataSource={tunnels}
                pagination={false}
                size="middle"
                scroll={{ x: true }}
              />
            </div>
          </Layout.Content>
        </Layout>
      </Layout>

      <Modal
        open={draft !== null}
        title={draft?.id ? t('pages.tunnels.edit') : t('pages.tunnels.add')}
        onCancel={() => setDraft(null)}
        onOk={() => void save()}
        okText={t('pages.tunnels.save')}
        cancelText={t('pages.tunnels.cancel')}
        width={640}
      >
        {draft && (
          <Space direction="vertical" size="middle" style={{ width: '100%', paddingTop: 8 }}>
            <Alert type="info" showIcon title={t('pages.tunnels.daemonHint')} />
            <div>
              <Typography.Text>{t('pages.tunnels.name')}</Typography.Text>
              <Input
                aria-label={t('pages.tunnels.name')}
                value={draft.name}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.tunnels.protocol')}</Typography.Text>
              <Select
                aria-label={t('pages.tunnels.protocol')}
                style={{ width: '100%' }}
                value={draft.protocol}
                onChange={(protocol) =>
                  setDraft({ ...draft, protocol, values: defaultsFor(protocol) })
                }
                options={PROTOCOLS.map((protocol) => ({ value: protocol, label: protocol }))}
              />
            </div>
            {(PROTOCOL_FIELDS[draft.protocol] ?? []).map((field) => (
              <div key={field.key}>
                <Typography.Text>{t(`pages.tunnels.fields.${field.key}`)}</Typography.Text>
                {field.type === 'select' ? (
                  <Select
                    aria-label={t(`pages.tunnels.fields.${field.key}`)}
                    style={{ width: '100%' }}
                    value={draft.values[field.key]}
                    onChange={(value) =>
                      setDraft({ ...draft, values: { ...draft.values, [field.key]: value } })
                    }
                    options={(field.options ?? []).map((option) => ({
                      value: option,
                      label: option,
                    }))}
                  />
                ) : field.type === 'number' ? (
                  <InputNumber
                    aria-label={t(`pages.tunnels.fields.${field.key}`)}
                    style={{ width: '100%' }}
                    value={draft.values[field.key] ? Number(draft.values[field.key]) : null}
                    onChange={(value) =>
                      setDraft({
                        ...draft,
                        values: {
                          ...draft.values,
                          [field.key]: value == null ? '' : String(value),
                        },
                      })
                    }
                  />
                ) : field.type === 'password' ? (
                  <Input.Password
                    aria-label={t(`pages.tunnels.fields.${field.key}`)}
                    value={draft.values[field.key]}
                    onChange={(e) =>
                      setDraft({
                        ...draft,
                        values: { ...draft.values, [field.key]: e.target.value },
                      })
                    }
                  />
                ) : (
                  <Input
                    aria-label={t(`pages.tunnels.fields.${field.key}`)}
                    value={draft.values[field.key]}
                    onChange={(e) =>
                      setDraft({
                        ...draft,
                        values: { ...draft.values, [field.key]: e.target.value },
                      })
                    }
                  />
                )}
              </div>
            ))}
            <Space>
              <Switch
                aria-label={t('pages.tunnels.autoStart')}
                checked={draft.autoStart}
                onChange={(autoStart) => setDraft({ ...draft, autoStart })}
              />
              <Typography.Text>{t('pages.tunnels.autoStart')}</Typography.Text>
            </Space>
          </Space>
        )}
      </Modal>

      <Modal
        open={logsId !== null}
        title={t('pages.tunnels.logs')}
        footer={null}
        width={820}
        onCancel={() => setLogsId(null)}
      >
        <pre className="tunnels-log">
          {logsLoading && !log ? t('loading') : log || t('pages.tunnels.noLogs')}
        </pre>
      </Modal>
    </ConfigProvider>
  );
}
