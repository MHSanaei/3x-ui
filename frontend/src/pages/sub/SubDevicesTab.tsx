import { useCallback, useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, Empty, Popconfirm, Space, Spin, Tag, Typography } from 'antd';
import type { MessageInstance } from 'antd/es/message/interface';
import { DeleteOutlined, MobileOutlined, ReloadOutlined } from '@ant-design/icons';

import { IntlUtil } from '@/utils';
import type { CalendarKind } from '@/utils';

interface SubDevicesTabProps {
  messageApi: MessageInstance;
  datepicker: CalendarKind;
  lang: string;
}

interface SelfServiceDevice {
  id: number;
  firstSeen: number;
  lastSeen: number;
  deviceOS: string;
  osVersion: string;
  deviceModel: string;
  fingerprint: string;
}

interface SelfServiceResponse {
  active: boolean;
  limit: number;
  registered: number;
  remaining: number;
  full: boolean;
  cooldownHours: number;
  retryAfterSeconds: number;
  devices: SelfServiceDevice[];
}

function devicesEndpoint(): string {
  return `${window.location.pathname.replace(/\/+$/, '')}/hwid-devices`;
}

function formatDeviceTitle(d: SelfServiceDevice, fallback: string): string {
  const parts = [d.deviceModel, [d.deviceOS, d.osVersion].filter(Boolean).join(' ')].filter(
    Boolean,
  );
  return parts.length > 0 ? parts.join(' — ') : fallback;
}

function formatCooldown(seconds: number): string {
  if (seconds <= 0) return '';
  const totalMins = Math.max(1, Math.ceil(seconds / 60));
  const hours = Math.floor(totalMins / 60);
  const mins = totalMins % 60;
  if (hours > 0 && mins > 0) return `${hours}h ${mins}m`;
  if (hours > 0) return `${hours}h`;
  return `${mins}m`;
}

