import { useId, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Form,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Switch,
  Tabs,
  Typography,
  message,
} from 'antd';
import {
  CloudDownloadOutlined,
  ProfileOutlined,
  SafetyCertificateOutlined,
  ControlOutlined,
  NodeIndexOutlined,
  SettingOutlined,
  PartitionOutlined,
  DeploymentUnitOutlined,
  RocketOutlined,
} from '@ant-design/icons';
import { Controller, FormProvider, useForm, useWatch, type FieldErrors } from 'react-hook-form';
import { useQueryClient } from '@tanstack/react-query';

import { defaultSettingsQuery, publicHostOf } from '@/api/queries/defaultSettings';
import type { HostRecord } from '@/api/queries/useHostsQuery';
import { BulkAddHostSchema, type BulkAddHostValues } from '@/schemas/api/host';
import type { InboundOption } from '@/schemas/client';
import { ALPN_OPTION, UTLS_FINGERPRINT } from '@/schemas/primitives';
import { CipherSuitesSelect, selectTagRender } from '@/components/form';
import DynamicEchHelper from '@/components/form/DynamicEchHelper';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { useNodesQuery } from '@/api/queries/useNodesQuery';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { mergeCertPins, useRemoteCertPin } from '@/hooks/useRemoteCertPin';
import { catTabLabel } from '@/pages/settings/catTabLabel';
import { splitHostEntry, withHostPort } from '@/lib/hosts/host-port';
import { resolveShareHost } from '@/lib/xray/inbound-link';
import { supportsTcpTlsCertProbe } from '@/lib/xray/protocol-capabilities';
import HostAddressSelect from './HostAddressSelect';
import { HostFinalMaskForm, HostMuxForm, HostSockoptForm } from './json-forms';

type FormShape = Omit<BulkAddHostValues, 'isDisabled'> & {
  enable: boolean;
};

interface HostFormModalProps {
  open: boolean;
  mode: 'add' | 'edit';
  host: HostRecord | null;
  inboundOptions: InboundOption[];
  existingHosts: HostRecord[];
  save: (payload: BulkAddHostValues) => Promise<{ success?: boolean; msg?: string } | undefined>;
  onOpenChange: (open: boolean) => void;
}

const asString = (v: unknown): string => (typeof v === 'string' ? v : '');

// A blank entry inherits the inbound's address. Alone it is what an empty field means.
function namedAddresses(hosts: string[]): string[] {
  const entries = [...new Set(hosts.map((h) => h.trim()))];
  return entries.some(Boolean) ? entries : [];
}

function defaultsFor(host: HostRecord | null): FormShape {
  const initialSnis =
    host?.snis && host.snis.length > 0
      ? host.snis.filter((s) => s && s.trim() !== '')
      : host?.sni && host.sni.trim() !== ''
        ? [host.sni.trim()]
        : [];

  return {
    inboundIds: host?.inboundIds ?? [],
    hosts: namedAddresses(host?.hosts ?? []),
    sortOrder: host?.sortOrder ?? 0,
    remark: host?.remark ?? '',
    serverDescription: host?.serverDescription ?? '',
    enable: host ? !host.isDisabled : true,
    isHidden: host?.isHidden ?? false,
    tags: host?.tags ?? [],
    port: host?.port ?? 0,
    security: host?.security ? (host.security as BulkAddHostValues['security']) : 'same',
    sni: host?.sni ?? '',
    snis: initialSnis,
    sniSharedRandom: initialSnis.length > 1 && (host?.sniSharedRandom ?? false),
    hostHeader: host?.hostHeader ?? '',
    path: host?.path ?? '',
    alpn: (host?.alpn as BulkAddHostValues['alpn']) ?? [],
    fingerprint: host?.fingerprint as BulkAddHostValues['fingerprint'],
    cipherSuites: host?.cipherSuites ?? '',
    overrideSniFromAddress: host?.overrideSniFromAddress ?? false,
    keepSniBlank: host?.keepSniBlank ?? false,
    pinnedPeerCertSha256: host?.pinnedPeerCertSha256 ?? [],
    verifyPeerCertByName: (host?.verifyPeerCertByName as string | undefined) ?? '',
    allowInsecure: host?.allowInsecure ?? false,
    echConfigList: host?.echConfigList ?? '',
    muxParams: asString(host?.muxParams),
    sockoptParams: asString(host?.sockoptParams),
    finalMask: host?.finalMask ?? '',
    vlessRoute: host?.vlessRoute ?? '',
    excludeFromSubTypes:
      (host?.excludeFromSubTypes as BulkAddHostValues['excludeFromSubTypes']) ?? [],
    nodeGuids: host?.nodeGuids ?? [],
    mihomoIpVersion: host?.mihomoIpVersion as BulkAddHostValues['mihomoIpVersion'],
    mihomoX25519: host?.mihomoX25519 ?? false,
    shuffleHost: host?.shuffleHost ?? false,
    randomCount: host?.randomCount ?? 1,
  };
}

