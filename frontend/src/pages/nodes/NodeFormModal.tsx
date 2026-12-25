import { useEffect, useMemo, useRef, useState } from 'react';
import type { ComponentProps } from 'react';
import { z } from 'zod';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Checkbox,
  Col,
  Form,
  Input,
  InputNumber,
  Modal,
  Row,
  Select,
  Switch,
  message,
} from 'antd';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { selectTagRender } from '@/components/form';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import type { RemoteInboundOption } from '@/api/queries/useNodeMutations';
import type { Msg } from '@/utils';
import {
  NodeFormSchema,
  transferDefaults,
  type NodeFormValues,
  type ProbeResult,
} from '@/schemas/node';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { useOutboundTagGroups } from '@/api/queries/useOutboundTags';
import { keys } from '@/api/queryKeys';
import { fetchXrayConfig } from '@/hooks/useXraySetting';
import type { XrayConfigPayload } from '@/schemas/xray';
import './NodeFormModal.css';

// The transfer probe accepts only explicit proxy outbounds in the panel template.
// It must never fall back to the management route, a subscription or a balancer.
const probeProtocols = new Set([
  'vless',
  'vmess',
  'trojan',
  'shadowsocks',
  'http',
  'socks',
  'wireguard',
  'hysteria',
  'hysteria2',
  'tuic',
]);

const ipv4 = z.ipv4();
function literalIP(value: unknown): string | undefined {
  if (typeof value !== 'string') return;
  const ip = value.trim();
  if (ipv4.safeParse(ip).success) return ip;
  const host = ip.startsWith('[') ? ip : '[' + ip + ']';
  if (/^\[[0-9a-f:.]+\]$/i.test(host) && URL.canParse('http://' + host)) {
    return new URL('http://' + host).hostname;
  }
}

function probeTags({ xraySetting }: XrayConfigPayload) {
  const reserved = new Set(xraySetting.routing?.balancers?.map((b) => b.tag));
  const tags = new Map<string, string | undefined>();
  for (const { tag, protocol, enabled, settings } of xraySetting.outbounds ?? []) {
    if (!tag || tag.trim() !== tag) continue;
    // The probe rejects ambiguous tags, including duplicates of a disabled outbound.
    if (reserved.has(tag)) {
      tags.delete(tag);
      continue;
    }
    reserved.add(tag);
    if (enabled !== false && probeProtocols.has(protocol?.toLowerCase() ?? '')) {
      const target = settings as
        | { address?: string; servers?: { address?: string }[]; vnext?: { address?: string }[] }
        | undefined;
      tags.set(
        tag,
        literalIP(target?.address ?? target?.servers?.[0]?.address ?? target?.vnext?.[0]?.address),
      );
    }
  }
  return tags;
}

type Mode = 'add' | 'edit';

interface NodeFormModalProps {
  open: boolean;
  mode: Mode;
  focusTransfer?: boolean;
  node: NodeRecord | null;
  testConnection: (payload: Partial<NodeRecord>) => Promise<Msg<ProbeResult>>;
  fetchFingerprint: (payload: Partial<NodeRecord>) => Promise<Msg<string>>;
  fetchInbounds: (payload: Partial<NodeRecord>) => Promise<Msg<RemoteInboundOption[]>>;
  save: (payload: Partial<NodeRecord>) => Promise<Msg<unknown>>;
  onOpenChange: (open: boolean) => void;
}

