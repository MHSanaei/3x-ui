import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Checkbox, Divider, Form, Input, message, Modal, Select, Space } from 'antd';
import { LoginOutlined } from '@ant-design/icons';
import { FormProvider, useForm, useWatch } from 'react-hook-form';

import { HttpUtil } from '@/utils';
import { FormField } from '@/components/form/rhf';
import { countryFlag, countryName } from '../outbounds/outbounds-tab-helpers';
import './PiaModal.css';

interface PiaOutboundRow {
  tag?: string;
  piaHostname?: string;
  settings?: unknown;
}

interface PiaModalProps {
  open: boolean;
  templateSettings: { outbounds?: PiaOutboundRow[] } | null;
  onClose: () => void;
  onAddOutbound: (outbound: Record<string, unknown>) => void;
  onResetOutbound: (payload: {
    index: number;
    outbound: Record<string, unknown>;
    oldTag?: string;
    newTag: string;
  }) => void;
}

interface PiaAccount {
  username?: string;
  accountHint?: string;
  autoRenew?: boolean;
  encryptionEnabled?: boolean;
}

interface PiaCountry {
  code: string;
}

interface PiaRegion {
  id: string;
  name: string;
}

interface PiaServer {
  hostname: string;
  ip: string;
  regionId: string;
  regionName: string;
}

interface PiaKey {
  tag: string;
  hostname: string;
  secretKey: string;
  address: string;
  publicKey: string;
  endpoint: string;
}

interface PiaFormValues {
  username: string;
  password: string;
  autoRenew: boolean;
  countryCode: string | null;
  regionId: string | null;
  hostname: string | null;
}

const EMPTY: PiaFormValues = {
  username: '',
  password: '',
  autoRenew: false,
  countryCode: null,
  regionId: null,
  hostname: null,
};

// antd warns on a null option value, so "All Regions" is a sentinel mapped back to null.
const ALL_REGIONS = '__all__';
const allRegionsTransform = {
  input: (value: unknown) => value ?? ALL_REGIONS,
  output: (value: unknown) => (value === ALL_REGIONS ? null : value),
};

function piaHostnameOf(outbound: PiaOutboundRow): string {
  if (typeof outbound.piaHostname === 'string' && outbound.piaHostname.trim()) {
    return outbound.piaHostname.trim();
  }
  return '';
}

function piaTagPart(s: string, stripDomain: boolean): string {
  s = s.trim().toLowerCase();
  if (stripDomain) {
    const i = s.indexOf('.');
    if (i > 0) s = s.slice(0, i);
  }
  return s.replaceAll('_', '-');
}

function piaOutboundTag(regionId: string, hostname: string): string {
  const region = piaTagPart(regionId, false);
  const server = piaTagPart(hostname, true);
  if (!region) return `pia-${server}`;
  return `pia-${region}-${server}`;
}

function buildPiaOutbound(key: PiaKey): Record<string, unknown> {
  return {
    tag: key.tag || `pia-${key.hostname}`,
    piaHostname: key.hostname,
    protocol: 'wireguard',
    settings: {
      secretKey: key.secretKey,
      address: [key.address],
      mtu: 1420,
      noKernelTun: true,
      peers: [
        {
          publicKey: key.publicKey,
          endpoint: key.endpoint,
          allowedIPs: ['0.0.0.0/0'],
          keepAlive: 25,
        },
      ],
    },
  };
}

/** Puts a new key on a stored outbound and leaves the rest of it as the operator set it. */
function renewPiaOutbound(existing: PiaOutboundRow, key: PiaKey): Record<string, unknown> {
  const fresh = buildPiaOutbound(key);
  const freshSettings = fresh.settings as Record<string, unknown>;
  const stored = (existing.settings ?? {}) as { peers?: unknown };
  const storedPeer = Array.isArray(stored.peers) ? stored.peers[0] : undefined;
  const [freshPeer] = freshSettings.peers as Record<string, unknown>[];
  return {
    ...fresh,
    ...existing,
    piaHostname: key.hostname,
    settings: {
      ...freshSettings,
      ...stored,
      secretKey: key.secretKey,
      address: [key.address],
      peers: [{ ...freshPeer, ...storedPeer, publicKey: key.publicKey, endpoint: key.endpoint }],
    },
  };
}