type HostCertPinPlan =
  | { fetchable: false }
  | {
      fetchable: true;
      inbound: InboundOption;
      address: string;
      needsDefaultSettings: boolean;
      port: number;
      hostSni: string;
      overrideSniFromAddress: boolean;
      keepSniBlank: boolean;
    };

function resolveHostCertPinPlan(
  values: Partial<FormShape>,
  inboundOptions: InboundOption[],
): HostCertPinPlan {
  const inboundIds = (values.inboundIds ?? []).filter((id): id is number => typeof id === 'number');
  if (inboundIds.length !== 1) return { fetchable: false };
  const inbound = inboundOptions.find((ib) => ib.id === inboundIds[0]);
  if (!inbound) return { fetchable: false };

  const effectiveSecurity = values.security === 'same' ? (inbound.security ?? '') : values.security;
  if (effectiveSecurity !== 'tls') return { fetchable: false };

  const alpn = (values.alpn ?? []).filter((v) => typeof v === 'string' && v.trim() !== '');
  if (!supportsTcpTlsCertProbe(inbound.protocol, inbound.network, alpn))
    return { fetchable: false };

  const entries = namedAddresses(values.hosts ?? []);
  if (entries.length > 1 || entries.some((h) => h.includes('/'))) return { fetchable: false };

  const cleanedSnis = (values.snis ?? []).map((s) => s.trim()).filter(Boolean);
  if (cleanedSnis.length > 1) return { fetchable: false };

  let address = '';
  let entryPort = 0;
  let needsDefaultSettings = false;
  if (entries.length === 1) {
    const parsed = splitHostEntry(entries[0]);
    address = parsed.address.trim();
    entryPort = parsed.port;
    if (!address) return { fetchable: false };
  } else {
    address = resolveShareHost(inbound, inbound.nodeAddress ?? '', '');
    needsDefaultSettings = !address;
  }

  const hostPort = Number(values.port) || 0;
  const inboundPort = Number(inbound.port) || 0;
  const port = entryPort !== 0 ? entryPort : hostPort !== 0 ? hostPort : inboundPort;
  if (!Number.isInteger(port) || port < 1 || port > 65535) return { fetchable: false };

  return {
    fetchable: true,
    inbound,
    address,
    needsDefaultSettings,
    port,
    hostSni: cleanedSnis[0] ?? '',
    overrideSniFromAddress: Boolean(values.overrideSniFromAddress),
    keepSniBlank: Boolean(values.keepSniBlank),
  };
}

function resolveHostEffectiveSni(
  plan: Extract<HostCertPinPlan, { fetchable: true }>,
  resolvedAddress: string,
): string {
  if (plan.keepSniBlank) return '';
  const hostSni = plan.overrideSniFromAddress ? resolvedAddress : plan.hostSni;
  return hostSni || plan.inbound.tlsServerName || '';
}

