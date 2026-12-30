import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, Collapse, Divider, Form, Input, message, Modal, Spin, Tag } from 'antd';
import { ApiOutlined, SyncOutlined, DeleteOutlined, PlusOutlined } from '@ant-design/icons';
import { FormProvider, useForm, useWatch } from 'react-hook-form';

import { HttpUtil, SizeFormatter, ObjectUtil, Wireguard } from '@/utils';
import { FormField } from '@/components/form/rhf';
import DeletionImpactList from '../DeletionImpactList';
import type { DeletionImpact } from '../reference-cleanup';
import './WarpModal.css';

interface WarpModalProps {
  open: boolean;
  templateSettings: { outbounds?: { tag?: string }[] } | null;
  onClose: () => void;
  onAddOutbound: (outbound: Record<string, unknown>) => void;
  onResetOutbound: (payload: { index: number; outbound: Record<string, unknown> }) => void;
  planRemoveOutbound: (tag: string) => DeletionImpact;
  onRemoveOutbound: (tag: string) => void;
}

interface WarpData {
  access_token?: string;
  device_id?: string;
  license_key?: string;
  private_key?: string;
  client_id?: string;
}

interface WarpConfig {
  name?: string;
  model?: string;
  enabled?: boolean;
  config?: {
    client_id?: string;
    interface?: { addresses?: { v4?: string; v6?: string } };
    peers?: { public_key?: string; endpoint?: { host?: string } }[];
  };
  account?: {
    account_type?: string;
    role?: string;
    premium_data?: number;
    quota?: number;
    usage?: number;
  };
}

interface WarpFormValues {
  warpPlus: string;
  updateInterval: number;
}

const EMPTY: WarpFormValues = { warpPlus: '', updateInterval: 0 };

function addressesFor(addrs: { v4?: string; v6?: string }): string[] {
  const out: string[] = [];
  if (addrs.v4) out.push(`${addrs.v4}/32`);
  if (addrs.v6) out.push(`${addrs.v6}/128`);
  return out;
}

function reservedFor(clientId?: string): number[] {
  if (!clientId) return [];
  const decoded = atob(clientId);
  const out: number[] = [];
  for (let i = 0; i < decoded.length; i += 1) out.push(decoded.charCodeAt(i));
  return out;
}

export function buildWarpOutbound(
  data: WarpData | null,
  config: WarpConfig | null,
): Record<string, unknown> | null {
  const cfg = config?.config;
  if (!cfg?.peers?.length) return null;
  const peer = cfg.peers[0];
  return {
    tag: 'warp',
    protocol: 'wireguard',
    // ForceIP may resolve engage.cloudflareclient.com to its AAAA and a half-configured IPv6
    // host blackholes the handshake silently (#5205); sockopt drives that lookup since 26.9.30.
    streamSettings: { sockopt: { domainStrategy: 'ForceIPv4v6' } },
    // Targets inside the tunnel keep the IPv4 preference the removed settings key gave them.
    targetStrategy: 'ForceIPv4v6',
    settings: {
      mtu: 1420,
      secretKey: data?.private_key,
      address: addressesFor(cfg.interface?.addresses || {}),
      reserved: reservedFor(cfg.client_id ?? data?.client_id),
      peers: [{ publicKey: peer.public_key, endpoint: peer.endpoint?.host }],
      // Userspace TUN: kernel TUN needs CAP_NET_ADMIN + fwmark routing, fails silently on many
      // VPS setups, and differs from the connectivity test's path (always noKernelTun=true).
      noKernelTun: true,
    },
  };
}

interface WarpMasqueRegistration {
  privateKey: string;
  publicKey: string;
  address: string[];
  endpoint: string;
}

// Cloudflare serves WARP over MASQUE on HTTP/3 behind this SNI; the enrolled key and
// endpoint key replace user/pass, which xray-core refuses next to a warp block.
export function buildWarpMasqueOutbound(reg: WarpMasqueRegistration): Record<string, unknown> {
  return {
    tag: 'warp-masque',
    protocol: 'masque',
    settings: { address: reg.endpoint, port: 443 },
    streamSettings: {
      network: 'masque',
      security: 'tls',
      tlsSettings: { serverName: 'consumer-masque.cloudflareclient.com', alpn: ['h3'] },
      masqueSettings: {
        warp: { privateKey: reg.privateKey, publicKey: reg.publicKey, address: reg.address },
      },
    },
  };
}