export default function PiaModal({
  open,
  templateSettings,
  onClose,
  onAddOutbound,
  onResetOutbound,
}: PiaModalProps) {
  const { t, i18n } = useTranslation();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [loading, setLoading] = useState(false);
  const [piaData, setPiaData] = useState<PiaAccount | null>(null);
  const [countries, setCountries] = useState<PiaCountry[]>([]);
  const [regions, setRegions] = useState<PiaRegion[]>([]);
  const [servers, setServers] = useState<PiaServer[]>([]);
  const methods = useForm<PiaFormValues>({ defaultValues: EMPTY });
  const autoRenew = useWatch({ control: methods.control, name: 'autoRenew' }) ?? false;
  const regionId = useWatch({ control: methods.control, name: 'regionId' });
  const hostname = useWatch({ control: methods.control, name: 'hostname' });
  const sessionRef = useRef(0);
  const locale = i18n.resolvedLanguage || i18n.language;

  const piaRows = useMemo(() => {
    const list = templateSettings?.outbounds;
    if (!list) return [];
    return list.flatMap((outbound, index) => {
      if (!outbound?.tag?.startsWith?.('pia-')) return [];
      return [{ index, tag: outbound.tag, hostname: piaHostnameOf(outbound) }];
    });
  }, [templateSettings?.outbounds]);

  const addedHostnames = useMemo(
    () => new Set(piaRows.map((row) => row.hostname).filter(Boolean)),
    [piaRows],
  );
  const addedTags = useMemo(
    () => new Set(piaRows.map((row) => row.tag).filter(Boolean)),
    [piaRows],
  );

  const filteredServers = useMemo(() => {
    if (!regionId) return servers;
    return servers.filter((s) => s.regionId === regionId);
  }, [regionId, servers]);

  const selectedServer = filteredServers.find((s) => s.hostname === hostname);
  const selectedTag = selectedServer
    ? piaOutboundTag(selectedServer.regionId, selectedServer.hostname)
    : '';
  const selectedAlreadyAdded = Boolean(
    (hostname && addedHostnames.has(hostname)) || (selectedTag && addedTags.has(selectedTag)),
  );

  useEffect(() => {
    methods.setValue('hostname', filteredServers.length > 0 ? filteredServers[0].hostname : null);
  }, [filteredServers, methods]);

  const clearAccountState = useCallback(() => {
    setPiaData(null);
    setCountries([]);
    setRegions([]);
    setServers([]);
    methods.reset(EMPTY);
  }, [methods]);

  const fetchCountries = useCallback(async (session: number) => {
    const msg = await HttpUtil.post<PiaCountry[]>('/panel/api/xray/pia/countries');
    if (sessionRef.current !== session) return;
    if (msg?.success && Array.isArray(msg.obj)) setCountries(msg.obj);
  }, []);

  const loadSession = useCallback(
    async (session: number) => {
      setLoading(true);
      try {
        const msg = await HttpUtil.post<PiaAccount | null>('/panel/api/xray/pia/data');
        if (sessionRef.current !== session) return;
        if (!msg?.success || !msg.obj) {
          clearAccountState();
          return;
        }
        setPiaData(msg.obj);
        await fetchCountries(session);
      } catch {
        if (sessionRef.current !== session) return;
        clearAccountState();
      } finally {
        if (sessionRef.current === session) setLoading(false);
      }
    },
    [clearAccountState, fetchCountries],
  );

  useEffect(() => {
    const session = ++sessionRef.current;
    if (!open) return;
    void loadSession(session);
    return () => {
      sessionRef.current += 1;
    };
  }, [open, loadSession]);

  async function login() {
    const session = sessionRef.current;
    setLoading(true);
    try {
      const msg = await HttpUtil.post<PiaAccount>('/panel/api/xray/pia/reg', {
        username: methods.getValues('username'),
        password: methods.getValues('password'),
        autoRenew: Boolean(methods.getValues('autoRenew')),
      });
      if (sessionRef.current !== session) return;
      if (msg?.success && msg.obj) {
        setPiaData(msg.obj);
        methods.setValue('password', '');
        methods.setValue('autoRenew', false);
        await fetchCountries(session);
      }
    } finally {
      if (sessionRef.current === session) setLoading(false);
    }
  }

  async function disableRenewal() {
    const session = sessionRef.current;
    setLoading(true);
    try {
      const msg = await HttpUtil.post<PiaAccount>('/panel/api/xray/pia/disableRenewal');
      if (sessionRef.current !== session) return;
      if (msg?.success && msg.obj) {
        setPiaData(msg.obj);
      }
    } finally {
      if (sessionRef.current === session) setLoading(false);
    }
  }

  async function logout() {
    const session = sessionRef.current;
    setLoading(true);
    try {
      const msg = await HttpUtil.post('/panel/api/xray/pia/del');
      if (sessionRef.current !== session) return;
      if (msg?.success) {
        clearAccountState();
      }
    } finally {
      if (sessionRef.current === session) setLoading(false);
    }
  }

  async function fetchServers(newCountryCode: string) {
    const session = sessionRef.current;
    const wanted = () =>
      sessionRef.current === session && methods.getValues('countryCode') === newCountryCode;
    setLoading(true);
    setServers([]);
    setRegions([]);
    methods.setValue('hostname', null);
    methods.setValue('regionId', null);
    try {
      const msg = await HttpUtil.post<{ regions?: PiaRegion[]; servers?: PiaServer[] }>(
        '/panel/api/xray/pia/servers',
        { countryCode: newCountryCode },
      );
      if (!wanted() || !msg?.success || !msg.obj) return;
      const nextRegions = msg.obj.regions || [];
      const nextServers = msg.obj.servers || [];
      setRegions(nextRegions);
      setServers(nextServers);
      if (nextServers.length === 0) messageApi.warning(t('pages.xray.pia.noServers'));
    } finally {
      if (wanted()) setLoading(false);
    }
  }

  async function provisionKey(selectedHostname: string, session: number): Promise<PiaKey | null> {
    if (!selectedHostname) return null;
    const msg = await HttpUtil.post<PiaKey>('/panel/api/xray/pia/addKey', {
      hostname: selectedHostname,
    });
    if (sessionRef.current !== session || !msg?.success) return null;
    if (!msg.obj?.secretKey || !msg.obj.publicKey || !msg.obj.endpoint || !msg.obj.address) {
      messageApi.error(t('pages.xray.pia.provisionFailed'));
      return null;
    }
    return msg.obj;
  }

  async function addOutbound() {
    const selected = methods.getValues('hostname');
    if (!selected || selectedAlreadyAdded) return;
    const session = sessionRef.current;
    setLoading(true);
    try {
      const key = await provisionKey(selected, session);
      if (sessionRef.current !== session || !key) return;
      const ob = buildPiaOutbound(key);
      const tag = typeof ob.tag === 'string' ? ob.tag : '';
      if (tag && templateSettings?.outbounds?.some((outbound) => outbound?.tag === tag)) return;
      onAddOutbound(ob);
      messageApi.success(t('pages.xray.pia.outboundAdded'));
    } finally {
      if (sessionRef.current === session) setLoading(false);
    }
  }

  async function resetOutbound(index: number, selectedHostname: string) {
    const existing = templateSettings?.outbounds?.[index];
    if (!selectedHostname || !existing?.tag) return;
    const session = sessionRef.current;
    setLoading(true);
    try {
      const key = await provisionKey(selectedHostname, session);
      if (sessionRef.current !== session || !key) return;
      onResetOutbound({
        index,
        outbound: renewPiaOutbound(existing, key),
        oldTag: existing.tag,
        newTag: existing.tag,
      });
      messageApi.success(t('pages.xray.pia.outboundUpdated'));
    } finally {
      if (sessionRef.current === session) setLoading(false);
    }
  }

  return (
    <>
      {messageContextHolder}
      <Modal open={open} title="Private Internet Access WireGuard" footer={null} onCancel={onClose}>
        <FormProvider {...methods}>
          {piaData == null ? (
            <Form
              colon={false}
              labelCol={{ md: { span: 6 } }}
              wrapperCol={{ md: { span: 18 } }}
              className="mt-20"
            >
              <p>{t('pages.xray.pia.renewalNotice')}</p>
              <FormField name="username" label={t('pages.xray.pia.username')}>
                <Input placeholder={t('pages.xray.pia.username')} autoComplete="username" />
              </FormField>
              <FormField name="password" label={t('pages.xray.pia.password')}>
                <Input.Password
                  placeholder={t('pages.xray.pia.password')}
                  autoComplete="current-password"
                />
              </FormField>
              <Form.Item wrapperCol={{ md: { offset: 6, span: 18 } }}>
                <Checkbox
                  data-testid="pia-auto-renew-checkbox"
                  checked={autoRenew}
                  onChange={(e) => methods.setValue('autoRenew', e.target.checked)}
                >
                  {t('pages.xray.pia.enableAutoRenew')}
                </Checkbox>
              </Form.Item>
              <Space className="mt-10" wrap>
                <Button
                  type="primary"
                  loading={loading}
                  icon={<LoginOutlined aria-hidden />}
                  onClick={() => void login()}
                >
                  {t('login')}
                </Button>
                <Button
                  danger
                  loading={loading}
                  data-testid="pia-clear-credentials"
                  onClick={() => void logout()}
                >
                  {t('pages.xray.pia.clearSavedCredentials')}
                </Button>
              </Space>
            </Form>
          ) : (
            <>
              <table className="pia-data-table">
                <tbody>
                  <tr className="row-odd">
                    <td>{t('pages.xray.pia.account')}</td>
                    <td>{piaData.accountHint || piaData.username}</td>
                  </tr>
                  <tr>
                    <td>{t('pages.xray.pia.automaticRenewal')}</td>
                    <td data-testid="pia-auto-renew">
                      {t(
                        piaData.autoRenew
                          ? 'pages.xray.pia.renewalEnabled'
                          : piaData.encryptionEnabled === false
                            ? 'pages.xray.pia.renewalUnavailable'
                            : 'pages.xray.pia.renewalDisabled',
                      )}
                      {piaData.autoRenew && (
                        <div>
                          <Button
                            size="small"
                            className="mt-8"
                            loading={loading}
                            data-testid="pia-disable-renewal"
                            onClick={() => void disableRenewal()}
                          >
                            {t('pages.xray.pia.disableRenewal')}
                          </Button>
                        </div>
                      )}
                    </td>
                  </tr>
                </tbody>
              </table>

              <Button
                loading={loading}
                type="primary"
                danger
                className="mt-8"
                onClick={() => void logout()}
              >
                {t('logout')}
              </Button>

              <Divider className="zero-margin">{t('pages.xray.warp.settings')}</Divider>

              <Form
                colon={false}
                labelCol={{ md: { span: 6 } }}
                wrapperCol={{ md: { span: 18 } }}
                className="mt-10"
              >
                <FormField
                  name="countryCode"
                  label={t('pages.xray.outbound.country')}
                  transform={{ input: (v) => v ?? undefined }}
                  onAfterChange={(v) => void fetchServers(v as string)}
                >
                  <Select
                    data-testid="pia-country-select"
                    showSearch={{ optionFilterProp: 'label' }}
                    options={countries.map((c) => {
                      const name = countryName(c.code, locale) || c.code;
                      const flag = countryFlag(c.code);
                      return {
                        value: c.code,
                        label: `${flag ? `${flag} ` : ''}${name} (${c.code})`,
                      };
                    })}
                  />
                </FormField>

                {regions.length > 0 && (
                  <FormField
                    name="regionId"
                    label={t('pages.xray.pia.region')}
                    transform={allRegionsTransform}
                  >
                    <Select
                      data-testid="pia-region-select"
                      showSearch={{ optionFilterProp: 'label' }}
                      options={[
                        { value: ALL_REGIONS, label: t('pages.xray.pia.allRegions') },
                        ...regions.map((r) => ({ value: r.id, label: r.name })),
                      ]}
                    />
                  </FormField>
                )}

                {filteredServers.length > 0 && (
                  <FormField name="hostname" label={t('pages.xray.outbound.server')}>
                    <Select
                      data-testid="pia-server-select"
                      showSearch={{ optionFilterProp: 'label' }}
                      options={filteredServers.map((s) => ({
                        value: s.hostname,
                        label: `${s.regionName} ${s.hostname} ${s.ip}`,
                      }))}
                    />
                  </FormField>
                )}
              </Form>

              <Button
                type="primary"
                className="mt-10"
                disabled={!hostname || selectedAlreadyAdded}
                loading={loading}
                onClick={() => void addOutbound()}
              >
                {t('pages.xray.warp.addOutbound')}
              </Button>
              {selectedAlreadyAdded && (
                <div className="pia-already-added">
                  {t('pages.xray.pia.alreadyAdded', { reset: t('reset') })}
                </div>
              )}

              {piaRows.length > 0 && (
                <>
                  <Divider className="my-10">{t('pages.xray.pia.addedServers')}</Divider>
                  <table className="pia-added-table" data-testid="pia-added-table">
                    <tbody>
                      {piaRows.map((row) => (
                        <tr key={`${row.index}-${row.tag}`}>
                          <td>{row.tag}</td>
                          <td>
                            <Button
                              type="primary"
                              danger
                              size="small"
                              loading={loading}
                              disabled={!row.tag}
                              data-testid={`pia-reset-${row.index}`}
                              onClick={() =>
                                void resetOutbound(row.index, row.hostname || row.tag || '')
                              }
                            >
                              {t('reset')}
                            </Button>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </>
              )}
            </>
          )}
        </FormProvider>
      </Modal>
    </>
  );
}
