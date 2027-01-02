import { subscriptionUrl } from '@/lib/clients/subscription-url';
import { useClientWireguardDevices } from '@/hooks/useClientWireguardDevices';
import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useNavigate } from 'react-router';
import {
  Alert,
  Button,
  Collapse,
  Divider,
  Empty,
  Modal,
  Segmented,
  Spin,
  Tag,
  Typography,
} from 'antd';
import { LockOutlined } from '@ant-design/icons';
import { RiftCrystalIcon } from '@/pages/settings/rift/riftTypes';
import { HttpUtil } from '@/utils';
import type { HappLinkResult, RiftLinkResult } from '@/generated/types';
import { HappLinkResultSchema, RiftLinkResultSchema } from '@/generated/zod';
import { isPostQuantumLink } from '@/lib/xray/inbound-link';
import { LinkTags, linkMetaText, parseLinkParts } from '@/lib/xray/link-label';
import { QrPanel } from '@/pages/inbounds/qr';
import { fitsInQrCode } from '@/pages/inbounds/qr/capacity';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import { formatTunnelConfigMeta } from '@/lib/inbounds/label';
import {
  buildWireguardDeviceConfigs,
  findWireguardInbounds,
  isWireguardClient,
} from './wireguardConfig';
import { buildAmneziaWGConfigs } from './amneziawgConfig';
import { buildTuicConfigs } from './tuicConfig';
import type { TunnelEndpoints, TunnelPeers } from '@/schemas/client';

interface SubSettings {
  enable: boolean;
  happLinkEnable?: boolean;
  subURI: string;
  subJsonURI: string;
  subJsonEnable: boolean;
  publicHost?: string;
}

interface ClientQrModalProps {
  open: boolean;
  client: ClientRecord | null;
  inboundsById: Record<number, InboundOption>;
  tunnelAllowedIPs?: Record<number, string>;
  subSettings?: SubSettings;
  tunnelEndpoints?: TunnelEndpoints;
  tunnelPeers?: TunnelPeers;
  onOpenChange: (open: boolean) => void;
}

interface ApiMsg<T = unknown> {
  success?: boolean;
  obj?: T;
}

type QrVariant = 'standard' | 'happ' | 'rift';
type HappError = 'too_long' | 'unavailable' | null;

const HAPP_CRYPT5_PREFIX = 'happ://crypt5/';
const HAPP_SETTINGS_PATH = '/settings?subscriptionTab=happ#subscription';
const RIFT_SETTINGS_PATH = '/settings?subscriptionTab=rift#subscription';

function hasHappForbiddenCharacter(link: string) {
  return Array.from(link).some((character) => {
    const codePoint = character.codePointAt(0) ?? 0;
    return /\s/u.test(character) || codePoint <= 0x1f || (codePoint >= 0x7f && codePoint <= 0x9f);
  });
}

function isValidHappCrypt5Link(link: string) {
  return (
    link.startsWith(HAPP_CRYPT5_PREFIX) &&
    link.length > HAPP_CRYPT5_PREFIX.length &&
    !hasHappForbiddenCharacter(link)
  );
}

interface SubscriptionQrPresentationProps {
  variant: QrVariant;
  standardLink: string;
  remark: string;
  happLink: string;
  happLoading: boolean;
  happError: HappError;
  happLinkEnabled: boolean;
  riftLink: RiftLinkResult | null;
  riftLoading: boolean;
  riftError: boolean;
  onVariantChange: (variant: QrVariant) => void;
  onRegenerate: () => void;
  onRetryRift: () => void;
  onOpenHappSettings: () => void;
  onOpenRiftSettings: () => void;
}