/** Puts a new enrollment on a stored outbound and leaves the rest of it as the operator set it. */
function renewWarpMasqueOutbound(
  existing: Record<string, unknown>,
  reg: WarpMasqueRegistration,
): Record<string, unknown> {
  const fresh = buildWarpMasqueOutbound(reg);
  if (existing.protocol !== fresh.protocol) return fresh;
  const freshStream = fresh.streamSettings as Record<string, unknown>;
  const { masqueSettings, ...stream } = (existing.streamSettings ?? {}) as Record<string, unknown>;
  return {
    ...existing,
    settings: {
      ...(fresh.settings as object),
      ...(existing.settings as object | undefined),
      address: reg.endpoint,
    },
    streamSettings: {
      ...freshStream,
      ...stream,
      masqueSettings: {
        ...(masqueSettings as object | undefined),
        ...(freshStream.masqueSettings as object),
      },
    },
  };
}

export function mergeWarpRotation(
  existing: Record<string, unknown> | undefined,
  data: WarpData | null,
  config: WarpConfig | null,
): Record<string, unknown> | null {
  const cfg = config?.config;
  const peer = cfg?.peers?.[0];
  if (!cfg || !peer) return null;
  const base: Record<string, unknown> =
    existing && typeof existing === 'object'
      ? { ...existing }
      : { tag: 'warp', protocol: 'wireguard' };
  const prevSettings =
    base.settings && typeof base.settings === 'object'
      ? { ...(base.settings as Record<string, unknown>) }
      : {};
  const prevPeers = Array.isArray(prevSettings.peers)
    ? [...(prevSettings.peers as Record<string, unknown>[])]
    : [];
  const prevFirstPeer =
    prevPeers[0] && typeof prevPeers[0] === 'object'
      ? { ...(prevPeers[0] as Record<string, unknown>) }
      : {};
  prevFirstPeer.publicKey = peer.public_key;
  prevFirstPeer.endpoint = peer.endpoint?.host;
  prevPeers[0] = prevFirstPeer;
  prevSettings.secretKey = data?.private_key;
  prevSettings.address = addressesFor(cfg.interface?.addresses || {});
  prevSettings.reserved = reservedFor(cfg.client_id ?? data?.client_id);
  prevSettings.peers = prevPeers;
  base.settings = prevSettings;
  base.tag = 'warp';
  base.protocol = 'wireguard';
  return base;
}

