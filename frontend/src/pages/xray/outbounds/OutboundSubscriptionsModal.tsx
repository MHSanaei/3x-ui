import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useQueryClient } from '@tanstack/react-query';
import { Alert, Button, Modal, Popconfirm, Space, Switch, Table, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  ArrowDownOutlined,
  ArrowUpOutlined,
  CheckCircleOutlined,
  DeleteOutlined,
  EditOutlined,
  ReloadOutlined,
  WarningOutlined,
} from '@ant-design/icons';

import { useOutboundSubscriptions } from '@/api/queries/useOutboundSubscriptions';
import { keys } from '@/api/queryKeys';
import { useDatepicker } from '@/hooks/useDatepicker';
import type {
  OutboundSubscription,
  OutboundSubscriptionFormValues,
} from '@/schemas/outboundSubscription';
import { HttpUtil, IntlUtil } from '@/utils';
import { getMessage } from '@/utils/messageBus';

import OutboundSubscriptionForm, { subscriptionFormValues } from './OutboundSubscriptionForm';

const SUBS_URL = '/panel/api/xray/outbound-subs';

interface OutboundSubscriptionsModalProps {
  open: boolean;
  isMobile: boolean;
  onClose: () => void;
  onOutboundsChanged?: () => void;
}

export default function OutboundSubscriptionsModal({
  open,
  isMobile,
  onClose,
  onOutboundsChanged,
}: OutboundSubscriptionsModalProps) {
  const { t } = useTranslation();
  return (
    <Modal
      title={t('pages.xray.outboundSub.title')}
      open={open}
      onCancel={onClose}
      footer={null}
      width={isMobile ? '100%' : 640}
      destroyOnHidden
    >
      <SubscriptionManager onOutboundsChanged={onOutboundsChanged} />
    </Modal>
  );
}