function initialFormValues(node: NodeRecord | null): NodeFormValues {
  const defaults: NodeFormValues = {
    id: 0,
    name: '',
    remark: '',
    scheme: 'https',
    address: '',
    port: 2053,
    basePath: '/',
    apiToken: '',
    hasStoredToken: false,
    enable: true,
    allowPrivateAddress: false,
    tlsVerifyMode: 'verify',
    pinnedCertSha256: '',
    inboundSyncMode: 'all',
    inboundTags: [],
    outboundTag: '',
    monitorTraffic: false,
    ...transferDefaults,
    trafficProbeTag: '',
  };
  if (!node) return defaults;
  return {
    ...defaults,
    ...(node as unknown as Partial<NodeFormValues>),
    id: node.id,
    scheme: node.scheme === 'http' ? 'http' : 'https',
    tlsVerifyMode: node.scheme === 'http' ? 'skip' : node.tlsVerifyMode || 'verify',
    inboundSyncMode: node.inboundSyncMode === 'selected' ? 'selected' : 'all',
    inboundTags: node.inboundTags ?? [],
    monitorTraffic: !!node.trafficCheckInterval,
    trafficProbeTag: node.trafficProbeTag ?? '',
    trafficCheckInterval: node.trafficCheckInterval || defaults.trafficCheckInterval,
    trafficFailureThreshold: node.trafficFailureThreshold || defaults.trafficFailureThreshold,
    apiToken: '',
    hasStoredToken: node.hasApiToken ?? false,
  };
}

function NodeTokenInput({ value, onChange, ...props }: ComponentProps<typeof Input.Password>) {
  const text = String(value ?? '');
  const restore = (input: HTMLInputElement) => {
    if (input.value !== text) input.value = text;
  };

  return (
    <Input.Password
      {...props}
      value={text}
      autoComplete="new-password"
      spellCheck={false}
      onFocus={(event) => restore(event.currentTarget)}
      onKeyDown={(event) => restore(event.currentTarget)}
      onPaste={(event) => restore(event.currentTarget)}
      onBeforeInput={(event) => restore(event.currentTarget)}
      onChange={(event) => {
        // Ignore autofill replacements and generic change events. Only explicit
        // input edits can change the credential held by the form.
        const inputType = (event.nativeEvent as InputEvent).inputType;
        if (
          inputType === 'insertText' ||
          inputType === 'insertFromPaste' ||
          inputType === 'insertCompositionText' ||
          inputType === 'insertFromComposition' ||
          inputType === 'historyUndo' ||
          inputType === 'historyRedo' ||
          inputType?.startsWith('delete')
        ) {
          onChange?.(event);
        } else {
          restore(event.currentTarget);
        }
      }}
    />
  );
}

export default function NodeFormModal(props: NodeFormModalProps) {
  if (!props.open) return null;
  return <NodeFormSession key={`${props.mode}:${props.node?.id ?? 0}`} {...props} />;
}