export default function WarpModal({
  open,
  templateSettings,
  onClose,
  onAddOutbound,
  onResetOutbound,
  planRemoveOutbound,
  onRemoveOutbound,
}: WarpModalProps) {
  const { t } = useTranslation();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [modal, modalContextHolder] = Modal.useModal();
  const [loading, setLoading] = useState(false);
  const [warpData, setWarpData] = useState<WarpData | null>(null);
  const [warpConfig, setWarpConfig] = useState<WarpConfig | null>(null);
  const [dataFailed, setDataFailed] = useState(false);
  const [intervalLoaded, setIntervalLoaded] = useState(false);
  const [licenseError, setLicenseError] = useState('');
  const [stagedOutbound, setStagedOutbound] = useState<Record<string, unknown> | null>(null);
  const methods = useForm<WarpFormValues>({ defaultValues: EMPTY });
  const warpPlusValue = useWatch({ control: methods.control, name: 'warpPlus' }) ?? '';

  const warpOutboundIndex = useMemo(() => {
    const list = templateSettings?.outbounds;
    if (!list) return -1;
    return list.findIndex((o) => o?.tag === 'warp');
  }, [templateSettings?.outbounds]);

  const collectConfig = useCallback(
    (data: WarpData | null, config: WarpConfig | null): Record<string, unknown> | null => {
      const outbound = buildWarpOutbound(data, config);
      if (outbound) setStagedOutbound(outbound);
      return outbound;
    },
    [],
  );

  const fetchData = useCallback(async () => {
    setLoading(true);
    try {
      const msg = await HttpUtil.post<string>('/panel/api/xray/warp/data');
      let dataLoaded = Boolean(msg?.success);
      if (msg?.success) {
        try {
          setWarpData(msg.obj ? JSON.parse(msg.obj) : null);
        } catch {
          dataLoaded = false;
        }
      }
      setDataFailed(!dataLoaded);
      const settingMsg = await HttpUtil.post<Record<string, unknown>>('/panel/api/setting/all');
      if (settingMsg?.success && settingMsg.obj) {
        methods.setValue('updateInterval', Number(settingMsg.obj.warpUpdateInterval) || 0);
        setIntervalLoaded(true);
      }
    } finally {
      setLoading(false);
    }
  }, [methods]);

  const [wasOpen, setWasOpen] = useState(false);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) {
      setWarpConfig(null);
      setStagedOutbound(null);
      setLicenseError('');
      setIntervalLoaded(false);
      setLoading(true);
    }
  }

  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    void (async () => {
      await fetchData();
      if (cancelled) return;
    })();
    return () => {
      cancelled = true;
    };
  }, [open, fetchData]);

  async function register() {
    setLoading(true);
    try {
      const keys = Wireguard.generateKeypair();
      const msg = await HttpUtil.post<string>('/panel/api/xray/warp/reg', keys);
      if (msg?.success && msg.obj) {
        const resp = JSON.parse(msg.obj);
        setWarpData(resp.data);
        setWarpConfig(resp.config);
        collectConfig(resp.data, resp.config);
      }
    } finally {
      setLoading(false);
    }
  }

  async function getConfig() {
    setLoading(true);
    try {
      const msg = await HttpUtil.post<string>('/panel/api/xray/warp/config');
      if (msg?.success && msg.obj) {
        const parsed = JSON.parse(msg.obj);
        setWarpConfig(parsed);
        collectConfig(warpData, parsed);
      }
    } finally {
      setLoading(false);
    }
  }

  async function changeIp() {
    setLoading(true);
    try {
      const msg = await HttpUtil.post<string>('/panel/api/xray/warp/changeIp');
      if (msg?.success && msg.obj) {
        const parsed = JSON.parse(msg.obj);
        setWarpData(parsed.data);
        setWarpConfig(parsed.config);
        collectConfig(parsed.data, parsed.config);
        if (warpOutboundIndex >= 0) {
          const existing = templateSettings?.outbounds?.[warpOutboundIndex] as
            | Record<string, unknown>
            | undefined;
          const merged = mergeWarpRotation(existing, parsed.data, parsed.config);
          if (merged) {
            onResetOutbound({ index: warpOutboundIndex, outbound: merged });
          }
        }
        if (parsed.warning) {
          messageApi.warning(parsed.warning);
        }
        messageApi.success(t('pages.xray.warp.changeIpSuccess', 'WARP IP changed successfully!'));
      }
    } finally {
      setLoading(false);
    }
  }

  async function saveInterval() {
    setLoading(true);
    try {
      const msg = await HttpUtil.post('/panel/api/xray/warp/interval', {
        interval: methods.getValues('updateInterval'),
      });
      if (msg?.success) {
        messageApi.success(t('pages.settings.toasts.modifySettings'));
      }
    } finally {
      setLoading(false);
    }
  }

  async function updateLicense() {
    const licenseValue = methods.getValues('warpPlus');
    if (licenseValue.length < 26) return;
    setLoading(true);
    setLicenseError('');
    try {
      const msg = await HttpUtil.post<string>('/panel/api/xray/warp/license', {
        license: licenseValue,
      });
      if (msg?.success && msg.obj) {
        setWarpData(JSON.parse(msg.obj));
        setWarpConfig(null);
        methods.setValue('warpPlus', '');
      } else {
        setLicenseError(msg?.msg || t('pages.xray.warp.licenseError'));
      }
    } finally {
      setLoading(false);
    }
  }

  async function delConfig() {
    setLoading(true);
    try {
      const msg = await HttpUtil.post('/panel/api/xray/warp/del');
      if (msg?.success) {
        setWarpData(null);
        setWarpConfig(null);
        setStagedOutbound(null);
        onRemoveOutbound('warp');
        onClose();
      }
    } finally {
      setLoading(false);
    }
  }

  function confirmDelete() {
    modal.confirm({
      title: `${t('pages.xray.warp.deleteAccount')}?`,
      content: <DeletionImpactList impact={planRemoveOutbound('warp')} />,
      okText: t('delete'),
      okType: 'danger',
      cancelText: t('cancel'),
      onOk: delConfig,
    });
  }

  async function addMasqueOutbound() {
    setLoading(true);
    try {
      const msg = await HttpUtil.post<string>('/panel/api/xray/warp/regMasque');
      if (!msg?.success || !msg.obj) return;
      const registration = JSON.parse(msg.obj) as WarpMasqueRegistration;
      const outbounds = templateSettings?.outbounds ?? [];
      const index = outbounds.findIndex((o) => o?.tag === 'warp-masque');
      if (index >= 0) {
        const outbound = renewWarpMasqueOutbound(outbounds[index], registration);
        onResetOutbound({ index, outbound });
      } else {
        onAddOutbound(buildWarpMasqueOutbound(registration));
      }
      onClose();
    } finally {
      setLoading(false);
    }
  }

  function addOutbound() {
    if (!stagedOutbound) {
      messageApi.warning(t('pages.xray.warp.fetchFirst'));
      return;
    }
    onAddOutbound(stagedOutbound);
    onClose();
  }
  function resetOutbound() {
    const existing = templateSettings?.outbounds?.[warpOutboundIndex] as
      | Record<string, unknown>
      | undefined;
    const outbound =
      existing?.protocol === 'wireguard'
        ? mergeWarpRotation(existing, warpData, warpConfig)
        : stagedOutbound;
    if (!outbound) return;
    onResetOutbound({ index: warpOutboundIndex, outbound });
    onClose();
  }

  const hasWarp = !ObjectUtil.isEmpty(warpData);
  const hasConfig = !ObjectUtil.isEmpty(warpConfig);
  const loadFailedAlert = (
    <Alert
      type="error"
      showIcon
      title={t('somethingWentWrong')}
      action={
        <Button size="small" loading={loading} onClick={() => void fetchData()}>
          {t('refresh')}
        </Button>
      }
    />
  );

  return (
    <>
      {messageContextHolder}
      {modalContextHolder}
      <Modal open={open} title="Cloudflare WARP" footer={null} onCancel={onClose}>
        <FormProvider {...methods}>
          {dataFailed ? (
            loadFailedAlert
          ) : !hasWarp ? (
            <Button
              type="primary"
              loading={loading}
              icon={<ApiOutlined aria-hidden />}
              onClick={register}
            >
              {t('pages.xray.warp.createAccount')}
            </Button>
          ) : (
            <>
              <table className="warp-data-table">
                <tbody>
                  <tr className="row-odd">
                    <td>{t('pages.xray.warp.accessToken')}</td>
                    <td>{warpData?.access_token}</td>
                  </tr>
                  <tr>
                    <td>{t('pages.xray.warp.deviceId')}</td>
                    <td>{warpData?.device_id}</td>
                  </tr>
                  <tr className="row-odd">
                    <td>{t('pages.xray.warp.licenseKey')}</td>
                    <td>{warpData?.license_key}</td>
                  </tr>
                  <tr>
                    <td>{t('pages.xray.warp.privateKey')}</td>
                    <td>{warpData?.private_key}</td>
                  </tr>
                </tbody>
              </table>

              <Button
                loading={loading}
                type="primary"
                danger
                className="mt-8"
                icon={<DeleteOutlined aria-hidden />}
                onClick={confirmDelete}
              >
                {t('pages.xray.warp.deleteAccount')}
              </Button>

              <Divider className="zero-margin">{t('pages.xray.warp.settings')}</Divider>

              <Collapse
                className="my-10"
                items={[
                  {
                    key: '1',
                    label: t('pages.xray.warp.licenseKeyLabel'),
                    children: (
                      <Form
                        colon={false}
                        labelCol={{ md: { span: 6 } }}
                        wrapperCol={{ md: { span: 14 } }}
                      >
                        <FormField
                          name="warpPlus"
                          label={t('pages.xray.warp.key')}
                          onAfterChange={() => setLicenseError('')}
                        >
                          <Input placeholder={t('pages.xray.warp.keyPlaceholder')} />
                        </FormField>
                        <div className="license-actions mt-8">
                          <Button
                            type="primary"
                            disabled={warpPlusValue.length < 26}
                            loading={loading}
                            onClick={updateLicense}
                          >
                            {t('update')}
                          </Button>
                          {licenseError && (
                            <Alert
                              title={licenseError}
                              type="error"
                              showIcon
                              className="license-error"
                            />
                          )}
                        </div>
                      </Form>
                    ),
                  },
                  {
                    key: '2',
                    label: t('pages.xray.warp.autoUpdateIp', 'Auto Update IP Address'),
                    children: !intervalLoaded ? (
                      loading ? (
                        <Spin />
                      ) : (
                        loadFailedAlert
                      )
                    ) : (
                      <Form
                        colon={false}
                        labelCol={{ md: { span: 8 } }}
                        wrapperCol={{ md: { span: 12 } }}
                      >
                        <FormField
                          name="updateInterval"
                          label={t('pages.xray.warp.intervalDays', 'Interval (Days)')}
                          tooltip={t(
                            'pages.xray.warp.intervalDesc',
                            '0 to disable. Changes IP address automatically.',
                          )}
                          transform={{ output: (v) => Number(v) }}
                        >
                          <Input type="number" min={0} />
                        </FormField>
                        <Button
                          className="mt-8"
                          type="primary"
                          loading={loading}
                          onClick={saveInterval}
                        >
                          {t('save', 'Save')}
                        </Button>
                      </Form>
                    ),
                  },
                ]}
              />

              <Divider className="zero-margin">{t('pages.xray.warp.accountInfo')}</Divider>
              <div className="my-8">
                <Button
                  loading={loading}
                  type="primary"
                  icon={<SyncOutlined aria-hidden />}
                  onClick={getConfig}
                >
                  {t('refresh')}
                </Button>
                <Button
                  loading={loading}
                  type="primary"
                  className="ml-8"
                  icon={<SyncOutlined aria-hidden />}
                  onClick={changeIp}
                >
                  {t('pages.xray.warp.changeIp', 'Change IP')}
                </Button>
              </div>

              {hasConfig && (
                <>
                  <table className="warp-data-table">
                    <tbody>
                      <tr className="row-odd">
                        <td>{t('pages.xray.warp.deviceName')}</td>
                        <td>{warpConfig?.name}</td>
                      </tr>
                      <tr>
                        <td>{t('pages.xray.warp.deviceModel')}</td>
                        <td>{warpConfig?.model}</td>
                      </tr>
                      <tr className="row-odd">
                        <td>{t('pages.xray.warp.deviceEnabled')}</td>
                        <td>{String(warpConfig?.enabled)}</td>
                      </tr>
                      {warpConfig?.account && (
                        <>
                          <tr>
                            <td>{t('pages.xray.warp.accountType')}</td>
                            <td>{warpConfig.account.account_type}</td>
                          </tr>
                          <tr className="row-odd">
                            <td>{t('pages.xray.warp.role')}</td>
                            <td>{warpConfig.account.role}</td>
                          </tr>
                          <tr>
                            <td>{t('pages.xray.warp.warpPlusData')}</td>
                            <td>{SizeFormatter.sizeFormat(warpConfig.account.premium_data)}</td>
                          </tr>
                          <tr className="row-odd">
                            <td>{t('pages.xray.warp.quota')}</td>
                            <td>{SizeFormatter.sizeFormat(warpConfig.account.quota)}</td>
                          </tr>
                          {warpConfig.account.usage != null && (
                            <tr>
                              <td>{t('pages.xray.warp.usage')}</td>
                              <td>{SizeFormatter.sizeFormat(warpConfig.account.usage)}</td>
                            </tr>
                          )}
                        </>
                      )}
                    </tbody>
                  </table>

                  <Divider className="my-10">{t('pages.xray.outbound.outboundStatus')}</Divider>
                  {warpOutboundIndex >= 0 ? (
                    <>
                      <Tag color="green">{t('enabled')}</Tag>
                      <Button
                        type="primary"
                        danger
                        loading={loading}
                        className="ml-8"
                        onClick={resetOutbound}
                      >
                        {t('reset')}
                      </Button>
                    </>
                  ) : (
                    <>
                      <Tag color="orange">{t('disabled')}</Tag>
                      <Button
                        type="primary"
                        loading={loading}
                        className="ml-8"
                        icon={<PlusOutlined aria-hidden />}
                        onClick={addOutbound}
                      >
                        {t('pages.xray.warp.addOutbound')}
                      </Button>
                    </>
                  )}
                </>
              )}
            </>
          )}

          <Divider className="my-10">MASQUE</Divider>
          <Alert type="info" showIcon title={t('pages.xray.warp.masqueDesc')} />
          <Button
            type="primary"
            className="mt-8"
            loading={loading}
            icon={<PlusOutlined aria-hidden />}
            onClick={addMasqueOutbound}
          >
            {t('pages.xray.warp.addMasqueOutbound')}
          </Button>
        </FormProvider>
      </Modal>
    </>
  );
}