function hostCertPinScopeKey(values: Partial<FormShape>, inboundOptions: InboundOption[]): string {
  const inboundIds = (values.inboundIds ?? []).filter((id): id is number => typeof id === 'number');
  const inbound =
    inboundIds.length === 1 ? inboundOptions.find((ib) => ib.id === inboundIds[0]) : undefined;
  return JSON.stringify([
    inboundIds,
    (values.hosts ?? []).map((h) => h.trim()),
    Number(values.port) || 0,
    values.security ?? 'same',
    (values.snis ?? []).map((s) => s.trim()),
    Boolean(values.overrideSniFromAddress),
    Boolean(values.keepSniBlank),
    values.alpn ?? [],
    inbound
      ? [
          inbound.protocol ?? '',
          inbound.network ?? '',
          inbound.security ?? '',
          inbound.port ?? 0,
          inbound.nodeAddress ?? '',
          inbound.listen ?? '',
          inbound.shareAddr ?? '',
          inbound.shareAddrStrategy ?? '',
          inbound.tlsServerName ?? '',
        ]
      : null,
  ]);
}

export default function HostFormModal(props: HostFormModalProps) {
  const key = props.open ? (props.mode === 'add' ? 'add' : `edit:${props.host?.groupId}`) : null;
  const [session, setSession] = useState({ key, generation: 0 });
  if (key !== session.key) {
    setSession({ key, generation: session.generation + (key === null ? 0 : 1) });
  }
  return <HostFormSession key={session.generation} {...props} />;
}

