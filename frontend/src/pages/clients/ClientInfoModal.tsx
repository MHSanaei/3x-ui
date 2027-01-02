import ClientWireguardDevices from './ClientWireguardDevices';
import { subscriptionUrl } from '@/lib/clients/subscription-url';
import { useClientWireguardDevices } from '@/hooks/useClientWireguardDevices';
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Divider, Modal, Popover, Tag, Tooltip, message } from 'antd';
import {
  CopyOutlined,
  DownloadOutlined,
  EyeOutlined,
  QrcodeOutlined,
  ReloadOutlined,
} from '@ant-design/icons';

import { ClipboardManager, FileManager, HttpUtil, IntlUtil, SizeFormatter } from '@/utils';
import { formatInboundLabel, formatTunnelConfigMeta } from '@/lib/inbounds/label';
import { delayedStartText } from '@/lib/clients/delayed-start';
import { normalizeClientIps, type ClientIpInfo } from '@/lib/clients/ip-log';
import { useDatepicker } from '@/hooks/useDatepicker';
import { useClientHwids } from '@/hooks/useClientHwids';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { isPostQuantumLink } from '@/lib/xray/inbound-link';
import { LinkTags, linkMetaText, parseLinkParts } from '@/lib/xray/link-label';
import { QrPanel } from '@/pages/inbounds/qr';
import ClientHwidListModal from '@/components/clients/ClientHwidList';
import ConfigBlock from '@/components/clients/ConfigBlock';
import VirtualConnectionList from '@/components/clients/VirtualConnectionList';
import { VirtualConnectionsSchema, type VirtualConnection } from '@/schemas/virtualConnection';
import { isVirtualTunnelProtocol } from '@/lib/xray/protocol-capabilities';
import {
  buildWireguardDeviceConfigs,
  findWireguardInbounds,
  isWireguardClient,
} from './wireguardConfig';
import { buildAmneziaWGConfigs } from './amneziawgConfig';
import { buildTuicConfigs } from './tuicConfig';
import type { TunnelEndpoints, TunnelPeers } from '@/schemas/client';
import './ClientInfoModal.css';

const INBOUND_PROTOCOL_COLORS: Record<string, string> = {
  vless: 'blue',
  vmess: 'geekblue',
  trojan: 'volcano',
  shadowsocks: 'magenta',
  hysteria: 'cyan',
  hysteria2: 'green',
  wireguard: 'gold',
  amneziawg: 'yellow',
  http: 'purple',
  mixed: 'lime',
  tunnel: 'orange',
  tuic: 'orange',
};

const INBOUND_CHIP_LIMIT = 1;

interface SubSettings {
  enable: boolean;
  subURI: string;
  subJsonURI: string;
  subJsonEnable: boolean;
  subClashURI: string;
  subClashEnable: boolean;
  publicHost?: string;
}

interface ClientInfoModalProps {
  open: boolean;
  client: ClientRecord | null;
  inboundsById: Record<number, InboundOption>;
  tunnelAllowedIPs?: Record<number, string>;
  isOnline: boolean;
  subSettings?: SubSettings;
  tunnelEndpoints?: TunnelEndpoints;
  tunnelPeers?: TunnelPeers;
  onOpenChange: (open: boolean) => void;
}

interface ApiMsg<T = unknown> {
  success?: boolean;
  obj?: T;
}

const DEFAULT_SUB: SubSettings = {
  enable: false,
  subURI: '',
  subJsonURI: '',
  subJsonEnable: false,
  subClashURI: '',
  subClashEnable: false,
  publicHost: '',
};

const SUBSCRIPTION_DOWNLOAD_NAMES = {
  standard: 'subscription-standard.txt',
  json: 'subscription-json.json',
  clash: 'subscription-clash.yaml',
} as const;

// What the dialog loads belongs to one client, so a reply for the client before it has no place to go.
export default function ClientInfoModal(props: ClientInfoModalProps) {
  return <ClientInfoModalContent key={props.client?.email ?? ''} {...props} />;
}

