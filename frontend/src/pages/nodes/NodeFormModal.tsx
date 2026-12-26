import { useEffect, useMemo, useRef, useState } from 'react';
import type { ComponentProps } from 'react';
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
import { useQueryClient } from '@tanstack/react-query';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { selectTagRender } from '@/components/form';
import { keys } from '@/api/queryKeys';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import type { RemoteInboundOption } from '@/api/queries/useNodeMutations';
import { NodeScopedInboundImportResultSchema } from '@/generated/zod';
import { HttpUtil, type Msg } from '@/utils';
import { NodeFormSchema, type NodeFormValues, type ProbeResult } from '@/schemas/node';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { useOutboundTagGroups } from '@/api/queries/useOutboundTags';
import './NodeFormModal.css';

type Mode = 'add' | 'edit';
const EMPTY_TAGS: string[] = [];

interface NodeFormModalProps {
  open: boolean;
  mode: Mode;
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
  const [importingTag, setImportingTag] = useState<string | null>(null);
  const [importOutcome, setImportOutcome] = useState<{
    outcome: 'imported' | 'already_present' | 'deferred' | 'conflict' | 'error';
    tag: string;
    reason?: string;
    clientCount?: number;
  } | null>(null);
  const [inboundOptions, setInboundOptions] = useState<RemoteInboundOption[]>(() =>
    initialValues.inboundTags.map((tag) => ({ tag })),
  );
  const [testResult, setTestResult] = useState<ProbeResult | null>(null);
  const [replacingToken, setReplacingToken] = useState(false);
  const queryClient = useQueryClient();
  const scheme = useWatch({ control: methods.control, name: 'scheme' }) ?? 'https';
  const tlsVerifyMode = useWatch({ control: methods.control, name: 'tlsVerifyMode' }) ?? 'verify';
  const inboundSyncMode = useWatch({ control: methods.control, name: 'inboundSyncMode' }) ?? 'all';
  const selectedInboundTags =
    useWatch({ control: methods.control, name: 'inboundTags' }) ?? EMPTY_TAGS;
  const { data: outboundGroups } = useOutboundTagGroups({ excludeBlackhole: true });

  const savedInboundTagSet = useMemo(
    () => new Set(initialValues.inboundTags),
    [initialValues.inboundTags],
  );
  const importableInbounds = useMemo(
    () =>
      inboundOptions.filter(
        (opt): opt is RemoteInboundOption & { id: number } =>
          typeof opt.id === 'number' &&
          opt.id > 0 &&
          savedInboundTagSet.has(opt.tag) &&
          selectedInboundTags.includes(opt.tag),
      ),
    [inboundOptions, savedInboundTagSet, selectedInboundTags],
  );
  const hasUnsavedSelectedTags = useMemo(
    () => selectedInboundTags.some((tag) => !savedInboundTagSet.has(tag)),
    [savedInboundTagSet, selectedInboundTags],
  );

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

