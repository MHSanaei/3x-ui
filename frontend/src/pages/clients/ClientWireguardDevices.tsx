import { useState } from 'react';
import {
  Alert,
  Button,
  Divider,
  Dropdown,
  Modal,
  Popover,
  Spin,
  Tag,
  Tooltip,
  message,
} from 'antd';
import {
  CheckOutlined,
  CopyOutlined,
  DownloadOutlined,
  MoreOutlined,
  PlusOutlined,
  QrcodeOutlined,
} from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import { ClipboardManager, FileManager } from '@/utils';
import { formatTunnelConfigMeta } from '@/lib/inbounds/label';
import { QrPanel } from '@/pages/inbounds/qr';
import PromptModal from '@/components/feedback/PromptModal';
import type { useClientWireguardDevices } from '@/hooks/useClientWireguardDevices';
import type { TunnelConfig } from '@/hooks/useClientTunnelConfigs';
import type { InboundOption } from '@/hooks/useClients';

type DevicesState = ReturnType<typeof useClientWireguardDevices>;

interface DeviceRow {
  key: string;
  inbound: InboundOption | undefined;
  deviceId: string;
  deviceName: string;
  enabled: boolean;
  config?: TunnelConfig;
}

// A device without a current config (closed Host binding, failed or pending read) keeps a
// row without exports, so it can still be disabled or deleted.
function deviceRows(
  state: DevicesState,
  configs: TunnelConfig[],
  inboundsById: Record<number, InboundOption>,
): DeviceRow[] {
  const rows: DeviceRow[] = configs.map((config, i) => ({
    // By position: a CIDR Host has another endpoint after every read.
    key: `${config.inbound.id}-${config.deviceId}-${i}`,
    inbound: config.inbound,
    deviceId: config.deviceId,
    deviceName: config.deviceName,
    enabled: config.enabled,
    config,
  }));
  const configured = new Set(configs.map((config) => `${config.inbound.id}-${config.deviceId}`));
  for (const { inboundId, devices } of state.data?.inbounds ?? []) {
    for (const device of devices) {
      if (configured.has(`${inboundId}-${device.id}`)) continue;
      rows.push({
        key: `${inboundId}-${device.id}`,
        inbound: inboundsById[inboundId],
        deviceId: device.id,
        deviceName: device.name,
        enabled: device.enable,
      });
    }
  }
  return rows;
}