function NodeFormSession({
  open,
  mode,
  focusTransfer,
  node,
  testConnection,
  fetchFingerprint,
  fetchInbounds,
  save,
  onOpenChange,
}: NodeFormModalProps) {
  const { t } = useTranslation();
  const [initialValues] = useState(() => initialFormValues(mode === 'edit' ? node : null));
  const methods = useForm<NodeFormValues>({ defaultValues: initialValues });
  const [messageApi, messageContextHolder] = message.useMessage();
  const active = useRef(false);
  const transferLabel = useRef<HTMLSpanElement>(null);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
    };
  }, []);

  const [submitting, setSubmitting] = useState(false);
  const [testing, setTesting] = useState(false);
  const [fetchingPin, setFetchingPin] = useState(false);
  const [fetchingInbounds, setFetchingInbounds] = useState(false);
  const [inboundOptions, setInboundOptions] = useState<RemoteInboundOption[]>(() =>
    initialValues.inboundTags.map((tag) => ({ tag })),
  );
  const [testResult, setTestResult] = useState<ProbeResult | null>(null);
  const [replacingToken, setReplacingToken] = useState(false);
  const scheme = useWatch({ control: methods.control, name: 'scheme' }) ?? 'https';
  const tlsVerifyMode = useWatch({ control: methods.control, name: 'tlsVerifyMode' }) ?? 'verify';
  const inboundSyncMode = useWatch({ control: methods.control, name: 'inboundSyncMode' }) ?? 'all';
  const monitorTraffic = useWatch({ control: methods.control, name: 'monitorTraffic' });
  const { data: outboundGroups } = useOutboundTagGroups({ excludeBlackhole: true });

  const { data: supportedTags, isLoading: loadingTags } = useQuery({
    queryKey: keys.xray.config(),
    queryFn: fetchXrayConfig,
    staleTime: Infinity,
    enabled: monitorTraffic,
    select: probeTags,
  });
  const probeOptions = (outboundGroups?.outbounds ?? [])
    .filter((tag) => supportedTags?.has(tag))
    .map((tag) => ({ label: tag, value: tag }));

  useEffect(() => {
    if (
      !monitorTraffic ||
      !supportedTags ||
      !outboundGroups ||
      methods.getValues('trafficProbeTag')
    )
      return;
    const ip = literalIP(methods.getValues('address'));
    if (!ip) return;
    const matches = outboundGroups.outbounds.filter((tag) => supportedTags.get(tag) === ip);
    if (matches.length === 1) methods.setValue('trafficProbeTag', matches[0]);
  }, [monitorTraffic, supportedTags, outboundGroups, methods]);

  // Outbounds and balancers share one picker (like the panel-outbound selector);
  // when balancers exist they get a labeled group so it's clear the selection
  // routes through a balancer. Empty falls back to the placeholder ("Direct
  // connection") rather than a synthetic option, so it can't read as a second
  // "direct" next to a real freedom outbound.
  const outboundOptions = useMemo<
    (
      | { label: string; value: string }
      | { label: string; options: { label: string; value: string }[] }
    )[]
  >(() => {
    const outOpts = (outboundGroups?.outbounds ?? []).map((tag) => ({ label: tag, value: tag }));
    if (!outboundGroups?.balancers.length) return outOpts;
    return [
      { label: t('pages.xray.Outbounds'), options: outOpts },
      {
        label: t('pages.xray.Balancers'),
        options: outboundGroups.balancers.map((tag) => ({ label: tag, value: tag })),
      },
    ];
  }, [outboundGroups, t]);

  const title = useMemo(
    () => (mode === 'edit' ? t('pages.nodes.editNode') : t('pages.nodes.addNode')),
    [mode, t],
  );

  const editingWithToken = initialValues.hasStoredToken;
  const canEnterToken = !editingWithToken || replacingToken;

  function connectionPayload(values: NodeFormValues): Partial<NodeRecord> {
    const token = canEnterToken ? values.apiToken.trim() : '';
    const payload: Partial<NodeRecord> = {
      id: values.id || 0,
      name: values.name.trim(),
      remark: values.remark?.trim() || '',
      scheme: values.scheme,
      address: values.address.trim(),
      port: values.port,
      basePath: values.basePath.trim() || '/',
      enable: values.enable,
      allowPrivateAddress: values.allowPrivateAddress,
      tlsVerifyMode: values.tlsVerifyMode,
      pinnedCertSha256: values.tlsVerifyMode === 'pin' ? values.pinnedCertSha256.trim() : '',
      inboundSyncMode: values.inboundSyncMode,
      inboundTags: values.inboundSyncMode === 'selected' ? values.inboundTags : [],
      outboundTag: values.outboundTag || '',
    };
    if (token) payload.apiToken = token;
    return payload;
  }

  async function onTest() {
    if (!(await methods.trigger(['name', 'address', 'port']))) return;
    setTesting(true);
    setTestResult(null);
    try {
      const payload = connectionPayload(methods.getValues());
      const msg = await testConnection(payload);
      if (msg?.success && msg.obj) {
        setTestResult(msg.obj);
      } else {
        setTestResult({ status: 'offline', error: msg?.msg || 'unknown error' });
      }
    } finally {
      setTesting(false);
    }
  }

  async function onFetchPin() {
    if (!(await methods.trigger(['name', 'address', 'port']))) return;
    setFetchingPin(true);
    try {
      const payload = connectionPayload(methods.getValues());
      const msg = await fetchFingerprint(payload);
      if (msg?.success && msg.obj) {
        methods.setValue('pinnedCertSha256', msg.obj);
        messageApi.success(t('pages.nodes.pinFetched'));
      } else {
        messageApi.error(msg?.msg || t('pages.nodes.pinFetchFailed'));
      }
    } finally {
      setFetchingPin(false);
    }
  }

  async function onFetchInbounds() {
    if (!(await methods.trigger(['name', 'address', 'port', 'apiToken']))) return;
    setFetchingInbounds(true);
    try {
      const msg = await fetchInbounds(connectionPayload(methods.getValues()));
      if (msg?.success && Array.isArray(msg.obj)) {
        setInboundOptions(msg.obj);
        messageApi.success(t('pages.nodes.inboundsLoaded', { count: msg.obj.length }));
      } else {
        messageApi.error(msg?.msg || t('pages.nodes.inboundsLoadFailed'));
      }
    } finally {
      setFetchingInbounds(false);
    }
  }

  async function onFinish(values: NodeFormValues) {
    const result = NodeFormSchema.safeParse(values);
    if (!result.success) {
      messageApi.error(t(result.error.issues[0]?.message ?? 'pages.nodes.toasts.fillRequired'));
      return;
    }
    setSubmitting(true);
    try {
      const payload = connectionPayload(result.data);
      const test = await testConnection(payload);
      if (!active.current) return;
      const probe = test?.success ? test.obj : null;
      if (!probe || probe.status !== 'online') {
        setTestResult(
          probe ?? { status: 'offline', error: test?.msg || t('pages.nodes.connectionFailed') },
        );
        return;
      }
      setTestResult(probe);
      const { monitorTraffic, trafficCheckInterval, trafficProbeTag, trafficFailureThreshold } =
        result.data;
      const msg = await save({
        ...payload,
        trafficCheckInterval: monitorTraffic ? trafficCheckInterval : 0,
        ...(monitorTraffic && { trafficProbeTag, trafficFailureThreshold }),
      });
      if (msg?.success && active.current) {
        onOpenChange(false);
      }
    } finally {
      setSubmitting(false);
    }
  }

  function close() {
    if (!submitting) onOpenChange(false);
  }

  return (
    <>
      {messageContextHolder}
      <Modal
        open={open}
        title={
          focusTransfer ? (
            <>
              {title} · <bdi>{node?.name}</bdi>
            </>
          ) : (
            title
          )
        }
        centered={focusTransfer}
        styles={
          focusTransfer
            ? { body: { maxHeight: '65dvh', overflowY: 'auto', paddingInlineEnd: 8 } }
            : undefined
        }
        afterOpenChange={(visible) => {
          if (visible && focusTransfer) transferLabel.current?.scrollIntoView?.({ block: 'start' });
        }}
        confirmLoading={submitting}
        okText={t('save')}
        cancelText={t('cancel')}
        mask={{ closable: false }}
        width="640px"
        onOk={() => void methods.handleSubmit(onFinish)()}
        onCancel={close}
      >
        <FormProvider {...methods}>
          <Form layout="vertical">
            <Row gutter={16}>
              <Col xs={24} md={12}>
                <FormField
                  label={t('pages.nodes.name')}
                  name="name"
                  rules={{ validate: rhfZodValidate(NodeFormSchema.shape.name) }}
                >
                  <Input placeholder={t('pages.nodes.namePlaceholder')} />
                </FormField>
              </Col>
              <Col xs={24} md={12}>
                <FormField label={t('pages.nodes.remark')} name="remark">
                  <Input />
                </FormField>
              </Col>
            </Row>

            <Row gutter={16}>
              <Col xs={24} md={6}>
                <FormField
                  label={t('pages.nodes.scheme')}
                  name="scheme"
                  onAfterChange={(value) => {
                    if (value === 'http') methods.setValue('tlsVerifyMode', 'skip');
                  }}
                >
                  <Select
                    options={[
                      { value: 'https', label: 'https' },
                      { value: 'http', label: 'http' },
                    ]}
                  />
                </FormField>
              </Col>
              <Col xs={24} md={12}>
                <FormField
                  label={t('pages.nodes.address')}
                  name="address"
                  rules={{ validate: rhfZodValidate(NodeFormSchema.shape.address) }}
                >
                  <Input placeholder={t('pages.nodes.addressPlaceholder')} />
                </FormField>
              </Col>
              <Col xs={24} md={6}>
                <FormField
                  label={t('pages.nodes.port')}
                  name="port"
                  rules={{ validate: rhfZodValidate(NodeFormSchema.shape.port) }}
                >
                  <InputNumber min={1} max={65535} style={{ width: '100%' }} />
                </FormField>
              </Col>
            </Row>

            <Row gutter={16}>
              <Col xs={24} md={12}>
                <FormField label={t('pages.nodes.basePath')} name="basePath">
                  <Input placeholder="/" />
                </FormField>
              </Col>
              <Col xs={24} md={12}>
                <FormField label={t('pages.nodes.enable')} name="enable" valueProp="checked">
                  <Switch />
                </FormField>
              </Col>
            </Row>

            <FormField
              label={t('pages.nodes.allowPrivateAddress')}
              name="allowPrivateAddress"
              valueProp="checked"
              tooltip={t('pages.nodes.allowPrivateAddressHint')}
            >
              <Switch />
            </FormField>

            <FormField
              label={t('pages.nodes.tlsVerifyMode')}
              name="tlsVerifyMode"
              tooltip={t('pages.nodes.tlsVerifyModeHint')}
            >
              <Select
                disabled={scheme === 'http'}
                options={[
                  { value: 'verify', label: t('pages.nodes.tlsVerify') },
                  { value: 'pin', label: t('pages.nodes.tlsPin') },
                  { value: 'skip', label: t('pages.nodes.tlsSkip') },
                  { value: 'mtls', label: t('pages.nodes.tlsMtls') },
                ]}
              />
            </FormField>

            {tlsVerifyMode === 'skip' && (
              <Alert
                type="warning"
                showIcon
                style={{ marginBottom: 16 }}
                title={t('pages.nodes.tlsSkipWarning')}
              />
            )}

            {tlsVerifyMode === 'mtls' && (
              <Alert
                type="info"
                showIcon
                style={{ marginBottom: 16 }}
                title={t('pages.nodes.mtlsFormHint')}
              />
            )}

            {tlsVerifyMode === 'pin' && (
              <FormField
                label={t('pages.nodes.pinnedCert')}
                name="pinnedCertSha256"
                tooltip={t('pages.nodes.pinnedCertHint')}
              >
                <Input.Search
                  placeholder={t('pages.nodes.pinnedCertPlaceholder')}
                  enterButton={t('pages.nodes.fetchPin')}
                  loading={fetchingPin}
                  onSearch={onFetchPin}
                />
              </FormField>
            )}

            {editingWithToken && (
              <Form.Item extra={t('pages.nodes.apiTokenKeepHint')}>
                <Checkbox
                  checked={replacingToken}
                  onChange={(event) => {
                    methods.setValue('apiToken', '');
                    setReplacingToken(event.target.checked);
                    setTestResult(null);
                  }}
                >
                  {t('pages.nodes.apiTokenReplace')}
                </Checkbox>
              </Form.Item>
            )}
            {canEnterToken && (
              <FormField
                label={t('pages.nodes.apiToken')}
                name="apiToken"
                rules={{ validate: rhfZodValidate(NodeFormSchema.shape.apiToken) }}
                tooltip={t('pages.nodes.apiTokenHint')}
              >
                <NodeTokenInput placeholder={t('pages.nodes.apiTokenPlaceholder')} />
              </FormField>
            )}

            <FormField
              label={t('pages.nodes.outboundTag')}
              name="outboundTag"
              tooltip={t('pages.nodes.outboundTagHint')}
              transform={{ input: (v) => (v as string) || undefined }}
            >
              <Select
                allowClear
                showSearch
                placeholder={t('pages.nodes.outboundTagPlaceholder')}
                options={outboundOptions}
              />
            </FormField>

            <FormField
              label={t('pages.nodes.inboundSyncMode')}
              name="inboundSyncMode"
              tooltip={t('pages.nodes.inboundSyncModeHint')}
            >
              <Select
                options={[
                  { value: 'all', label: t('pages.nodes.allInbounds') },
                  { value: 'selected', label: t('pages.nodes.selectedInbounds') },
                ]}
              />
            </FormField>

            {inboundSyncMode === 'selected' && (
              <FormField
                label={t('pages.nodes.inboundTags')}
                name="inboundTags"
                tooltip={t('pages.nodes.inboundTagsHint')}
              >
                <Select
                  mode="multiple"
                  tagRender={selectTagRender}
                  allowClear
                  loading={fetchingInbounds}
                  placeholder={t('pages.nodes.inboundTagsPlaceholder')}
                  popupRender={(menu) => (
                    <>
                      <Button
                        type="text"
                        block
                        loading={fetchingInbounds}
                        onClick={onFetchInbounds}
                      >
                        {t('pages.nodes.loadInbounds')}
                      </Button>
                      {menu}
                    </>
                  )}
                  options={inboundOptions.map((inbound) => ({
                    value: inbound.tag,
                    label: `${inbound.remark || inbound.tag}${inbound.protocol ? ` (${inbound.protocol}:${inbound.port || 0})` : ''}`,
                  }))}
                />
              </FormField>
            )}

            <FormField
              name="monitorTraffic"
              label={<span ref={transferLabel}>{t('pages.nodes.trafficMonitor.enable')}</span>}
              valueProp="checked"
              extra={monitorTraffic && t('pages.nodes.trafficMonitor.hint')}
              onAfterChange={(enabled) => {
                if (!enabled) {
                  methods.resetField('trafficCheckInterval');
                  methods.clearErrors('trafficProbeTag');
                  methods.resetField('trafficFailureThreshold');
                }
              }}
            >
              <Switch />
            </FormField>
            {monitorTraffic && (
              <>
                <FormField
                  label={t('pages.nodes.trafficMonitor.probeTag')}
                  name="trafficProbeTag"
                  required
                  transform={{ input: (v) => v || undefined }}
                  rules={{
                    validate: (tag) =>
                      probeOptions.some((option) => option.value === tag) ||
                      'pages.nodes.trafficMonitor.invalidTag',
                  }}
                >
                  <Select showSearch loading={loadingTags} options={probeOptions} />
                </FormField>
                <Row gutter={16}>
                  <Col xs={24} md={12}>
                    <FormField
                      label={t('pages.nodes.trafficMonitor.interval')}
                      name="trafficCheckInterval"
                      rules={{
                        validate: rhfZodValidate(NodeFormSchema.shape.trafficCheckInterval),
                      }}
                    >
                      <InputNumber min={60} max={3600} precision={0} style={{ width: '100%' }} />
                    </FormField>
                  </Col>
                  <Col xs={24} md={12}>
                    <FormField
                      label={t('pages.nodes.trafficMonitor.threshold')}
                      name="trafficFailureThreshold"
                      rules={{
                        validate: rhfZodValidate(NodeFormSchema.shape.trafficFailureThreshold),
                      }}
                    >
                      <InputNumber min={1} max={10} precision={0} style={{ width: '100%' }} />
                    </FormField>
                  </Col>
                </Row>
              </>
            )}

            <div className="test-row">
              <Button type="default" loading={testing} onClick={onTest}>
                {t('pages.nodes.testConnection')}
              </Button>
              {testResult && (
                <div className="test-result">
                  {testResult.status === 'online' ? (
                    <Alert
                      type="success"
                      showIcon
                      title={t('pages.nodes.connectionOk', { ms: testResult.latencyMs })}
                      description={
                        testResult.xrayVersion ? `Xray ${testResult.xrayVersion}` : undefined
                      }
                    />
                  ) : (
                    <Alert
                      type="error"
                      showIcon
                      title={t('pages.nodes.connectionFailed')}
                      description={testResult.error}
                    />
                  )}
                </div>
              )}
            </div>
          </Form>
        </FormProvider>
      </Modal>
    </>
  );
}