  function buildPayload(values: NodeFormValues): Partial<NodeRecord> {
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
      const payload = buildPayload(methods.getValues());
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
      const payload = buildPayload(methods.getValues());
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
      const msg = await fetchInbounds(buildPayload(methods.getValues()));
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

  async function onImportSelectedInbound(option: RemoteInboundOption & { id: number }) {
    if (mode !== 'edit' || !node?.id || node.id <= 0) return;
    setImportingTag(option.tag);
    setImportOutcome(null);
    try {
      const msg = await HttpUtil.post(
        `/panel/api/nodes/importSelectedInbound/${node.id}`,
        { remoteInboundId: option.id, tag: option.tag },
        { headers: { 'Content-Type': 'application/json' }, silent: true },
      );
      if (!active.current) return;
      if (!msg.success || msg.obj == null) {
        setImportOutcome({ outcome: 'error', tag: option.tag });
        return;
      }
      const parsed = NodeScopedInboundImportResultSchema.safeParse(msg.obj);
      if (!parsed.success) {
        setImportOutcome({ outcome: 'error', tag: option.tag });
        return;
      }
      const outcome = parsed.data.outcome;
      if (
        outcome !== 'imported' &&
        outcome !== 'already_present' &&
        outcome !== 'deferred' &&
        outcome !== 'conflict'
      ) {
        setImportOutcome({ outcome: 'error', tag: option.tag });
        return;
      }
      setImportOutcome({
        outcome,
        tag: parsed.data.tag,
        reason: parsed.data.reason,
        clientCount: parsed.data.clientCount,
      });
      if (outcome === 'imported') {
        void Promise.all([
          queryClient.invalidateQueries({ queryKey: keys.inbounds.root() }),
          queryClient.invalidateQueries({ queryKey: keys.nodes.root() }),
          queryClient.invalidateQueries({ queryKey: keys.clients.root() }),
        ]);
      }
    } catch {
      if (active.current) {
        setImportOutcome({ outcome: 'error', tag: option.tag });
      }
    } finally {
      if (active.current) {
        setImportingTag(null);
      }
    }
  }

  function renderImportOutcomeAlert() {
    if (!importOutcome) return null;
    const reasonText = importOutcome.reason
      ? t(`pages.nodes.scopedImport.reasons.${importOutcome.reason}`, {
          defaultValue: t('pages.nodes.scopedImport.reasons.unknownReason'),
        })
      : t('pages.nodes.scopedImport.reasons.unknownReason');
    switch (importOutcome.outcome) {
      case 'imported':
        return (
          <Alert
            type="success"
            showIcon
            title={t('pages.nodes.scopedImport.outcomes.imported', {
              tag: importOutcome.tag,
              count: importOutcome.clientCount ?? 0,
            })}
          />
        );
      case 'already_present':
        return (
          <Alert
            type="info"
            showIcon
            title={t('pages.nodes.scopedImport.outcomes.alreadyPresent', {
              tag: importOutcome.tag,
            })}
          />
        );
      case 'deferred':
        return (
          <Alert
            type="warning"
            showIcon
            title={t('pages.nodes.scopedImport.outcomes.deferred', {
              tag: importOutcome.tag,
              reason: reasonText,
            })}
          />
        );
      case 'conflict':
        return (
          <Alert
            type="error"
            showIcon
            title={t('pages.nodes.scopedImport.outcomes.conflict', {
              tag: importOutcome.tag,
              reason: reasonText,
            })}
          />
        );
      default:
        return (
          <Alert
            type="error"
            showIcon
            title={t('pages.nodes.scopedImport.outcomes.requestFailed', {
              tag: importOutcome.tag,
            })}
          />
        );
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
      const payload = buildPayload(result.data);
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
      const msg = await save(payload);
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
        title={title}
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
              <>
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

                {mode === 'edit' && node && node.id > 0 && initialValues.inboundTags.length > 0 && (
                  <div className="scoped-import-box">
                    <div className="scoped-import-header">
                      <span>{t('pages.nodes.scopedImport.sectionTitle')}</span>
                      <Button
                        size="small"
                        type="link"
                        loading={fetchingInbounds}
                        onClick={onFetchInbounds}
                      >
                        {t('pages.nodes.loadInbounds')}
                      </Button>
                    </div>
                    <div className="hint">{t('pages.nodes.scopedImport.sectionHint')}</div>
                    {hasUnsavedSelectedTags && (
                      <div className="hint">{t('pages.nodes.scopedImport.unsavedHint')}</div>
                    )}
                    {importableInbounds.length === 0 ? (
                      <div className="hint">{t('pages.nodes.scopedImport.loadFirstHint')}</div>
                    ) : (
                      <div className="scoped-import-list">
                        {importableInbounds.map((opt) => (
                          <div key={`${opt.id}:${opt.tag}`} className="scoped-import-row">
                            <span className="scoped-import-label">
                              <bdi>{opt.remark || opt.tag}</bdi>
                              <code className="scoped-import-tag">
                                <bdi>{opt.tag}</bdi>
                              </code>
                              {opt.protocol ? (
                                <span className="scoped-import-meta">
                                  ({opt.protocol}:{opt.port || 0})
                                </span>
                              ) : null}
                            </span>
                            <Button
                              size="small"
                              loading={importingTag === opt.tag}
                              disabled={
                                submitting || (importingTag !== null && importingTag !== opt.tag)
                              }
                              onClick={() => void onImportSelectedInbound(opt)}
                            >
                              {t('pages.nodes.scopedImport.importNow')}
                            </Button>
                          </div>
                        ))}
                      </div>
                    )}
                    {renderImportOutcomeAlert()}
                  </div>
                )}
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