export default function ClientWireguardDevices({
  state,
  subLink,
  clientEmail,
  configs,
  configsLoading,
  configsRefetching,
  inboundsById,
}: {
  state: DevicesState;
  subLink: string;
  clientEmail: string;
  configs: TunnelConfig[];
  configsLoading: boolean;
  configsRefetching: boolean;
  inboundsById: Record<number, InboundOption>;
}) {
  const { t } = useTranslation();
  const [modal, modalContext] = Modal.useModal();
  const [messageApi, messageContext] = message.useMessage();
  const [prompt, setPrompt] = useState<{ id: string; name: string } | null>(null);
  const deviceCount = state.data?.inbounds[0]?.devices.length ?? 0;

  async function copy(text: string) {
    if (await ClipboardManager.copyText(text)) messageApi.success(t('copied'));
  }

  function copySubscription(id: string) {
    const url = new URL(subLink, window.location.href);
    if (id !== 'primary') url.searchParams.set('wgDevice', id);
    void copy(url.toString());
  }

  return (
    <>
      {modalContext}
      {messageContext}
      <Divider>{t('pages.clients.wgDevices.title')}</Divider>
      {/* Rows stay usable while the configs load: a device can be disabled without its export. */}
      {configsLoading && (
        <div style={{ textAlign: 'center' }}>
          <Spin aria-live="off" size="small" />
        </div>
      )}
      {deviceRows(state, configs, inboundsById).map((row) => {
        const { inbound, deviceId, deviceName, enabled, config } = row;
        const exportable = enabled && !configsRefetching;
        const name = deviceName || t('pages.clients.wgDevices.primary');
        const meta = config
          ? formatTunnelConfigMeta(config.inbound, clientEmail, configs.length, config.endpoint)
          : undefined;
        const label =
          meta?.label || [inbound?.remark || inbound?.tag, name].filter(Boolean).join(' · ');
        const device = state.data?.inbounds
          .find((entry) => entry.inboundId === inbound?.id)
          ?.devices.find((entry) => entry.id === deviceId);
        const items = [
          ...(deviceId !== 'primary'
            ? [
                { key: 'rename', label: t('edit') },
                {
                  key: 'enable',
                  label: t('pages.clients.wgDevices.enabled'),
                  icon: device?.enable ? <CheckOutlined aria-hidden /> : null,
                },
              ]
            : []),
          ...(subLink
            ? [{ key: 'subscription', label: t('pages.clients.wgDevices.subscription') }]
            : []),
          ...(deviceId !== 'primary'
            ? [{ key: 'delete', label: t('pages.clients.wgDevices.remove'), danger: true }]
            : []),
        ];
        return (
          <div className="link-row" key={row.key}>
            <Tooltip title={enabled ? 'WireGuard' : t('disabled')}>
              <Tag color={enabled ? 'cyan' : 'default'} className="link-row-tag">
                WG
              </Tag>
            </Tooltip>
            <span
              className="link-row-title"
              title={`${label} — ${device?.allowedIPs.join(', ') ?? ''}`}
            >
              {label}
            </span>
            <div className="link-row-actions">
              {config && meta && (
                <>
                  <Tooltip title={t('copy')}>
                    <Button
                      size="small"
                      aria-label={`${name} ${t('copy')}`}
                      icon={<CopyOutlined aria-hidden />}
                      disabled={!exportable}
                      onClick={() => void copy(config.text)}
                    />
                  </Tooltip>
                  <Tooltip title={t('download')}>
                    <Button
                      size="small"
                      aria-label={`${name} ${t('download')}`}
                      icon={<DownloadOutlined aria-hidden />}
                      disabled={!exportable}
                      onClick={() =>
                        FileManager.downloadTextFile(
                          config.text,
                          deviceId === 'primary'
                            ? meta.fileName
                            : meta.fileName.replace(/\.conf$/, `-${deviceId}.conf`),
                        )
                      }
                    />
                  </Tooltip>
                  <Popover
                    trigger="click"
                    placement="left"
                    destroyOnHidden
                    // A disabled device exports nothing, so a popover left open closes.
                    open={enabled ? undefined : false}
                    content={
                      <QrPanel
                        value={config.text}
                        remark={meta.qrRemark || label}
                        size={220}
                        disabled={!exportable}
                      />
                    }
                  >
                    <Tooltip title={t('pages.clients.qrCode')}>
                      <Button
                        size="small"
                        aria-label={`${name} ${t('pages.clients.qrCode')}`}
                        icon={<QrcodeOutlined aria-hidden />}
                        disabled={!exportable}
                      />
                    </Tooltip>
                  </Popover>
                </>
              )}
              {items.length > 0 && (
                <Dropdown
                  trigger={['click']}
                  menu={{
                    items,
                    onClick: ({ key }) => {
                      if (key === 'rename') setPrompt({ id: deviceId, name: deviceName });
                      if (key === 'enable') state.update(deviceId, { enable: !device?.enable });
                      if (key === 'subscription') copySubscription(deviceId);
                      if (key === 'delete')
                        modal.confirm({
                          title: t('pages.clients.wgDevices.deleteConfirm'),
                          onOk: () => state.remove(deviceId),
                        });
                    },
                  }}
                >
                  <Button
                    size="small"
                    aria-label={`${name} ${t('more')}`}
                    icon={<MoreOutlined aria-hidden />}
                    disabled={state.pending}
                  />
                </Dropdown>
              )}
            </div>
          </div>
        );
      })}
      <Button
        size="small"
        icon={<PlusOutlined aria-hidden />}
        loading={state.pending}
        disabled={!state.data || deviceCount >= state.data.limit}
        onClick={() => setPrompt({ id: '', name: '' })}
      >
        {t('pages.clients.wgDevices.add')}
      </Button>
      {state.error && <Alert type="error" title={state.error.message} />}
      {state.mutationError && <Alert type="error" title={state.mutationError.message} />}
      <PromptModal
        open={prompt !== null}
        title={t('pages.clients.wgDevices.name')}
        initialValue={prompt?.name ?? ''}
        loading={state.pending}
        onClose={() => setPrompt(null)}
        onConfirm={(value) => {
          const name = value.trim();
          if (!name || !prompt) return;
          if (prompt.id) state.update(prompt.id, { name });
          else state.create(name);
          setPrompt(null);
        }}
      />
    </>
  );
}