function ClientInfoModalContent({
  open,
  client,
  inboundsById,
  tunnelAllowedIPs,
  isOnline,
  subSettings = DEFAULT_SUB,
  tunnelEndpoints,
  tunnelPeers,
  onOpenChange,
}: ClientInfoModalProps) {
  const { datepicker } = useDatepicker();
  const { t } = useTranslation();
  const expiryLabel = (ts?: number) => {
    if (!ts) return '∞';
    if (ts < 0) return delayedStartText(t('pages.clients.delayedStart'), ts);
    return IntlUtil.formatDate(ts, datepicker);
  };
  const dateLabel = (ts?: number) => (!ts || ts <= 0 ? '-' : IntlUtil.formatDate(ts, datepicker));
  const [messageApi, messageContextHolder] = message.useMessage();
  const [links, setLinks] = useState<string[]>([]);
  const [virtualConnections, setVirtualConnections] = useState<VirtualConnection[]>([]);
  const [clientIps, setClientIps] = useState<ClientIpInfo[]>([]);
  const [ipsLoading, setIpsLoading] = useState(false);
  const [ipsClearing, setIpsClearing] = useState(false);
  const [ipsModalOpen, setIpsModalOpen] = useState(false);
  const {
    clientHwids,
    hwidsLoading,
    hwidsClearing,
    deletingHwidId,
    blockingHwidId,
    loadHwids,
    clearHwids,
    deleteHwid,
    setHwidBlocked,
    resetHwids,
  } = useClientHwids(client?.email);
  const [hwidsModalOpen, setHwidsModalOpen] = useState(false);
  const openSubId = open ? (client?.subId ?? '') : null;
  const [downloadingFormat, setDownloadingFormat] = useState<
    keyof typeof SUBSCRIPTION_DOWNLOAD_NAMES | null
  >(null);
  const downloadScopeRef = useRef<{ subId: string | null; generation: number }>({
    subId: openSubId,
    generation: 0,
  });
  const activeDownloadRef = useRef<AbortController | null>(null);

  // Clearing on close happens during render; the effect owns only the fetch.
  const [syncedSubId, setSyncedSubId] = useState(openSubId);
  if (openSubId !== syncedSubId) {
    setSyncedSubId(openSubId);
    setDownloadingFormat(null);
    if (openSubId === null) {
      setLinks([]);
      setVirtualConnections([]);
      setClientIps([]);
      setIpsModalOpen(false);
      resetHwids();
      setHwidsModalOpen(false);
    }
  }

  useLayoutEffect(() => {
    downloadScopeRef.current = {
      subId: openSubId,
      generation: downloadScopeRef.current.generation + 1,
    };
    return () => {
      activeDownloadRef.current?.abort();
      activeDownloadRef.current = null;
    };
  }, [openSubId]);

  useEffect(() => {
    if (!open || !client?.subId) return;
    let cancelled = false;
    (async () => {
      const msg = (await HttpUtil.get(
        `/panel/api/clients/subLinks/${encodeURIComponent(client.subId!)}`,
      )) as ApiMsg<string[]>;
      if (cancelled) return;
      setLinks(msg?.success && Array.isArray(msg.obj) ? msg.obj : []);
    })();
    return () => {
      cancelled = true;
    };
  }, [open, client?.subId]);

  const hasVirtualInbounds = useMemo(
    () =>
      (client?.inboundIds ?? []).some((id) =>
        isVirtualTunnelProtocol(inboundsById[id]?.protocol ?? ''),
      ),
    [client, inboundsById],
  );

  useEffect(() => {
    if (!open || !client?.email || !hasVirtualInbounds) {
      return;
    }
    let cancelled = false;
    (async () => {
      const msg = (await HttpUtil.get(
        `/panel/api/clients/virtualConnections/${encodeURIComponent(client.email!)}`,
      )) as ApiMsg<unknown>;
      if (cancelled) return;
      const parsed = VirtualConnectionsSchema.safeParse(msg?.success ? msg.obj : []);
      setVirtualConnections(parsed.success ? parsed.data : []);
    })();
    return () => {
      cancelled = true;
    };
  }, [open, client?.email, hasVirtualInbounds]);

  const traffic = client?.traffic || null;
  const totalBytes = client?.totalGB || 0;
  const used = (traffic?.up || 0) + (traffic?.down || 0);
  const remaining = useMemo(() => {
    if (totalBytes <= 0) return -1;
    const r = totalBytes - used;
    return r > 0 ? r : 0;
  }, [totalBytes, used]);

  const subId = client?.subId;
  const subLink = subscriptionUrl(subSettings?.subURI, subId);
  const subJsonLink = subSettings?.subJsonEnable
    ? subscriptionUrl(subSettings.subJsonURI, subId)
    : '';
  const subClashLink = subSettings?.subClashEnable
    ? subscriptionUrl(subSettings.subClashURI, subId)
    : '';

  const showSubscription = !!(subSettings?.enable && client?.subId);
  // Same rule as the client editor's Flow field, so the tag never asks for a flow
  // that no attached inbound can take.
  const showFlow =
    !!client?.flow || (client?.inboundIds ?? []).some((id) => inboundsById[id]?.tlsFlowCapable);
  const identifiers = (
    [
      ['email', t('pages.clients.email'), client?.email],
      ['subId', t('pages.clients.subId'), client?.subId],
      ['uuid', t('pages.clients.uuid'), client?.uuid],
      ['password', t('password'), client?.password],
      ['auth', t('pages.clients.auth'), client?.auth],
    ] as const
  ).filter(([key, , value]) => key === 'subId' || key === 'email' || !!value);
  const wgInbounds = useMemo(
    () => findWireguardInbounds(client, inboundsById),
    [client, inboundsById],
  );
  const wireguardDevices = useClientWireguardDevices(client?.email, open && wgInbounds.length > 0);
  const wgConfigs = useMemo(() => {
    if (!client || !isWireguardClient(client)) return [];
    return buildWireguardDeviceConfigs(
      client,
      wgInbounds,
      wireguardDevices.data,
      tunnelAllowedIPs,
      tunnelEndpoints,
      window.location.hostname,
      subSettings.publicHost ?? '',
      true,
      tunnelPeers,
    );
  }, [
    client,
    wgInbounds,
    wireguardDevices.data,
    tunnelAllowedIPs,
    subSettings.publicHost,
    tunnelEndpoints,
    tunnelPeers,
  ]);

  const awgConfigs = useMemo(
    () =>
      buildAmneziaWGConfigs(
        client,
        inboundsById,
        tunnelAllowedIPs,
        tunnelEndpoints,
        subSettings.publicHost,
        tunnelPeers,
      ),
    [client, inboundsById, tunnelAllowedIPs, tunnelEndpoints, subSettings.publicHost, tunnelPeers],
  );
  const tuicConfigs = useMemo(
    () =>
      buildTuicConfigs(client, inboundsById, tunnelEndpoints, subSettings.publicHost, tunnelPeers),
    [client, inboundsById, tunnelEndpoints, subSettings.publicHost, tunnelPeers],
  );

  async function copyValue(text: string) {
    if (!text) return;
    const ok = await ClipboardManager.copyText(String(text));
    if (ok) messageApi.success(t('copied'));
  }

  async function downloadSubscription(format: keyof typeof SUBSCRIPTION_DOWNLOAD_NAMES) {
    if (!subId || downloadingFormat) return;
    const scope = downloadScopeRef.current;
    const controller = new AbortController();
    activeDownloadRef.current?.abort();
    activeDownloadRef.current = controller;
    setDownloadingFormat(format);
    try {
      // Render through the panel origin to avoid cross-origin and mixed-content blocks.
      const msg = await HttpUtil.get<{ content?: string }>(
        `/panel/api/clients/subscription/download/${encodeURIComponent(subId)}`,
        { format },
        { silent: true, signal: controller.signal },
      );
      if (controller.signal.aborted || downloadScopeRef.current !== scope) return;
      if (!msg.success || typeof msg.obj?.content !== 'string' || !msg.obj.content) {
        const statusMatch = /^Request failed with status (\d{3})$/.exec(msg.msg ?? '');
        if (statusMatch) {
          messageApi.error(`${t('somethingWentWrong')} (HTTP ${statusMatch[1]})`);
        } else {
          messageApi.error(msg.msg || t('somethingWentWrong'));
        }
        return;
      }
      FileManager.downloadTextFile(msg.obj.content, SUBSCRIPTION_DOWNLOAD_NAMES[format]);
    } catch {
      if (controller.signal.aborted || downloadScopeRef.current !== scope) return;
      messageApi.error(t('somethingWentWrong'));
    } finally {
      if (activeDownloadRef.current === controller) {
        activeDownloadRef.current = null;
      }
      if (downloadScopeRef.current === scope) {
        setDownloadingFormat(null);
      }
    }
  }

  async function loadIps() {
    if (!client?.email) return;
    setIpsLoading(true);
    try {
      const msg = (await HttpUtil.post(
        `/panel/api/clients/ips/${encodeURIComponent(client.email)}`,
      )) as ApiMsg<unknown[]>;
      if (!msg?.success) {
        setClientIps([]);
        return;
      }
      setClientIps(normalizeClientIps(msg.obj));
    } finally {
      setIpsLoading(false);
    }
  }

  async function clearIps() {
    if (!client?.email) return;
    setIpsClearing(true);
    try {
      const msg = (await HttpUtil.post(
        `/panel/api/clients/clearIps/${encodeURIComponent(client.email)}`,
      )) as ApiMsg;
      if (msg?.success) setClientIps([]);
    } finally {
      setIpsClearing(false);
    }
  }

  function openIpsModal() {
    setIpsModalOpen(true);
    if (clientIps.length === 0) void loadIps();
  }

  function openHwidsModal() {
    setHwidsModalOpen(true);
    if (clientHwids.length === 0) void loadHwids();
  }

  return (
    <>
      {messageContextHolder}
      <Modal
        open={open}
        title={
          client
            ? `${t('pages.clients.clientInfo')} — ${client.email}`
            : t('pages.clients.clientInfo')
        }
        footer={null}
        width={640}
        classNames={{ body: 'client-info-body' }}
        onCancel={() => onOpenChange(false)}
      >
        {client && (
          <>
            <div className="client-info-header">
              <div className="client-info-tags">
                <Tag color={client.enable ? 'green' : 'default'}>
                  {client.enable ? t('enabled') : t('disabled')}
                </Tag>
                {client.enable && isOnline ? (
                  <Tag color="green">{t('pages.clients.online')}</Tag>
                ) : (
                  <Tag>{t('pages.clients.offline')}</Tag>
                )}
                {showFlow && (
                  <Tag color={client.flow ? 'default' : 'orange'}>
                    {`${t('pages.clients.flow')}: ${client.flow || t('none')}`}
                  </Tag>
                )}
                {client.group && <Tag color="geekblue">{client.group}</Tag>}
              </div>
              {client.comment && <div className="client-info-comment">{client.comment}</div>}
              <span className="hint last-seen">
                <span className="last-seen-item">
                  {t('lastOnline')}:{' '}
                  <span className="last-seen-date">{dateLabel(traffic?.lastOnline)}</span>
                </span>
                <span className="last-seen-separator"> · </span>
                <span className="last-seen-item">
                  {t('lastSubFetch')}:{' '}
                  <span className="last-seen-date">{dateLabel(traffic?.lastSubFetch)}</span>
                </span>
              </span>
            </div>

            <Divider titlePlacement="start" plain className="client-info-section">
              {t('usage')}
            </Divider>
            <div className="client-info-grid client-info-usage">
              <div className="client-info-box">
                <div className="client-info-line">
                  <span className="client-info-label">{t('pages.inbounds.traffic')}</span>
                  <Tag>
                    ↑ {SizeFormatter.sizeFormat(traffic?.up || 0)} / ↓{' '}
                    {SizeFormatter.sizeFormat(traffic?.down || 0)}
                  </Tag>
                </div>
                <div className="client-info-line">
                  <span className="hint">
                    {SizeFormatter.sizeFormat(used)} /{' '}
                    {totalBytes > 0 ? SizeFormatter.sizeFormat(totalBytes) : '∞'}
                  </span>
                  <span className="client-info-pair">
                    <span className="hint">{t('remained')}:</span>
                    {remaining < 0 ? (
                      <Tag color="purple">∞</Tag>
                    ) : (
                      <Tag color={remaining > 0 ? undefined : 'red'}>
                        {SizeFormatter.sizeFormat(remaining)}
                      </Tag>
                    )}
                  </span>
                </div>
              </div>
              <div className="client-info-box">
                <div className="client-info-line">
                  <span className="client-info-label">{t('pages.inbounds.expireDate')}</span>
                  {!client.expiryTime ? (
                    <Tag color="purple">∞</Tag>
                  ) : (
                    <Tag color={client.expiryTime < 0 ? 'blue' : undefined}>
                      {expiryLabel(client.expiryTime)}
                    </Tag>
                  )}
                </div>
                {((client.expiryTime ?? 0) > 0 || (traffic?.resetMax ?? 0) > 0) && (
                  <div className="client-info-line">
                    <span className="hint">
                      {(client.expiryTime ?? 0) > 0 &&
                        IntlUtil.formatRelativeTime(client.expiryTime)}
                    </span>
                    {(traffic?.resetMax ?? 0) > 0 && (
                      <span className="client-info-pair">
                        <span className="hint">{t('pages.clients.renewsUsed')}:</span>
                        <Tag
                          color={
                            (traffic?.resetCount ?? 0) >= (traffic?.resetMax ?? 0) ? 'red' : 'blue'
                          }
                        >
                          {traffic?.resetCount ?? 0} / {traffic?.resetMax}
                        </Tag>
                      </span>
                    )}
                  </div>
                )}
              </div>
            </div>

            <Divider titlePlacement="start" plain className="client-info-section">
              {t('pages.clients.infoLimits')}
            </Divider>
            <div className="client-info-grid">
              <div className="client-info-box">
                <div className="client-info-line">
                  <span className="client-info-pair">
                    <span className="client-info-label">{t('pages.clients.ipLimit')}:</span>
                    <Tag>{client.limitIp || '∞'}</Tag>
                  </span>
                  <span className="client-info-pair">
                    <span className="hint">{t('pages.inbounds.IPLimitlog')}</span>
                    <Button
                      size="small"
                      icon={<EyeOutlined aria-hidden />}
                      aria-label={t('pages.clients.ipLog')}
                      loading={ipsLoading}
                      onClick={openIpsModal}
                    >
                      {clientIps.length > 0 ? clientIps.length : ''}
                    </Button>
                  </span>
                </div>
              </div>
              <div className="client-info-box">
                <div className="client-info-line">
                  <span className="client-info-pair">
                    <span className="client-info-label">{t('pages.clients.limitHwid')}:</span>
                    <Tag>{client.limitHwid || '∞'}</Tag>
                  </span>
                  <span className="client-info-pair">
                    <span className="hint">{t('pages.clients.hwidLog')}</span>
                    <Button
                      size="small"
                      icon={<EyeOutlined aria-hidden />}
                      aria-label={t('pages.clients.hwidLog')}
                      loading={hwidsLoading}
                      onClick={openHwidsModal}
                    >
                      {clientHwids.length > 0 ? clientHwids.length : ''}
                    </Button>
                  </span>
                </div>
              </div>
            </div>

            <Divider titlePlacement="start" plain className="client-info-section">
              {t('pages.clients.infoIdentifiers')}
            </Divider>
            <dl className="client-info-ids">
              {identifiers.map(([key, label, value]) => (
                <div key={key}>
                  <dt>{label}</dt>
                  <dd>
                    <span className="info-copy-value">
                      <Tag className="client-info-id" title={value || undefined}>
                        {value || '-'}
                      </Tag>
                      {value && (
                        <Button
                          size="small"
                          type="text"
                          icon={<CopyOutlined aria-hidden />}
                          aria-label={t('copy')}
                          onClick={() => copyValue(value)}
                        />
                      )}
                    </span>
                  </dd>
                </div>
              ))}
              <div>
                <dt>{t('pages.clients.attachedInbounds')}</dt>
                <dd>
                  {(() => {
                    const ids = client.inboundIds || [];
                    if (ids.length === 0) return <span className="hint">—</span>;
                    const visible = ids.slice(0, INBOUND_CHIP_LIMIT);
                    const overflow = ids.slice(INBOUND_CHIP_LIMIT);
                    const inboundChip = (id: number) => {
                      const ib = inboundsById[id];
                      const proto = (ib?.protocol || '').toLowerCase();
                      const color = INBOUND_PROTOCOL_COLORS[proto] ?? 'default';
                      const label = formatInboundLabel(ib?.tag, ib?.remark);
                      return (
                        <Tooltip key={id} title={label}>
                          <Tag color={color}>{label}</Tag>
                        </Tooltip>
                      );
                    };
                    return (
                      <div className="chips">
                        {visible.map((id) => inboundChip(id))}
                        {overflow.length > 0 && (
                          <Popover
                            trigger="click"
                            placement="bottomRight"
                            content={
                              <div className="chips chips-stack">
                                {overflow.map((id) => inboundChip(id))}
                              </div>
                            }
                          >
                            <Tag color="default" className="chip-more">
                              +{overflow.length} {t('more') !== 'more' ? t('more') : 'more'}
                            </Tag>
                          </Popover>
                        )}
                      </div>
                    );
                  })()}
                </dd>
              </div>
              <div>
                <dt>{t('pages.inbounds.createdAt')}</dt>
                <dd>{dateLabel(client.createdAt)}</dd>
              </div>
              <div>
                <dt>{t('pages.inbounds.updatedAt')}</dt>
                <dd>{dateLabel(client.updatedAt)}</dd>
              </div>
            </dl>

            {showSubscription && subLink && (
              <>
                <Divider>{t('subscription.title')}</Divider>
                <div className="link-row">
                  <Tag color="green" className="link-row-tag">
                    SUB
                  </Tag>
                  <a
                    href={subLink}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="link-row-title link-row-title-anchor"
                    title={subLink}
                  >
                    {client.subId}
                  </a>
                  <div className="link-row-actions">
                    <Tooltip title={t('copy')}>
                      <Button
                        size="small"
                        icon={<CopyOutlined aria-hidden />}
                        aria-label={t('copy')}
                        onClick={() => copyValue(subLink)}
                      />
                    </Tooltip>
                    <Tooltip title={t('download')}>
                      <Button
                        size="small"
                        icon={<DownloadOutlined aria-hidden />}
                        aria-label={t('download')}
                        loading={downloadingFormat === 'standard'}
                        disabled={downloadingFormat !== null}
                        onClick={() => void downloadSubscription('standard')}
                      />
                    </Tooltip>
                    <Popover
                      trigger="click"
                      placement="left"
                      destroyOnHidden
                      content={
                        <QrPanel
                          value={subLink}
                          remark={`${client.email} — ${t('subscription.title')}`}
                          size={220}
                        />
                      }
                    >
                      <Tooltip title={t('pages.clients.qrCode')}>
                        <Button
                          size="small"
                          icon={<QrcodeOutlined aria-hidden />}
                          aria-label={t('pages.clients.qrCode')}
                        />
                      </Tooltip>
                    </Popover>
                  </div>
                </div>
                {subJsonLink && (
                  <div className="link-row">
                    <Tag color="purple" className="link-row-tag">
                      JSON
                    </Tag>
                    <a
                      href={subJsonLink}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="link-row-title link-row-title-anchor"
                      title={subJsonLink}
                    >
                      {client.subId}
                    </a>
                    <div className="link-row-actions">
                      <Tooltip title={t('copy')}>
                        <Button
                          size="small"
                          icon={<CopyOutlined aria-hidden />}
                          aria-label={t('copy')}
                          onClick={() => copyValue(subJsonLink)}
                        />
                      </Tooltip>
                      <Tooltip title={t('download')}>
                        <Button
                          size="small"
                          icon={<DownloadOutlined aria-hidden />}
                          aria-label={t('download')}
                          loading={downloadingFormat === 'json'}
                          disabled={downloadingFormat !== null}
                          onClick={() => void downloadSubscription('json')}
                        />
                      </Tooltip>
                      <Popover
                        trigger="click"
                        placement="left"
                        destroyOnHidden
                        content={
                          <QrPanel
                            value={subJsonLink}
                            remark={`${client.email} — JSON`}
                            size={220}
                          />
                        }
                      >
                        <Tooltip title={t('pages.clients.qrCode')}>
                          <Button
                            size="small"
                            icon={<QrcodeOutlined aria-hidden />}
                            aria-label={t('pages.clients.qrCode')}
                          />
                        </Tooltip>
                      </Popover>
                    </div>
                  </div>
                )}
                {subClashLink && (
                  <div className="link-row">
                    <Tooltip title="Clash / Mihomo">
                      <Tag color="gold" className="link-row-tag">
                        CLASH
                      </Tag>
                    </Tooltip>
                    <a
                      href={subClashLink}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="link-row-title link-row-title-anchor"
                      title={subClashLink}
                    >
                      {client.subId}
                    </a>
                    <div className="link-row-actions">
                      <Tooltip title={t('copy')}>
                        <Button
                          size="small"
                          icon={<CopyOutlined aria-hidden />}
                          aria-label={t('copy')}
                          onClick={() => copyValue(subClashLink)}
                        />
                      </Tooltip>
                      <Tooltip title={t('download')}>
                        <Button
                          size="small"
                          icon={<DownloadOutlined aria-hidden />}
                          aria-label={t('download')}
                          loading={downloadingFormat === 'clash'}
                          disabled={downloadingFormat !== null}
                          onClick={() => void downloadSubscription('clash')}
                        />
                      </Tooltip>
                      <Popover
                        trigger="click"
                        placement="left"
                        destroyOnHidden
                        content={
                          <QrPanel
                            value={subClashLink}
                            remark={`${client.email} — Clash / Mihomo`}
                            size={220}
                          />
                        }
                      >
                        <Tooltip title={t('pages.clients.qrCode')}>
                          <Button
                            size="small"
                            icon={<QrcodeOutlined aria-hidden />}
                            aria-label={t('pages.clients.qrCode')}
                          />
                        </Tooltip>
                      </Popover>
                    </div>
                  </div>
                )}
              </>
            )}

            {virtualConnections.length > 0 && (
              <>
                <Divider>{t('subscription.vpn.title')}</Divider>
                <VirtualConnectionList connections={virtualConnections} />
              </>
            )}

            {links.length > 0 && (
              <>
                <Divider>{t('pages.inbounds.copyLink')}</Divider>
                {links.map((link, idx) => {
                  const parts = parseLinkParts(link);
                  const fallback = `${t('pages.clients.link')} ${idx + 1}`;
                  const rowTitle = (parts && linkMetaText(parts)) || fallback;
                  const qrRemark = parts?.remark || rowTitle;
                  const canQr = !isPostQuantumLink(link);
                  return (
                    <div key={idx} className="link-row">
                      {parts ? (
                        <LinkTags parts={parts} />
                      ) : (
                        <Tag className="link-row-tag">LINK</Tag>
                      )}
                      <span className="link-row-title" title={rowTitle}>
                        {rowTitle}
                      </span>
                      <div className="link-row-actions">
                        <Tooltip title={t('copy')}>
                          <Button
                            size="small"
                            icon={<CopyOutlined aria-hidden />}
                            aria-label={t('copy')}
                            onClick={() => copyValue(link)}
                          />
                        </Tooltip>
                        {canQr && (
                          <Popover
                            trigger="click"
                            placement="left"
                            destroyOnHidden
                            content={<QrPanel value={link} remark={qrRemark} size={220} />}
                          >
                            <Tooltip title={t('pages.clients.qrCode')}>
                              <Button
                                size="small"
                                icon={<QrcodeOutlined aria-hidden />}
                                aria-label={t('pages.clients.qrCode')}
                              />
                            </Tooltip>
                          </Popover>
                        )}
                      </div>
                    </div>
                  );
                })}
              </>
            )}

            {wgInbounds.length > 0 && client && (
              <ClientWireguardDevices
                state={wireguardDevices}
                subLink={subLink}
                clientEmail={client.email}
                configs={wgConfigs}
              />
            )}

            {awgConfigs.length > 0 && client && (
              <>
                <Divider>{t('pages.clients.amneziaWgConfig')}</Divider>
                {awgConfigs.map(({ inbound, endpoint, text }) => {
                  const meta = formatTunnelConfigMeta(
                    inbound,
                    client.email,
                    awgConfigs.length,
                    endpoint,
                  );
                  return (
                    <ConfigBlock
                      key={`awg-${inbound.id}-${endpoint}`}
                      label={meta.label || t('pages.clients.config')}
                      text={text}
                      fileName={meta.fileName}
                      qrRemark={meta.qrRemark}
                      tagColor="purple"
                    />
                  );
                })}
              </>
            )}

            {tuicConfigs.length > 0 && (
              <>
                <Divider>{t('pages.clients.tuicConfig')}</Divider>
                {tuicConfigs.map(({ inbound, endpoint, text }) => {
                  const meta = formatTunnelConfigMeta(
                    inbound,
                    client.email,
                    tuicConfigs.length,
                    endpoint,
                    'yaml',
                  );
                  return (
                    <ConfigBlock
                      key={`tuic-${inbound.id}-${endpoint}`}
                      label={meta.label || t('pages.clients.config')}
                      text={text}
                      fileName={meta.fileName}
                      qrRemark={meta.qrRemark}
                      tagColor="orange"
                    />
                  );
                })}
              </>
            )}
          </>
        )}
      </Modal>

      <Modal
        open={ipsModalOpen}
        title={`${t('pages.inbounds.IPLimitlog')}${client?.email ? ` — ${client.email}` : ''}`}
        width={440}
        onCancel={() => setIpsModalOpen(false)}
        footer={[
          <Button
            key="refresh"
            icon={<ReloadOutlined aria-hidden />}
            loading={ipsLoading}
            onClick={loadIps}
          >
            {t('refresh')}
          </Button>,
          <Button
            key="clear"
            danger
            loading={ipsClearing}
            disabled={clientIps.length === 0}
            onClick={clearIps}
          >
            {t('pages.clients.clearAll')}
          </Button>,
          <Button key="close" type="primary" onClick={() => setIpsModalOpen(false)}>
            {t('close')}
          </Button>,
        ]}
      >
        {clientIps.length > 0 ? (
          <div style={{ maxHeight: 360, overflowY: 'auto' }}>
            {clientIps.map((entry, idx) => (
              <Tag
                key={idx}
                color="blue"
                style={{
                  display: 'block',
                  width: 'fit-content',
                  maxWidth: '100%',
                  marginBottom: 6,
                  padding: '2px 8px',
                  fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
                }}
              >
                {entry.ip}
                {entry.time ? ` (${entry.time})` : ''}
                {entry.node ? (
                  <span style={{ marginInlineStart: 6, opacity: 0.85, fontWeight: 600 }}>
                    @ {entry.node}
                  </span>
                ) : null}
              </Tag>
            ))}
          </div>
        ) : (
          <Tag>{t('tgbot.noIpRecord')}</Tag>
        )}
      </Modal>

      <ClientHwidListModal
        open={hwidsModalOpen}
        email={client?.email}
        hwids={clientHwids}
        loading={hwidsLoading}
        clearing={hwidsClearing}
        deletingId={deletingHwidId}
        blockingId={blockingHwidId}
        formatDate={dateLabel}
        onRefresh={loadHwids}
        onClearAll={clearHwids}
        onDelete={deleteHwid}
        onSetBlocked={setHwidBlocked}
        onClose={() => setHwidsModalOpen(false)}
      />
    </>
  );
}