function SubscriptionQrPresentation({
  variant,
  standardLink,
  remark,
  happLink,
  happLoading,
  happError,
  happLinkEnabled,
  riftLink,
  riftLoading,
  riftError,
  onVariantChange,
  onRegenerate,
  onRetryRift,
  onOpenHappSettings,
  onOpenRiftSettings,
}: SubscriptionQrPresentationProps) {
  const { t } = useTranslation();
  const showHappQr = fitsInQrCode(happLink);
  const fallbackAddLink = `rift://add?url=${encodeURIComponent(standardLink)}`;
  const effectiveAddLink = riftLink?.addLink || fallbackAddLink;

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <Segmented<QrVariant>
        block
        value={variant}
        options={[
          { label: t('pages.clients.qrStandard'), value: 'standard' },
          {
            label: (
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                {!happLinkEnabled ? (
                  <LockOutlined aria-label={t('pages.clients.happLinkDisabledHint')} />
                ) : null}
                <bdi>{t('pages.clients.happLinkOptionLabel')}</bdi>
              </span>
            ),
            value: 'happ',
          },
          {
            label: (
              <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                <RiftCrystalIcon size={13} />
                <bdi>{t('pages.clients.riftLinkOptionLabel')}</bdi>
              </span>
            ),
            value: 'rift',
          },
        ]}
        onChange={onVariantChange}
      />
      {variant === 'standard' ? (
        <QrPanel value={standardLink} remark={remark} />
      ) : variant === 'rift' ? (
        <Spin aria-live="off" spinning={riftLoading}>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            {riftError ? (
              <>
                <Alert type="error" showIcon message={t('pages.clients.riftLinkErrorHint')} />
                <Button size="small" onClick={onRetryRift}>
                  {t('pages.clients.happLinkRetry')}
                </Button>
              </>
            ) : riftLink ? (
              <>
                {riftLink.rskEnabled && riftLink.rskDeepLink ? (
                  <>
                    <Typography.Text strong>{t('pages.clients.riftRskQrTitle')}</Typography.Text>
                    <QrPanel
                      value={riftLink.rskDeepLink}
                      remark={`${remark} — RSK1`}
                      showQr={fitsInQrCode(riftLink.rskDeepLink)}
                    />
                    {riftLink.rskKey ? (
                      <Typography.Paragraph
                        copyable={{ text: riftLink.rskKey }}
                        style={{ margin: 0, fontSize: 12, wordBreak: 'break-all' }}
                      >
                        <Tag color="blue">RSK1</Tag>
                        <Typography.Text code>{riftLink.rskKey}</Typography.Text>
                      </Typography.Paragraph>
                    ) : null}
                    <Divider style={{ margin: '4px 0' }} />
                  </>
                ) : riftLink.rskEnabled && riftLink.rskError ? (
                  <Alert type="warning" showIcon message={riftLink.rskError} />
                ) : null}
                <Typography.Text strong>{t('pages.clients.riftAddQrTitle')}</Typography.Text>
                <QrPanel
                  value={effectiveAddLink}
                  remark={`${remark} — Rift`}
                  showQr={fitsInQrCode(effectiveAddLink)}
                />
                {!riftLink.rskEnabled ? (
                  <Button size="small" onClick={onOpenRiftSettings}>
                    {t('pages.clients.riftSettingsAction')}
                  </Button>
                ) : null}
              </>
            ) : null}
          </div>
        </Spin>
      ) : !happLinkEnabled ? (
        <Empty
          image={<LockOutlined aria-hidden style={{ fontSize: 40, opacity: 0.45 }} />}
          styles={{ image: { height: 44, marginBottom: 12 } }}
          style={{
            minHeight: 190,
            margin: 0,
            padding: '20px 12px',
            display: 'flex',
            flexDirection: 'column',
            justifyContent: 'center',
          }}
          description={
            <div style={{ maxWidth: 400, margin: '0 auto' }}>
              <Typography.Text strong>{t('pages.clients.happLinkDisabledTitle')}</Typography.Text>
              <Typography.Paragraph type="secondary" style={{ margin: '6px 0 0' }}>
                {t('pages.clients.happLinkDisabledDescription')}
              </Typography.Paragraph>
            </div>
          }
        >
          <Button type="primary" onClick={onOpenHappSettings}>
            {t('pages.clients.happLinkSettingsAction')}
          </Button>
        </Empty>
      ) : (
        <div>
          <Alert
            style={{ marginBottom: 16 }}
            type="warning"
            showIcon
            title={t('pages.clients.happLinkDisclosure')}
          />
          <Spin aria-live="off" spinning={happLoading}>
            <div style={{ minHeight: happLoading ? 48 : undefined }}>
              {happLink ? (
                <>
                  {!showHappQr ? (
                    <Alert
                      style={{ marginBottom: 12 }}
                      type="info"
                      showIcon
                      title={t('pages.clients.happLinkQrTooLong')}
                    />
                  ) : null}
                  <QrPanel value={happLink} remark={remark} showQr={showHappQr} />
                </>
              ) : null}
              {happError ? (
                <Alert
                  type="error"
                  showIcon
                  title={
                    happError === 'too_long'
                      ? t('pages.clients.happLinkSourceTooLong')
                      : t('pages.clients.happLinkErrorHint', {
                          dashboard: t('menu.dashboard'),
                          logs: t('pages.index.logs'),
                        })
                  }
                />
              ) : null}
            </div>
          </Spin>
          {happLink || happError === 'unavailable' ? (
            <Button style={{ marginTop: 12 }} onClick={onRegenerate}>
              {happError ? t('pages.clients.happLinkRetry') : t('regenerate')}
            </Button>
          ) : null}
        </div>
      )}
    </div>
  );
}

