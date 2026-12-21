import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Input,
  Modal,
  Popconfirm,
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

import { useCurrentAdmin } from '@/api/queries/useCurrentAdmin';
import { useExternalAppsQuery, useExternalAppLogs } from '@/api/queries/useExternalAppsQuery';
import {
  useExternalAppMutations,
  type ExternalAppPayload,
} from '@/api/queries/useExternalAppMutations';
import type { ExternalApp } from '@/schemas/api/externalApp';
import './ExternalAppsTab.css';

interface Draft extends ExternalAppPayload {
  id?: number;
}

const EMPTY_DRAFT: Draft = {
  name: '',
  command: '',
  args: '',
  workDir: '',
  env: '',
  autoStart: false,
};

export default function ExternalAppsTab() {
  const { t } = useTranslation();
  const { can } = useCurrentAdmin();
  const mayEdit = can('external_apps.edit');
  const { apps, statuses, loading, fetched, fetchError } = useExternalAppsQuery();
  const { start, stop, restart, add, update, remove } = useExternalAppMutations();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [logsId, setLogsId] = useState<number | null>(null);
  const { log, loading: logsLoading } = useExternalAppLogs(logsId);

  const statusById = useMemo(
    () => new Map(statuses.map((status) => [status.id, status])),
    [statuses],
  );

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
    if (!draft.name.trim() || !draft.command.trim()) {
      messageApi.error(t('pages.externalApps.name'));
      return;
    }
    const payload: ExternalAppPayload = {
      name: draft.name.trim(),
      command: draft.command.trim(),
      args: draft.args,
      workDir: draft.workDir,
      env: draft.env,
      autoStart: draft.autoStart,
    };
    const res = draft.id ? await update(draft.id, payload) : await add(payload);
    if (res?.success) {
      messageApi.success(t(draft.id ? 'pages.externalApps.updated' : 'pages.externalApps.created'));
      setDraft(null);
    } else {
      messageApi.error(res?.msg || t('somethingWentWrong'));
    }
  };

  const columns: ColumnsType<ExternalApp> = [
    {
      title: t('pages.externalApps.name'),
      dataIndex: 'name',
      key: 'name',
      render: (value: string, row) => (
        <Space direction="vertical" size={0}>
          <Typography.Text strong>{value}</Typography.Text>
          <Typography.Text type="secondary" className="external-apps-command">
            {row.command} {row.args}
          </Typography.Text>
        </Space>
      ),
    },
    {
      title: t('pages.externalApps.status'),
      key: 'status',
      width: 150,
      render: (_, row) => {
        const status = statusById.get(row.id);
        if (!status?.running) {
          return (
            <Space direction="vertical" size={0}>
              <Tag>{t('pages.externalApps.stopped')}</Tag>
              {status && status.exitCode !== 0 && (
                <Typography.Text type="danger" className="external-apps-command">
                  exit {status.exitCode}
                </Typography.Text>
              )}
            </Space>
          );
        }
        return (
          <Tag color="green">
            {t('pages.externalApps.running')} · pid {status.pid}
          </Tag>
        );
      },
    },
    {
      title: t('pages.externalApps.autoStart'),
      dataIndex: 'autoStart',
      key: 'autoStart',
      width: 110,
      render: (value: boolean) => (value ? <Tag color="blue">{t('enable')}</Tag> : '—'),
    },
    {
      title: '',
      key: 'actions',
      width: 260,
      render: (_, row) => {
        const running = statusById.get(row.id)?.running ?? false;
        return (
          <Space wrap>
            {running ? (
              <Button
                size="small"
                icon={<StopOutlined aria-hidden />}
                disabled={!mayEdit}
                onClick={() => void act(() => stop(row.id), 'pages.externalApps.stoppedMsg')}
              >
                {t('pages.externalApps.stop')}
              </Button>
            ) : (
              <Button
                size="small"
                type="primary"
                icon={<CaretRightOutlined aria-hidden />}
                disabled={!mayEdit}
                onClick={() => void act(() => start(row.id), 'pages.externalApps.started')}
              >
                {t('pages.externalApps.start')}
              </Button>
            )}
            <Tooltip title={t('pages.externalApps.restart')}>
              <Button
                size="small"
                icon={<ReloadOutlined aria-hidden />}
                disabled={!mayEdit}
                onClick={() => void act(() => restart(row.id), 'pages.externalApps.restarted')}
              />
            </Tooltip>
            <Tooltip title={t('pages.externalApps.logs')}>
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
              onClick={() => setDraft({ ...row })}
            />
            <Popconfirm
              title={t('pages.externalApps.deleteConfirm')}
              onConfirm={() => void act(() => remove(row.id), 'pages.externalApps.deleted')}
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
    <div className="external-apps-tab">
      {messageContextHolder}
      <div className="external-apps-header">
        <div>
          <Typography.Title level={4}>{t('pages.externalApps.title')}</Typography.Title>
          <Typography.Text type="secondary">{t('pages.externalApps.intro')}</Typography.Text>
        </div>
        <Button
          type="primary"
          icon={<PlusOutlined aria-hidden />}
          disabled={!mayEdit}
          onClick={() => setDraft({ ...EMPTY_DRAFT })}
        >
          {t('pages.externalApps.add')}
        </Button>
      </div>

      {fetchError && <Typography.Text type="danger">{fetchError}</Typography.Text>}
      <Table<ExternalApp>
        rowKey="id"
        loading={!fetched || loading}
        columns={columns}
        dataSource={apps}
        pagination={false}
        size="middle"
        scroll={{ x: true }}
      />

      <Modal
        open={draft !== null}
        title={draft?.id ? t('pages.externalApps.edit') : t('pages.externalApps.add')}
        onCancel={() => setDraft(null)}
        onOk={() => void save()}
        okText={t('pages.externalApps.save')}
        cancelText={t('pages.externalApps.cancel')}
        width={640}
      >
        {draft && (
          <Space direction="vertical" size="middle" style={{ width: '100%', paddingTop: 8 }}>
            <div>
              <Typography.Text>{t('pages.externalApps.name')}</Typography.Text>
              <Input
                aria-label={t('pages.externalApps.name')}
                value={draft.name}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.externalApps.command')}</Typography.Text>
              <Input
                aria-label={t('pages.externalApps.command')}
                value={draft.command}
                placeholder="/usr/bin/my-bot"
                onChange={(e) => setDraft({ ...draft, command: e.target.value })}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.externalApps.args')}</Typography.Text>
              <Input
                aria-label={t('pages.externalApps.args')}
                value={draft.args}
                placeholder="--port 9000"
                onChange={(e) => setDraft({ ...draft, args: e.target.value })}
              />
              <Typography.Text type="secondary" className="external-apps-hint">
                {t('pages.externalApps.argsHint')}
              </Typography.Text>
            </div>
            <div>
              <Typography.Text>{t('pages.externalApps.workDir')}</Typography.Text>
              <Input
                aria-label={t('pages.externalApps.workDir')}
                value={draft.workDir}
                onChange={(e) => setDraft({ ...draft, workDir: e.target.value })}
              />
            </div>
            <div>
              <Typography.Text>{t('pages.externalApps.env')}</Typography.Text>
              <Input.TextArea
                aria-label={t('pages.externalApps.env')}
                rows={3}
                value={draft.env}
                placeholder="KEY=value"
                onChange={(e) => setDraft({ ...draft, env: e.target.value })}
              />
              <Typography.Text type="secondary" className="external-apps-hint">
                {t('pages.externalApps.envHint')}
              </Typography.Text>
            </div>
            <Space>
              <Switch
                aria-label={t('pages.externalApps.autoStart')}
                checked={draft.autoStart}
                onChange={(autoStart) => setDraft({ ...draft, autoStart })}
              />
              <Typography.Text>{t('pages.externalApps.autoStart')}</Typography.Text>
            </Space>
          </Space>
        )}
      </Modal>

      <Modal
        open={logsId !== null}
        title={t('pages.externalApps.logs')}
        footer={null}
        width={820}
        onCancel={() => setLogsId(null)}
      >
        <pre className="external-apps-log">
          {logsLoading && !log ? t('loading') : log || t('pages.externalApps.noLogs')}
        </pre>
      </Modal>
    </div>
  );
}