function HostFormSession({
  open,
  mode,
  host,
  inboundOptions,
  existingHosts,
  save,
  onOpenChange,
}: HostFormModalProps) {
  const { t } = useTranslation();
  const uid = useId();
  const { isMobile } = useMediaQuery();
  const methods = useForm<FormShape>({ defaultValues: defaultsFor(mode === 'edit' ? host : null) });
  // Tags stored before the rule stay as they are: judging them would refuse every other edit of the host.
  const validateNewTags = (tags: string[]) => {
    const stored = methods.formState.defaultValues?.tags ?? [];
    return rhfZodValidate(BulkAddHostSchema.shape.tags)(
      tags.filter((tag) => !stored.includes(tag)),
    );
  };
  const [messageApi, messageContextHolder] = message.useMessage();
  const [modal, modalContextHolder] = Modal.useModal();
  const [loading, setLoading] = useState(false);
  const [fetchingPin, setFetchingPin] = useState(false);
  const [tab, setTab] = useState('basic');
  const [advancedTab, setAdvancedTab] = useState('adv-general');
  const queryClient = useQueryClient();
  const active = useRef(false);
  const commitAddressEdit = useRef<(() => boolean) | null>(null);
  const inboundOptionsRef = useRef(inboundOptions);

  useLayoutEffect(() => {
    inboundOptionsRef.current = inboundOptions;
  }, [inboundOptions]);

  useLayoutEffect(() => {
    active.current = open;
    return () => {
      active.current = false;
    };
  }, [open]);

  const security = (useWatch({ control: methods.control, name: 'security' }) ?? 'same') as string;
  const fingerprint = (useWatch({ control: methods.control, name: 'fingerprint' }) ?? '') as string;
  const watchedInboundIds = useWatch({ control: methods.control, name: 'inboundIds' });
  const watchedPort = useWatch({ control: methods.control, name: 'port' });
  const watchedSnis = useWatch({ control: methods.control, name: 'snis' });
  const watchedOverrideSni = useWatch({
    control: methods.control,
    name: 'overrideSniFromAddress',
  });
  const watchedKeepSniBlank = useWatch({ control: methods.control, name: 'keepSniBlank' });
  const watchedAlpn = useWatch({ control: methods.control, name: 'alpn' });
  const hasMultipleSnis = Boolean(
    watchedSnis && watchedSnis.filter((s) => typeof s === 'string' && s.trim() !== '').length > 1,
  );

  const hostSni = watchedSnis?.[0] ?? '';
  const hostEchConfig = useWatch({ control: methods.control, name: 'echConfigList' }) ?? '';
  const showTls = security === 'tls' || security === 'reality' || security === 'same';
  const showTlsExtras = security === 'tls' || security === 'same';
  const isCipherSuitesEnabled = showTlsExtras && (!fingerprint || fingerprint === 'unsafe');
  const watchedHosts = useWatch({ control: methods.control, name: 'hosts' });
  const hasCidr = Boolean(watchedHosts?.some((h) => typeof h === 'string' && h.includes('/')));

  const watchedTargetValues = useMemo(
    () => ({
      inboundIds: watchedInboundIds,
      hosts: watchedHosts,
      port: watchedPort,
      security: security as BulkAddHostValues['security'],
      snis: watchedSnis,
      overrideSniFromAddress: watchedOverrideSni,
      keepSniBlank: watchedKeepSniBlank,
      alpn: watchedAlpn,
    }),
    [
      watchedInboundIds,
      watchedHosts,
      watchedPort,
      security,
      watchedSnis,
      watchedOverrideSni,
      watchedKeepSniBlank,
      watchedAlpn,
    ],
  );
  const hostPinPlan = useMemo(
    () => resolveHostCertPinPlan(watchedTargetValues, inboundOptions),
    [watchedTargetValues, inboundOptions],
  );
  const pinScopeKey = useMemo(
    () => hostCertPinScopeKey(watchedTargetValues, inboundOptions),
    [watchedTargetValues, inboundOptions],
  );
  const fetchRemoteCertPins = useRemoteCertPin({
    messageApi,
    modal,
    setLoading: setFetchingPin,
    scopeKey: pinScopeKey,
    getScopeKey: () => hostCertPinScopeKey(methods.getValues(), inboundOptionsRef.current),
    active: open,
  });

  const { nodes } = useNodesQuery();

  const inboundSelectOptions = useMemo(
    () =>
      inboundOptions.map((ib) => ({
        value: ib.id,
        label: ib.remark || ib.tag || `#${ib.id}`,
      })),
    [inboundOptions],
  );

  // Copies of one server share its GUID, so one option stands for all of them.
  const nodeSelectOptions = useMemo(() => {
    const names = new Map<string, string[]>();
    for (const n of nodes) {
      if (n.guid) names.set(n.guid, [...(names.get(n.guid) ?? []), n.name || n.remark || n.guid]);
    }
    return Array.from(names, ([value, labels]) => ({ value, label: labels.join(', ') }));
  }, [nodes]);

  const alpnOptions = useMemo(
    () => Object.values(ALPN_OPTION).map((v) => ({ value: v, label: v })),
    [],
  );
  const fpOptions = useMemo(
    // '' = None first: Hysteria (and any no-uTLS host) must be selectable.
    () => [
      { value: '', label: t('none') },
      ...Object.values(UTLS_FINGERPRINT).map((v) => ({ value: v, label: v })),
    ],
    [t],
  );

  const hostOptions = useMemo(() => {
    const addresses = new Set<string>();
    for (const h of existingHosts || []) {
      if (h.hosts) {
        for (const addr of h.hosts) {
          if (addr && addr.trim() !== '') {
            addresses.add(addr);
          }
        }
      }
    }
    return Array.from(addresses).map((addr) => ({ value: addr, label: addr }));
  }, [existingHosts]);

  const sniOptions = useMemo(() => {
    const snis = new Set<string>();
    for (const h of existingHosts || []) {
      if (h.snis) {
        for (const s of h.snis) {
          if (s && s.trim() !== '') snis.add(s.trim());
        }
      }
      if (h.sni && h.sni.trim() !== '') {
        snis.add(h.sni.trim());
      }
    }
    return Array.from(snis).map((s) => ({ value: s, label: s }));
  }, [existingHosts]);

  // Automatic pin fetch runs only for a single unambiguous TCP/TLS endpoint.
  const pinFromRemote = async () => {
    if (commitAddressEdit.current?.() === false) return;
    const plan = resolveHostCertPinPlan(methods.getValues(), inboundOptions);
    if (!plan.fetchable) {
      messageApi.warning(t('pages.hosts.hints.pinFetchUnavailable'));
      return;
    }
    const capturedScope = hostCertPinScopeKey(methods.getValues(), inboundOptionsRef.current);
    const targetSource = plan.needsDefaultSettings
      ? async () => {
          const defaults = await queryClient.query(defaultSettingsQuery);
          const fallback = publicHostOf(defaults).trim();
          const address = fallback
            ? resolveShareHost(plan.inbound, plan.inbound.nodeAddress ?? '', fallback)
            : '';
          if (!address) {
            if (
              active.current &&
              hostCertPinScopeKey(methods.getValues(), inboundOptionsRef.current) === capturedScope
            ) {
              messageApi.warning(t('pages.hosts.hints.pinFetchUnavailable'));
            }
            return null;
          }
          return {
            server: withHostPort([address], plan.port)[0],
            sni: resolveHostEffectiveSni(plan, address),
          };
        }
      : {
          server: withHostPort([plan.address], plan.port)[0],
          sni: resolveHostEffectiveSni(plan, plan.address),
        };
    await fetchRemoteCertPins(targetSource, (hashes) =>
      methods.setValue(
        'pinnedPeerCertSha256',
        mergeCertPins(methods.getValues('pinnedPeerCertSha256') ?? [], hashes),
        { shouldDirty: true },
      ),
    );
  };

  const onFinish = async (values: FormShape) => {
    if (loading) return;
    const { enable, ...rest } = values;
    const isDisabled = !enable;
    const cleanedSnis = (rest.snis || []).map((s) => s.trim()).filter(Boolean);
    const payload: BulkAddHostValues = {
      ...rest,
      hosts: namedAddresses(rest.hosts ?? []),
      sni: cleanedSnis[0] ?? '',
      snis: cleanedSnis,
      sniSharedRandom: cleanedSnis.length > 1 && Boolean(rest.sniSharedRandom),
      isDisabled,
    };
    setLoading(true);
    try {
      const res = await save(payload);
      if (active.current && res?.success) onOpenChange(false);
    } catch (err) {
      console.error(err);
    } finally {
      if (active.current) setLoading(false);
    }
  };

  const showFirstError = (errors: FieldErrors<FormShape>) => {
    if (errors.remark || errors.inboundIds || errors.hosts || errors.tags) setTab('basic');
    else if (errors.snis) setTab('security');
    else if (errors.vlessRoute) {
      setTab('advanced');
      setAdvancedTab('adv-general');
    }
  };

  return (
    <Modal
      open={open}
      title={t(mode === 'add' ? 'pages.hosts.addHost' : 'pages.hosts.editHost')}
      onOk={(event) => {
        if (commitAddressEdit.current?.() === false) return;
        void methods.handleSubmit(onFinish, showFirstError)(event);
      }}
      onCancel={() => onOpenChange(false)}
      confirmLoading={loading}
      okText={t('save')}
      cancelText={t('cancel')}
      destroyOnHidden
      width={isMobile ? '95vw' : 760}
    >
      {messageContextHolder}
      {modalContextHolder}
      <FormProvider {...methods}>
        <Form
          className="compact-form"
          colon={false}
          labelCol={{ sm: { span: 8 } }}
          wrapperCol={{ sm: { span: 14 } }}
          labelWrap
        >
          <Tabs
            activeKey={tab}
            onChange={setTab}
            items={[
              {
                key: 'basic',
                forceRender: true,
                label: catTabLabel(
                  <ProfileOutlined aria-hidden />,
                  t('pages.hosts.sections.basic'),
                  isMobile,
                ),
                children: (
                  <>
                    <FormField
                      name="remark"
                      label={t('pages.hosts.fields.remark')}
                      tooltip={t('pages.hosts.hints.remark')}
                      rules={{ validate: rhfZodValidate(BulkAddHostSchema.shape.remark) }}
                    >
                      <Input maxLength={256} />
                    </FormField>
                    <FormField
                      name="serverDescription"
                      label={t('pages.hosts.fields.serverDescription')}
                      tooltip={t('pages.hosts.hints.serverDescription')}
                    >
                      <Input maxLength={64} />
                    </FormField>
                    <FormField
                      name="inboundIds"
                      label={t('pages.hosts.fields.inbound')}
                      rules={{ validate: rhfZodValidate(BulkAddHostSchema.shape.inboundIds) }}
                    >
                      <Select
                        mode="multiple"
                        tagRender={selectTagRender}
                        options={inboundSelectOptions}
                        showSearch={{ optionFilterProp: 'label' }}
                        placeholder={t('pages.hosts.selectInbound')}
                      />
                    </FormField>
                    <FormField
                      name="hosts"
                      label={t('pages.hosts.fields.address')}
                      tooltip={t('pages.hosts.hints.address')}
                      rules={{ validate: rhfZodValidate(BulkAddHostSchema.shape.hosts) }}
                    >
                      <HostAddressSelect
                        options={hostOptions}
                        commitEditRef={commitAddressEdit}
                        validateEdit={() => void methods.trigger('hosts')}
                      />
                    </FormField>
                    {hasCidr && (
                      <FormField name="randomCount" label={t('pages.hosts.fields.randomCount')}>
                        <InputNumber min={1} max={100} style={{ width: '100%' }} />
                      </FormField>
                    )}
                    <FormField
                      name="port"
                      label={t('pages.hosts.fields.port')}
                      tooltip={t('pages.hosts.hints.port')}
                      onAfterChange={(value) =>
                        methods.setValue(
                          'hosts',
                          withHostPort(methods.getValues('hosts') ?? [], Number(value) || 0),
                        )
                      }
                    >
                      <InputNumber min={0} max={65535} />
                    </FormField>
                    <FormField
                      name="tags"
                      label={t('pages.hosts.fields.tags')}
                      tooltip={t('pages.hosts.hints.tags')}
                      rules={{ validate: validateNewTags }}
                    >
                      <Select
                        mode="tags"
                        maxCount={10}
                        tagRender={selectTagRender}
                        allowClear
                        tokenSeparators={[',']}
                      />
                    </FormField>
                    <FormField
                      name="nodeGuids"
                      label={t('pages.hosts.fields.nodeGuids')}
                      tooltip={t('pages.hosts.hints.nodeGuids')}
                    >
                      <Select
                        mode="multiple"
                        tagRender={selectTagRender}
                        allowClear
                        options={nodeSelectOptions}
                        showSearch={{ optionFilterProp: 'label' }}
                      />
                    </FormField>
                    <FormField
                      name="enable"
                      label={t('pages.hosts.fields.enable')}
                      valueProp="checked"
                    >
                      <Switch />
                    </FormField>
                  </>
                ),
              },
              {
                key: 'security',
                forceRender: true,
                label: catTabLabel(
                  <SafetyCertificateOutlined aria-hidden />,
                  t('pages.hosts.sections.security'),
                  isMobile,
                ),
                children: (
                  <>
                    <FormField name="security" label={t('pages.hosts.fields.security')}>
                      <Select
                        options={['same', 'tls', 'none', 'reality'].map((v) => ({
                          value: v,
                          label: v,
                        }))}
                      />
                    </FormField>
                    {showTls && (
                      <>
                        <FormField
                          name="snis"
                          label={t('pages.hosts.fields.sni')}
                          rules={{ validate: rhfZodValidate(BulkAddHostSchema.shape.snis) }}
                        >
                          <Select
                            mode="tags"
                            tagRender={selectTagRender}
                            options={sniOptions}
                            tokenSeparators={[',', ';', ' ']}
                            placeholder="sni.example.com, sni2.example.com"
                          />
                        </FormField>
                        {hasMultipleSnis && (
                          <FormField
                            name="sniSharedRandom"
                            label={t('pages.hosts.fields.sniSharedRandom')}
                            valueProp="checked"
                          >
                            <Switch />
                          </FormField>
                        )}
                        <FormField
                          name="overrideSniFromAddress"
                          label={t('pages.hosts.fields.overrideSniFromAddress')}
                          valueProp="checked"
                        >
                          <Switch />
                        </FormField>
                        <FormField
                          name="keepSniBlank"
                          label={t('pages.hosts.fields.keepSniBlank')}
                          valueProp="checked"
                        >
                          <Switch />
                        </FormField>
                        <FormField name="fingerprint" label={t('pages.hosts.fields.fingerprint')}>
                          <Select allowClear options={fpOptions} />
                        </FormField>
                      </>
                    )}
                    {showTlsExtras && (
                      <>
                        <FormField name="alpn" label={t('pages.hosts.fields.alpn')}>
                          <Select
                            mode="multiple"
                            tagRender={selectTagRender}
                            allowClear
                            options={alpnOptions}
                          />
                        </FormField>
                        <FormField
                          name="cipherSuites"
                          label={t('pages.inbounds.form.cipherSuites')}
                        >
                          <CipherSuitesSelect
                            disabled={!isCipherSuitesEnabled}
                            placeholder={t('pages.inbounds.form.autoOption')}
                          />
                        </FormField>
                        <Form.Item
                          htmlFor={`${uid}-pins`}
                          label={t('pages.hosts.fields.pins')}
                          extra={
                            !hostPinPlan.fetchable ? (
                              <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                                {t('pages.hosts.hints.pinFetchUnavailable')}
                              </Typography.Text>
                            ) : undefined
                          }
                        >
                          <Space.Compact block>
                            <FormField name="pinnedPeerCertSha256" noStyle>
                              <Select
                                id={`${uid}-pins`}
                                mode="tags"
                                tagRender={selectTagRender}
                                allowClear
                                tokenSeparators={[',']}
                                placeholder={t(
                                  'pages.inbounds.form.pinnedPeerCertSha256Placeholder',
                                )}
                                style={{ width: 'calc(100% - 32px)' }}
                              />
                            </FormField>
                            <Button
                              icon={<CloudDownloadOutlined aria-hidden />}
                              onClick={() => void pinFromRemote()}
                              loading={fetchingPin}
                              disabled={!hostPinPlan.fetchable}
                              aria-label={t('pages.inbounds.form.pinFromRemote')}
                              title={t(
                                hostPinPlan.fetchable
                                  ? 'pages.inbounds.form.pinFromRemote'
                                  : 'pages.hosts.hints.pinFetchUnavailable',
                              )}
                            />
                          </Space.Compact>
                        </Form.Item>
                        <FormField
                          name="verifyPeerCertByName"
                          label={t('pages.hosts.fields.verifyPeerCertByName')}
                          tooltip={t('pages.inbounds.form.verifyPeerCertByNameTip')}
                        >
                          <Input placeholder="example.com" />
                        </FormField>
                        <FormField
                          name="allowInsecure"
                          label={t('pages.hosts.fields.allowInsecure')}
                          tooltip={t('pages.hosts.hints.allowInsecure')}
                          valueProp="checked"
                        >
                          <Switch />
                        </FormField>
                        <FormField
                          name="echConfigList"
                          label={t('pages.inbounds.form.echConfigList')}
                          extra={
                            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                              {t('pages.inbounds.form.echConfigListHint')}
                            </Typography.Text>
                          }
                        >
                          <Input.TextArea
                            rows={2}
                            placeholder={t('pages.inbounds.form.echDynamicPlaceholder')}
                          />
                        </FormField>
                        <Form.Item label=" " style={{ marginBottom: 8 }}>
                          <DynamicEchHelper
                            value={hostEchConfig}
                            sni={hostSni}
                            onApply={(next) =>
                              methods.setValue('echConfigList', next, { shouldDirty: true })
                            }
                          />
                        </Form.Item>
                        <Alert
                          type="info"
                          showIcon
                          data-testid="ech-cdn-warning"
                          title={t('pages.inbounds.form.echCdnWarningTitle')}
                          description={t('pages.inbounds.form.echCdnWarningBody')}
                        />
                      </>
                    )}
                  </>
                ),
              },
              {
                key: 'advanced',
                forceRender: true,
                label: catTabLabel(
                  <ControlOutlined aria-hidden />,
                  t('pages.hosts.sections.advanced'),
                  isMobile,
                ),
                children: (
                  <Tabs
                    size="small"
                    activeKey={advancedTab}
                    onChange={setAdvancedTab}
                    items={[
                      {
                        key: 'adv-general',
                        forceRender: true,
                        label: catTabLabel(
                          <SettingOutlined aria-hidden />,
                          t('pages.hosts.sections.general'),
                          isMobile,
                        ),
                        children: (
                          <>
                            <FormField name="hostHeader" label={t('pages.hosts.fields.hostHeader')}>
                              <Input />
                            </FormField>
                            <FormField name="path" label={t('pages.hosts.fields.path')}>
                              <Input />
                            </FormField>
                            <FormField
                              name="vlessRoute"
                              label={t('pages.hosts.fields.vlessRoute')}
                              tooltip={t('pages.hosts.hints.vlessRoute')}
                              rules={{
                                validate: rhfZodValidate(BulkAddHostSchema.shape.vlessRoute),
                              }}
                            >
                              <Input placeholder="443" />
                            </FormField>
                            <FormField
                              name="excludeFromSubTypes"
                              label={t('pages.hosts.fields.excludeFromSubTypes')}
                            >
                              <Select
                                mode="multiple"
                                tagRender={selectTagRender}
                                allowClear
                                options={['raw', 'json', 'clash'].map((v) => ({
                                  value: v,
                                  label: v,
                                }))}
                              />
                            </FormField>
                          </>
                        ),
                      },
                      {
                        key: 'adv-mux',
                        forceRender: true,
                        label: catTabLabel(
                          <PartitionOutlined aria-hidden />,
                          t('pages.hosts.fields.muxParams'),
                          isMobile,
                        ),
                        children: (
                          <Form.Item noStyle>
                            <Controller
                              control={methods.control}
                              name="muxParams"
                              render={({ field }) => (
                                <HostMuxForm value={field.value} onChange={field.onChange} />
                              )}
                            />
                          </Form.Item>
                        ),
                      },
                      {
                        key: 'adv-sockopt',
                        forceRender: true,
                        label: catTabLabel(
                          <DeploymentUnitOutlined aria-hidden />,
                          t('pages.hosts.fields.sockoptParams'),
                          isMobile,
                        ),
                        children: (
                          <Form.Item noStyle>
                            <Controller
                              control={methods.control}
                              name="sockoptParams"
                              render={({ field }) => (
                                <HostSockoptForm value={field.value} onChange={field.onChange} />
                              )}
                            />
                          </Form.Item>
                        ),
                      },
                      {
                        key: 'adv-finalmask',
                        forceRender: true,
                        label: catTabLabel(
                          <RocketOutlined aria-hidden />,
                          t('pages.hosts.fields.finalMask'),
                          isMobile,
                        ),
                        children: (
                          <Form.Item noStyle>
                            <Controller
                              control={methods.control}
                              name="finalMask"
                              render={({ field }) => (
                                <HostFinalMaskForm value={field.value} onChange={field.onChange} />
                              )}
                            />
                          </Form.Item>
                        ),
                      },
                    ]}
                  />
                ),
              },
              {
                key: 'clash',
                forceRender: true,
                label: catTabLabel(
                  <NodeIndexOutlined aria-hidden />,
                  t('pages.hosts.sections.clash'),
                  isMobile,
                ),
                children: (
                  <>
                    <FormField
                      name="mihomoIpVersion"
                      label={t('pages.hosts.fields.mihomoIpVersion')}
                    >
                      <Select
                        allowClear
                        options={['dual', 'ipv4', 'ipv6', 'ipv4-prefer', 'ipv6-prefer'].map(
                          (v) => ({ value: v, label: v }),
                        )}
                      />
                    </FormField>
                    <FormField
                      name="mihomoX25519"
                      label={t('pages.hosts.fields.mihomoX25519')}
                      tooltip={t('pages.hosts.hints.mihomoX25519')}
                      valueProp="checked"
                    >
                      <Switch />
                    </FormField>
                    <FormField
                      name="shuffleHost"
                      label={t('pages.hosts.fields.shuffleHost')}
                      valueProp="checked"
                    >
                      <Switch />
                    </FormField>
                  </>
                ),
              },
            ]}
          />
        </Form>
      </FormProvider>
    </Modal>
  );
}