export default function SubDevicesTab({ messageApi, datepicker, lang }: SubDevicesTabProps) {
  const { t } = useTranslation();
  const [data, setData] = useState<SelfServiceResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const fetchDevices = useCallback(async (): Promise<SelfServiceResponse | null> => {
    const resp = await fetch(devicesEndpoint(), {
      method: 'GET',
      headers: { Accept: 'application/json' },
    });
    if (!resp.ok) return null;
    return (await resp.json()) as SelfServiceResponse;
  }, []);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const json = await fetchDevices();
      if (!json) {
        setError(t('subscription.devicesLoadFailed'));
        return;
      }
      setData(json);
    } catch {
      setError(t('subscription.devicesLoadFailed'));
    } finally {
      setLoading(false);
    }
  }, [fetchDevices, t]);

  useEffect(() => {
    let cancelled = false;
    fetchDevices()
      .then((json) => {
        if (cancelled) return;
        if (!json) {
          setError(t('subscription.devicesLoadFailed'));
        } else {
          setData(json);
        }
      })
      .catch(() => {
        if (!cancelled) setError(t('subscription.devicesLoadFailed'));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [fetchDevices, t]);

  const removeDevice = useCallback(
    async (id?: number) => {
      setBusy(true);
      try {
        const url = id ? `${devicesEndpoint()}/${id}` : devicesEndpoint();
        const resp = await fetch(url, {
          method: 'DELETE',
          headers: {
            Accept: 'application/json',
            'X-Sub-Self-Service': '1',
          },
        });
        if (resp.status === 429) {
          const body = (await resp.json().catch(() => ({}))) as { retryAfterSeconds?: number };
          const wait = formatCooldown(body.retryAfterSeconds ?? 0);
          messageApi.warning(t('subscription.devicesCooldownActive', { time: wait }));
          await load();
          return;
        }
        if (!resp.ok) {
          messageApi.error(t('subscription.devicesRemoveFailed'));
          return;
        }
        const json = (await resp.json()) as SelfServiceResponse;
        setData(json);
        messageApi.success(t('subscription.devicesRemoved'));
      } catch {
        messageApi.error(t('subscription.devicesRemoveFailed'));
      } finally {
        setBusy(false);
      }
    },
    [load, messageApi, t],
  );

  if (loading && !data) {
    return (
      <div style={{ padding: '24px 0', textAlign: 'center' }}>
        <Spin />
      </div>
    );
  }

  if (error) {
    return (
      <Alert
        type="warning"
        showIcon
        title={error}
        action={
          <Button size="small" icon={<ReloadOutlined aria-hidden />} onClick={() => void load()}>
            {t('refresh')}
          </Button>
        }
      />
    );
  }

  if (!data) return null;

  const onCooldown = data.retryAfterSeconds > 0;

  return (
    <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
      <div
        style={{
          display: 'flex',
          flexWrap: 'wrap',
          justifyContent: 'space-between',
          alignItems: 'center',
          gap: 8,
        }}
      >
        <Space size="small" wrap>
          <Tag color={data.full ? 'orange' : 'blue'}>
            <MobileOutlined aria-hidden />{' '}
            {t('subscription.devicesCount', { used: data.registered, limit: data.limit })}
          </Tag>
        </Space>
        <Space size="small">
          <Button
            size="small"
            icon={<ReloadOutlined aria-hidden />}
            loading={loading}
            onClick={() => void load()}
          >
            {t('refresh')}
          </Button>
          {data.devices.length > 0 && (
            <Popconfirm
              title={t('subscription.devicesClearConfirm')}
              okText={t('confirm')}
              cancelText={t('cancel')}
              disabled={busy || onCooldown}
              onConfirm={() => void removeDevice()}
            >
              <Button
                size="small"
                danger
                icon={<DeleteOutlined aria-hidden />}
                loading={busy}
                disabled={onCooldown}
              >
                {t('subscription.devicesClearAll')}
              </Button>
            </Popconfirm>
          )}
        </Space>
      </div>

      {onCooldown && (
        <Alert
          type="info"
          showIcon
          title={t('subscription.devicesCooldownActive', {
            time: formatCooldown(data.retryAfterSeconds),
          })}
        />
      )}

      {data.devices.length === 0 ? (
        <Empty description={t('subscription.devicesEmpty')} />
      ) : (
        <Space orientation="vertical" size="small" style={{ width: '100%' }}>
          {data.devices.map((device) => (
            <div
              key={device.id}
              style={{
                display: 'flex',
                justifyContent: 'space-between',
                alignItems: 'center',
                gap: 12,
                padding: '10px 12px',
                borderRadius: 8,
                border: '1px solid var(--ant-color-border-secondary, rgba(128,128,128,0.2))',
              }}
            >
              <div style={{ minWidth: 0 }}>
                <Typography.Text strong style={{ display: 'block' }}>
                  {formatDeviceTitle(device, t('subscription.deviceUnknown'))}
                </Typography.Text>
                <Space size="small" wrap>
                  {device.fingerprint && (
                    <Typography.Text type="secondary" code>
                      {device.fingerprint}
                    </Typography.Text>
                  )}
                  {device.lastSeen > 0 && (
                    <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                      {IntlUtil.formatDate(device.lastSeen, datepicker, lang)}
                    </Typography.Text>
                  )}
                </Space>
              </div>
              <Popconfirm
                title={t('subscription.deviceRemoveConfirm')}
                okText={t('confirm')}
                cancelText={t('cancel')}
                disabled={busy || onCooldown}
                onConfirm={() => void removeDevice(device.id)}
              >
                <Button
                  size="small"
                  danger
                  icon={<DeleteOutlined aria-hidden />}
                  loading={busy}
                  disabled={onCooldown}
                >
                  {t('delete')}
                </Button>
              </Popconfirm>
            </div>
          ))}
        </Space>
      )}
    </Space>
  );
}