function SubscriptionManager({
  onOutboundsChanged,
}: Pick<OutboundSubscriptionsModalProps, 'onOutboundsChanged'>) {
  const { t } = useTranslation();
  const { datepicker } = useDatepicker();
  const queryClient = useQueryClient();
  const { data: subs, error, isFetching, refetch } = useOutboundSubscriptions();
  const [form, setForm] = useState<{ session: number; sub: OutboundSubscription | null }>({
    session: 0,
    sub: null,
  });
  const [busy, setBusy] = useState<ReadonlySet<string>>(new Set());

  const openForm = (sub: OutboundSubscription | null) =>
    setForm((prev) => ({ session: prev.session + 1, sub }));
  const leaveForm = (done: (current: typeof form) => boolean) =>
    setForm((prev) => (done(prev) ? { session: prev.session + 1, sub: null } : prev));

  const reload = () => queryClient.invalidateQueries({ queryKey: keys.xray.outboundSubs() });

  async function whileBusy(key: string, run: () => Promise<void>) {
    setBusy((prev) => new Set(prev).add(key));
    try {
      await run();
    } finally {
      setBusy((prev) => new Set([...prev].filter((other) => other !== key)));
    }
  }

  async function save(values: OutboundSubscriptionFormValues) {
    const { session, sub } = form;
    const msg = await HttpUtil.post<{ id?: number }>(sub ? `${SUBS_URL}/${sub.id}` : SUBS_URL, {
      ...values,
    });
    if (!msg.success) return;
    getMessage().success(
      t(sub ? 'pages.xray.outboundSub.toastUpdated' : 'pages.xray.outboundSub.toastAdded'),
    );
    leaveForm((current) => current.session === session);
    await reload();
    if (!sub && msg.obj?.id) await refresh(msg.obj.id);
    else onOutboundsChanged?.();
  }

  const refresh = (id: number) =>
    whileBusy(`refresh:${id}`, async () => {
      const msg = await HttpUtil.post(`${SUBS_URL}/${id}/refresh`);
      // A failed fetch is stored on the subscription, so the list changes either way.
      await reload();
      if (!msg.success) return;
      getMessage().success(t('pages.xray.outboundSub.toastRefreshed'));
      onOutboundsChanged?.();
    });

  const refreshAll = (list: OutboundSubscription[]) =>
    whileBusy('refreshAll', async () => {
      const failed: string[] = [];
      for (const sub of list) {
        const msg = await HttpUtil.post(`${SUBS_URL}/${sub.id}/refresh`, undefined, {
          silent: true,
        });
        if (!msg.success) failed.push(sub.remark || sub.tagPrefix || sub.url);
      }
      if (failed.length === 0) getMessage().success(t('pages.xray.outboundSub.toastRefreshed'));
      else
        getMessage().error(
          `${t('pages.xray.outboundSub.toastRefreshFailed')}: ${failed.join(', ')}`,
        );
      await reload();
      onOutboundsChanged?.();
    });

  const change = (id: number, action: string, body?: object, onDone?: () => void) =>
    whileBusy(`change:${id}`, async () => {
      const msg = await HttpUtil.post(`${SUBS_URL}/${id}${action}`, body);
      if (!msg.success) return;
      onDone?.();
      await reload();
      onOutboundsChanged?.();
    });

  const toggle = (sub: OutboundSubscription) =>
    change(sub.id, '', { ...subscriptionFormValues(sub), enabled: !sub.enabled });

  const remove = (id: number) =>
    change(id, '/del', undefined, () => {
      getMessage().success(t('pages.xray.outboundSub.toastDeleted'));
      leaveForm((current) => current.sub?.id === id);
    });

  const columns: ColumnsType<OutboundSubscription> = [
    {
      title: '',
      key: 'order',
      width: 56,
      render: (_, sub, index) => (
        <Space size={0}>
          <Button
            aria-label={t('pages.inbounds.form.moveUp')}
            type="text"
            size="small"
            icon={<ArrowUpOutlined aria-hidden />}
            disabled={index === 0 || busy.has(`change:${sub.id}`)}
            onClick={() => void change(sub.id, '/move', { dir: 'up' })}
          />
          <Button
            aria-label={t('pages.inbounds.form.moveDown')}
            type="text"
            size="small"
            icon={<ArrowDownOutlined aria-hidden />}
            disabled={index === (subs?.length ?? 0) - 1 || busy.has(`change:${sub.id}`)}
            onClick={() => void change(sub.id, '/move', { dir: 'down' })}
          />
        </Space>
      ),
    },
    {
      title: t('pages.xray.outboundSub.colRemark'),
      key: 'remark',
      render: (_, sub) => (
        <div>
          <div>{sub.remark || <em>{t('pages.xray.outboundSub.auto')}</em>}</div>
          {sub.tagPrefix && <div style={{ fontSize: 11, color: '#888' }}>{sub.tagPrefix}</div>}
        </div>
      ),
    },
    {
      title: t('pages.xray.Outbounds'),
      dataIndex: 'outboundCount',
      key: 'outboundCount',
      align: 'center',
      render: (count?: number) => count ?? 0,
    },
    {
      title: t('status'),
      key: 'status',
      align: 'center',
      render: (_, sub) =>
        sub.lastError ? (
          <Tooltip title={sub.lastError}>
            <WarningOutlined style={{ color: '#e04141' }} aria-label={sub.lastError} />
          </Tooltip>
        ) : (
          <Tooltip title={t('pages.xray.outboundSub.statusOk')}>
            <CheckCircleOutlined
              style={{ color: '#008771' }}
              aria-label={t('pages.xray.outboundSub.statusOk')}
            />
          </Tooltip>
        ),
    },
    {
      title: t('pages.xray.outboundSub.colLastFetch'),
      dataIndex: 'lastUpdated',
      key: 'lastUpdated',
      render: (seconds?: number) =>
        seconds
          ? IntlUtil.formatDate(seconds * 1000, datepicker)
          : t('pages.xray.outboundSub.never'),
    },
    {
      title: t('pages.xray.outboundSub.colEnabled'),
      key: 'enabled',
      align: 'center',
      render: (_, sub) => (
        <Switch
          size="small"
          aria-label={t('pages.xray.outboundSub.colEnabled')}
          checked={sub.enabled}
          loading={busy.has(`change:${sub.id}`)}
          onChange={() => void toggle(sub)}
        />
      ),
    },
    {
      title: '',
      key: 'actions',
      render: (_, sub) => (
        <Space>
          <Button
            aria-label={t('edit')}
            size="small"
            icon={<EditOutlined aria-hidden />}
            onClick={() => openForm(sub)}
            title={t('edit')}
          />
          <Button
            aria-label={t('pages.xray.outboundSub.refreshNow')}
            size="small"
            icon={<ReloadOutlined aria-hidden />}
            loading={busy.has(`refresh:${sub.id}`)}
            onClick={() => void refresh(sub.id)}
            title={t('pages.xray.outboundSub.refreshNow')}
          />
          <Popconfirm
            title={t('pages.xray.outboundSub.deleteConfirm')}
            okText={t('delete')}
            cancelText={t('cancel')}
            onConfirm={() => remove(sub.id)}
          >
            <Button
              aria-label={t('delete')}
              size="small"
              danger
              icon={<DeleteOutlined aria-hidden />}
            />
          </Popconfirm>
        </Space>
      ),
    },
  ];

  return (
    <Space orientation="vertical" style={{ width: '100%' }} size="large">
      <div>
        <OutboundSubscriptionForm
          key={form.session}
          sub={form.sub}
          onSave={save}
          onCancel={() => openForm(null)}
        />
      </div>

      <div>
        <div
          style={{
            fontWeight: 600,
            marginBottom: 8,
            display: 'flex',
            alignItems: 'center',
            gap: 8,
          }}
        >
          {t('pages.xray.outboundSub.active')}
          <Button
            aria-label={t('refresh')}
            size="small"
            icon={<ReloadOutlined aria-hidden />}
            onClick={() => void refetch()}
            loading={isFetching}
          />
          {subs && subs.length > 0 && (
            <Button
              size="small"
              type="primary"
              icon={<ReloadOutlined aria-hidden />}
              onClick={() => void refreshAll(subs)}
              loading={busy.has('refreshAll')}
            >
              {t('pages.xray.outboundSub.refreshAll')}
            </Button>
          )}
        </div>
        {error && (
          <Alert
            type="error"
            showIcon
            title={t('pages.xray.outboundSub.toastLoadFailed')}
            description={error.message}
            style={{ marginBottom: 8 }}
          />
        )}
        {subs && subs.length === 0 && (
          <div style={{ color: '#888' }}>{t('pages.xray.outboundSub.empty')}</div>
        )}
        {subs && subs.length > 0 && (
          <Table
            size="small"
            dataSource={subs}
            rowKey={(sub) => sub.id}
            pagination={false}
            scroll={{ x: true }}
            columns={columns}
          />
        )}
        <div style={{ marginTop: 8, fontSize: 12, color: '#666' }}>
          {t('pages.xray.outboundSub.restartHint')}
        </div>
      </div>
    </Space>
  );
}