const DEFAULT_SUB: SubSettings = {
  enable: false,
  happLinkEnable: false,
  subURI: '',
  subJsonURI: '',
  subJsonEnable: false,
  publicHost: '',
};

export default function ClientQrModal(props: ClientQrModalProps) {
  const subSettings = props.subSettings ?? DEFAULT_SUB;
  const subId = props.client?.subId ?? '';
  const subLink = subSettings.enable ? subscriptionUrl(subSettings.subURI, subId) : '';
  const happLinkEnabled = subSettings.happLinkEnable === true;
  // A gate or source change remounts this scope to clear Happ state and retire any in-flight response.
  const scopeKey = `${props.client?.id ?? ''}\0${subId}\0${subLink}\0${happLinkEnabled ? 1 : 0}`;

  return <ClientQrModalContent key={scopeKey} {...props} />;
}

function ClientQrModalContent({
  open,
  client,
  inboundsById,
  tunnelAllowedIPs,
  subSettings = DEFAULT_SUB,
  tunnelEndpoints,
  tunnelPeers,
  onOpenChange,
}: ClientQrModalProps) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [links, setLinks] = useState<string[]>([]);
  const [loading, setLoading] = useState(open && !!client?.subId);

  const subId = client?.subId;
  const subEnabled = !!subSettings?.enable;
  const subLink = subEnabled ? subscriptionUrl(subSettings.subURI, subId) : '';
  const subJsonLink =
    subEnabled && subSettings.subJsonEnable ? subscriptionUrl(subSettings.subJsonURI, subId) : '';
  const clientId = client?.id;
  const clientSubId = subId ?? '';
  const happLinkEnabled = subSettings.happLinkEnable === true;
  const [variant, setVariant] = useState<QrVariant>('standard');
  const [happAttempt, setHappAttempt] = useState(0);
  const [happLink, setHappLink] = useState('');
  const [happLoading, setHappLoading] = useState(false);
  const [happError, setHappError] = useState<HappError>(null);
  const [riftLink, setRiftLink] = useState<RiftLinkResult | null>(null);
  const [riftLoading, setRiftLoading] = useState(false);
  const [riftError, setRiftError] = useState(false);
  const [riftAttempt, setRiftAttempt] = useState(0);
  const canGenerateHapp =
    happLinkEnabled &&
    typeof clientId === 'number' &&
    Number.isSafeInteger(clientId) &&
    clientId > 0 &&
    !!clientSubId &&
    !!subLink;

  useEffect(() => {
    if (!open || variant !== 'happ' || !canGenerateHapp) return;

    let cancelled = false;

    (async () => {
      try {
        const msg = await HttpUtil.post<HappLinkResult>(
          `/panel/api/clients/happLink/${clientId}`,
          undefined,
          { silent: true },
        );
        if (cancelled) return;

        const result = HappLinkResultSchema.safeParse(msg?.obj);
        if (msg?.success && result.success && isValidHappCrypt5Link(result.data.encryptedLink)) {
          setHappLink(result.data.encryptedLink);
        } else {
          // Only this fixed API code is safe to localize; arbitrary error messages stay hidden.
          setHappError(
            msg?.success === false && msg.msg === 'happ_source_too_long'
              ? 'too_long'
              : 'unavailable',
          );
        }
      } catch {
        if (!cancelled) setHappError('unavailable');
      } finally {
        if (!cancelled) setHappLoading(false);
      }
    })();

    return () => {
      // A retired generation must never replace the QR for a newer modal scope.
      cancelled = true;
    };
  }, [open, variant, clientId, clientSubId, subLink, happAttempt, canGenerateHapp]);

  const selectVariant = useCallback(
    (nextVariant: QrVariant) => {
      const generateHapp = nextVariant === 'happ' && happLinkEnabled;
      setVariant(nextVariant);
      setHappLink('');
      setHappLoading(generateHapp && canGenerateHapp);
      setHappError(generateHapp && !canGenerateHapp ? 'unavailable' : null);
      if (nextVariant === 'rift' && subLink && typeof clientId === 'number' && clientId > 0) {
        setRiftLink(null);
        setRiftError(false);
        setRiftLoading(true);
      } else {
        setRiftLink(null);
        setRiftError(false);
        setRiftLoading(false);
      }
    },
    [canGenerateHapp, happLinkEnabled, subLink, clientId],
  );

  const retryRiftLink = useCallback(() => {
    setRiftLink(null);
    setRiftError(false);
    setRiftLoading(true);
    setRiftAttempt((attempt) => attempt + 1);
  }, []);

  const regenerateHappLink = useCallback(() => {
    setHappLink('');
    setHappLoading(canGenerateHapp);
    setHappError(canGenerateHapp ? null : 'unavailable');
    if (!canGenerateHapp) return;
    setHappAttempt((attempt) => attempt + 1);
  }, [canGenerateHapp]);

  const openHappSettings = useCallback(() => {
    // This path only exposes the operator gate; authorization and saving remain explicit in Settings.
    onOpenChange(false);
    navigate(HAPP_SETTINGS_PATH);
  }, [navigate, onOpenChange]);

  const openRiftSettings = useCallback(() => {
    onOpenChange(false);
    navigate(RIFT_SETTINGS_PATH);
  }, [navigate, onOpenChange]);

  useEffect(() => {
    if (!open || variant !== 'rift' || !subLink || typeof clientId !== 'number' || clientId < 1) {
      return;
    }
    let cancelled = false;
    (async () => {
      try {
        const msg = await HttpUtil.post<RiftLinkResult>(
          `/panel/api/clients/riftLink/${clientId}`,
          undefined,
          { silent: true },
        );
        if (!cancelled) {
          const parsed = msg?.success ? RiftLinkResultSchema.safeParse(msg.obj) : null;
          if (parsed?.success && parsed.data.addLink) {
            setRiftLink(parsed.data);
            setRiftError(false);
          } else {
            setRiftLink(null);
            setRiftError(true);
          }
        }
      } catch {
        if (!cancelled) {
          setRiftLink(null);
          setRiftError(true);
        }
      } finally {
        if (!cancelled) setRiftLoading(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [open, variant, clientId, subLink, riftAttempt]);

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

  const hasAnything =
    !!subLink ||
    !!subJsonLink ||
    wgConfigs.length > 0 ||
    awgConfigs.length > 0 ||
    tuicConfigs.length > 0 ||
    links.length > 0;

  // The reset runs during render so the effect only carries the request.
  const openSubId = open ? (client?.subId ?? '') : '';
  const [syncedSubId, setSyncedSubId] = useState(openSubId);
  if (openSubId !== syncedSubId) {
    setSyncedSubId(openSubId);
    setLinks([]);
    setLoading(!!openSubId);
    setVariant('standard');
    setHappLink('');
    setHappLoading(false);
    setHappError(null);
    setRiftLink(null);
    setRiftLoading(false);
  }

  useEffect(() => {
    if (!open || !client?.subId) return;
    let cancelled = false;
    (async () => {
      try {
        const msg = (await HttpUtil.get(
          `/panel/api/clients/subLinks/${encodeURIComponent(client.subId!)}`,
        )) as ApiMsg<string[]>;
        if (!cancelled) {
          setLinks(msg?.success && Array.isArray(msg.obj) ? msg.obj : []);
        }
      } finally {
        if (!cancelled) setLoading(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [open, client?.subId]);

  const [activeKey, setActiveKey] = useState<string[]>([]);

  const items = useMemo(() => {
    const out: { key: string; label: React.ReactNode; children: React.ReactNode }[] = [];
    if (subLink) {
      out.push({
        key: 'sub',
        label: t('subscription.title'),
        children: (
          <SubscriptionQrPresentation
            variant={variant}
            standardLink={subLink}
            remark={`${client?.email || ''} — ${t('subscription.title')}`}
            happLink={happLink}
            happLoading={happLoading}
            happError={happError}
            happLinkEnabled={happLinkEnabled}
            riftLink={riftLink}
            riftLoading={riftLoading}
            riftError={riftError}
            onVariantChange={selectVariant}
            onRegenerate={regenerateHappLink}
            onRetryRift={retryRiftLink}
            onOpenHappSettings={openHappSettings}
            onOpenRiftSettings={openRiftSettings}
          />
        ),
      });
    }
    if (subJsonLink) {
      out.push({
        key: 'subJson',
        label: `${t('subscription.title')} (JSON)`,
        children: <QrPanel value={subJsonLink} remark={`${client?.email || ''} — JSON`} />,
      });
    }
    links.forEach((link, idx) => {
      const parts = parseLinkParts(link);
      const meta = parts ? linkMetaText(parts) : '';
      const label: React.ReactNode = parts ? (
        <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
          <LinkTags parts={parts} />
          {meta && <span style={{ opacity: 0.6, fontSize: 12 }}>({meta})</span>}
        </span>
      ) : (
        `${t('pages.clients.link')} ${idx + 1}`
      );
      out.push({
        key: `l${idx}`,
        label,
        children: (
          <QrPanel
            value={link}
            remark={parts?.remark || `${client?.email || ''} #${idx + 1}`}
            showQr={!isPostQuantumLink(link)}
          />
        ),
      });
    });
    wgConfigs.forEach(({ inbound, deviceId, endpoint, text, enabled }) => {
      const meta = formatTunnelConfigMeta(inbound, client?.email, wgConfigs.length, endpoint);
      const label = (
        <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
          <Tag color="cyan" style={{ margin: 0 }}>
            {t('pages.clients.wireguardConfig')}
          </Tag>
          {!enabled && <Tag style={{ margin: 0 }}>{t('disabled')}</Tag>}
          {meta.label && <span style={{ opacity: 0.85, fontSize: 12 }}>{meta.label}</span>}
        </span>
      );
      out.push({
        key: `wg-config-${inbound.id}-${deviceId}-${endpoint}`,
        label,
        children: (
          <QrPanel
            value={text}
            remark={meta.qrRemark}
            downloadName={
              deviceId === 'primary'
                ? meta.fileName
                : meta.fileName.replace(/\.conf$/, `-${deviceId}.conf`)
            }
          />
        ),
      });
    });
    awgConfigs.forEach(({ inbound, endpoint, text }) => {
      const meta = formatTunnelConfigMeta(inbound, client?.email, awgConfigs.length, endpoint);
      const label = (
        <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
          <Tag color="purple" style={{ margin: 0 }}>
            {t('pages.clients.amneziaWgConfig')}
          </Tag>
          {meta.label && <span style={{ opacity: 0.85, fontSize: 12 }}>{meta.label}</span>}
        </span>
      );
      out.push({
        key: `awg-config-${inbound.id}-${endpoint}`,
        label,
        children: <QrPanel value={text} remark={meta.qrRemark} downloadName={meta.fileName} />,
      });
    });
    tuicConfigs.forEach(({ inbound, endpoint, text }) => {
      const meta = formatTunnelConfigMeta(
        inbound,
        client?.email,
        tuicConfigs.length,
        endpoint,
        'yaml',
      );
      out.push({
        key: `tuic-config-${inbound.id}-${endpoint}`,
        label: (
          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
            <Tag color="orange" style={{ margin: 0 }}>
              {t('pages.clients.tuicConfig')}
            </Tag>
            {meta.label && <span style={{ opacity: 0.85, fontSize: 12 }}>{meta.label}</span>}
          </span>
        ),
        children: <QrPanel value={text} remark={meta.qrRemark} downloadName={meta.fileName} />,
      });
    });
    return out;
  }, [
    subLink,
    subJsonLink,
    variant,
    happLink,
    happLoading,
    happError,
    happLinkEnabled,
    riftLink,
    riftLoading,
    riftError,
    wgConfigs,
    awgConfigs,
    links,
    client?.email,
    selectVariant,
    regenerateHappLink,
    retryRiftLink,
    openHappSettings,
    openRiftSettings,
    tuicConfigs,
    t,
  ]);

  // Expanding the first panel is a render-time adjustment, not a side effect.
  const firstKey = open && items.length > 0 ? items[0].key : null;
  const [syncedFirstKey, setSyncedFirstKey] = useState<string | null>(null);
  if (firstKey !== syncedFirstKey) {
    setSyncedFirstKey(firstKey);
    setActiveKey(firstKey ? [firstKey] : []);
  }

  return (
    <Modal
      open={open}
      title={client ? `${t('qrCode')} — ${client.email}` : t('qrCode')}
      footer={null}
      width={520}
      centered
      onCancel={() => onOpenChange(false)}
    >
      <Spin aria-live="off" spinning={loading}>
        {!client?.subId && !loading && (
          <div style={{ padding: 24, textAlign: 'center', opacity: 0.6 }}>
            {t('pages.clients.noSubId')}
          </div>
        )}
        {client?.subId && !hasAnything && !loading && (
          <div style={{ padding: 24, textAlign: 'center', opacity: 0.6 }}>
            {t('pages.clients.noLinks')}
          </div>
        )}
        {hasAnything && (
          <Collapse
            activeKey={activeKey}
            onChange={(keys) =>
              setActiveKey(typeof keys === 'string' ? [keys] : (keys as string[]))
            }
            items={items}
          />
        )}
      </Spin>
    </Modal>
  );
}
