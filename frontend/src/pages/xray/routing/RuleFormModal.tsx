import { outboundTagOptions } from '@/lib/xray/outbound-tag-options';
import type { OutboundAvailability } from '@/lib/xray/outbound-availability';
import { useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  AutoComplete,
  Button,
  Form,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Switch,
} from 'antd';
import { PlusOutlined, MinusOutlined } from '@ant-design/icons';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { GoRegexInput, HeaderMapEditor, selectTagRender, validateGoRegex } from '@/components/form';
import { InputAddon } from '@/components/ui';
import { GeoTokenInput } from '@/components/geodata';
import { FormField } from '@/components/form/rhf';
import { useClientOptions } from '@/api/queries/useClientOptions';
import { useInboundOptions } from '@/api/queries/useInboundOptions';
import { RuleFormSchema, type RuleFormValues } from '@/schemas/xray';
import {
  arrJoin,
  buildRemarkByTag,
  csv,
  formatInboundTag,
  isApiRule,
  resolveEffectiveRuleDomain,
  resolveEffectiveRuleSource,
  splitMatcherCsv,
  toMatcherEntries,
} from './helpers';
import { findRuleProblems } from './ruleChecks';

export interface RoutingRule {
  enabled?: boolean;
  comment?: string;
  type?: string;
  domain?: string | string[] | null;
  domains?: string | string[] | null;
  ip?: string | string[] | null;
  port?: string | number;
  sourcePort?: string | number;
  vlessRoute?: string | number;
  network?: string | string[];
  sourceIP?: string | string[] | null;
  source?: string | string[] | null;
  user?: string | string[];
  inboundTag?: string | string[];
  protocol?: string | string[];
  attrs?: Record<string, string>;
  localIP?: string | string[] | null;
  localPort?: string | number;
  process?: string | string[];
  localOS?: string | string[];
  ruleTag?: string;
  webhook?: { url?: string; deduplication?: number; headers?: Record<string, string> } | null;
  outboundTag?: string;
  balancerTag?: string;
  [key: string]: unknown;
}

interface RuleFormModalProps {
  open: boolean;
  rule: RoutingRule | null;
  inboundTags: string[];
  outboundTags: string[];
  balancerTags: string[];
  availability?: OutboundAvailability;
  // A rule shared with nodes: no inbound tags, and targets are typed because they live on the nodes.
  shared?: boolean;
  // Tags of the other rules: the core refuses a config in which two rules share one.
  takenRuleTags?: string[];
  onClose: () => void;
  onConfirm: (rule: Record<string, unknown>) => void;
}

const initialForm = (): RuleFormValues => ({
  enabled: true,
  comment: '',
  domain: '',
  ip: '',
  port: '',
  sourcePort: '',
  vlessRoute: '',
  network: '',
  sourceIP: '',
  user: '',
  inboundTag: [],
  protocol: [],
  attrs: [],
  localIP: '',
  localPort: '',
  process: [],
  localOS: [],
  outboundTag: '',
  balancerTag: '',
  ruleTag: '',
  webhookUrl: '',
  webhookDeduplication: null,
  webhookHeaders: {},
});

const NETWORKS = ['', 'tcp', 'udp', 'tcp,udp'];
const PROTOCOLS = ['http', 'tls', 'bittorrent', 'quic'];
const OPERATING_SYSTEMS = ['linux', 'windows', 'darwin', 'freebsd', 'openbsd', 'android'];
const PROCESS_SUGGESTIONS = ['self/', 'xray/'];

type MatcherArrayField = 'domain' | 'ip' | 'sourceIP' | 'localIP' | 'user';
type MatcherSnapshot = Record<
  MatcherArrayField,
  { raw: unknown; display: string; entries: string[]; lossy: boolean }
>;

const COMPLEX_MATCHER_EDIT_ERROR =
  'This matcher contains commas or spacing that cannot be safely edited here; clear it or use Advanced JSON.';
const EMPTY_MATCHER_EDIT_ERROR =
  'This matcher contains an empty entry that cannot be safely edited here; use Advanced JSON.';

function arraysEqual(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

function snapshotMatcher(raw: unknown, splitFn: (value?: string) => string[]) {
  const display = arrJoin(raw) ?? '';
  const entries = toMatcherEntries(raw);
  const lossy = raw != null && !arraysEqual(splitFn(display), entries);
  return { raw, display, entries, lossy };
}

function webhookToWire(values: RuleFormValues, stored: RoutingRule['webhook']) {
  const url = values.webhookUrl.trim();
  if (!url) return undefined;
  const webhook: Record<string, unknown> = { ...stored, url };
  if (values.webhookDeduplication) webhook.deduplication = values.webhookDeduplication;
  else delete webhook.deduplication;
  if (Object.keys(values.webhookHeaders).length > 0) webhook.headers = values.webhookHeaders;
  else delete webhook.headers;
  return webhook;
}

function RoutingUserField({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const [pickerOpen, setPickerOpen] = useState(false);
  const [search, setSearch] = useState('');
  const { data, isFetching, isError } = useClientOptions(
    active && pickerOpen ? search.trim() : null,
  );
  const user = useWatch<RuleFormValues, 'user'>({ name: 'user' }) ?? '';
  const selectedUsers = useMemo(() => csv(user), [user]);
  const options = useMemo(
    () =>
      [...new Set([...(data ?? []), ...selectedUsers])].map((email) => ({
        value: email,
        label: email,
      })),
    [data, selectedUsers],
  );
  const status = isFetching
    ? t('loading')
    : isError
      ? t('pages.xray.ruleForm.userLoadError')
      : !data?.length
        ? t('pages.xray.ruleForm.userEmpty')
        : undefined;
  const showStatusInMenu = Boolean(search || options.length);

  return (
    <FormField
      name="user"
      label={t('pages.xray.ruleForm.user')}
      tooltip={t('pages.xray.rules.useComma')}
      transform={{
        input: (value) => csv(typeof value === 'string' ? value : ''),
        output: (value) => (Array.isArray(value) ? value.join(',') : ''),
      }}
      onAfterChange={() => setSearch('')}
    >
      <Select
        mode="tags"
        tagRender={selectTagRender}
        tokenSeparators={[',']}
        allowClear
        loading={isFetching}
        placeholder={t('pages.xray.ruleForm.userPlaceholder')}
        open={active && pickerOpen}
        onOpenChange={(next) => {
          setPickerOpen(next);
          if (!next) setSearch('');
        }}
        showSearch={{ searchValue: search, onSearch: setSearch, filterOption: false }}
        notFoundContent={<span role="status">{status}</span>}
        popupRender={(menu) => (
          <>
            {menu}
            {showStatusInMenu && status && (
              <div role="status" className="px-8 py-4">
                {status}
              </div>
            )}
          </>
        )}
        options={options}
      />
    </FormField>
  );
}

export default function RuleFormModal({
  open,
  rule,
  inboundTags,
  outboundTags,
  availability,
  balancerTags,
  shared,
  takenRuleTags = [],
  onClose,
  onConfirm,
}: RuleFormModalProps) {
  const { t } = useTranslation();
  const methods = useForm<RuleFormValues>({ defaultValues: initialForm() });
  const isEdit = rule != null;
  const initialMatchersRef = useRef<MatcherSnapshot | null>(null);
  const [formError, setFormError] = useState('');
  const [attrErrors, setAttrErrors] = useState<string[]>([]);
  const [checkingAttrs, setCheckingAttrs] = useState(false);

  const openRule = open ? rule : undefined;
  const [checkedRule, setCheckedRule] = useState<typeof openRule>(undefined);
  if (openRule !== checkedRule) {
    setCheckedRule(openRule);
    setFormError('');
    setAttrErrors([]);
  }

  const { data: inboundOptions } = useInboundOptions();
  const remarkByTag = useMemo(() => buildRemarkByTag(inboundOptions || []), [inboundOptions]);

  useEffect(() => {
    if (!open) return;
    if (rule) {
      const domainRaw = resolveEffectiveRuleDomain(rule);
      const sourceRaw = resolveEffectiveRuleSource(rule);
      const domainDisplay = arrJoin(domainRaw) ?? '';
      const ipDisplay = arrJoin(rule.ip) ?? '';
      const sourceIPDisplay = arrJoin(sourceRaw) ?? '';
      const userDisplay = arrJoin(rule.user) ?? '';
      initialMatchersRef.current = {
        domain: snapshotMatcher(domainRaw, splitMatcherCsv),
        ip: snapshotMatcher(rule.ip, splitMatcherCsv),
        sourceIP: snapshotMatcher(sourceRaw, splitMatcherCsv),
        localIP: snapshotMatcher(rule.localIP, splitMatcherCsv),
        user: snapshotMatcher(rule.user, csv),
      };
      methods.clearErrors();
      methods.reset({
        enabled: rule.enabled !== false,
        comment: rule.comment || '',
        domain: domainDisplay,
        ip: ipDisplay,
        port: rule.port != null && rule.port !== '' ? String(rule.port) : '',
        sourcePort:
          rule.sourcePort != null && rule.sourcePort !== '' ? String(rule.sourcePort) : '',
        vlessRoute:
          rule.vlessRoute != null && rule.vlessRoute !== '' ? String(rule.vlessRoute) : '',
        network: arrJoin(rule.network) ?? '',
        sourceIP: sourceIPDisplay,
        user: userDisplay,
        inboundTag: toMatcherEntries(rule.inboundTag),
        protocol: toMatcherEntries(rule.protocol),
        attrs: rule.attrs ? Object.entries(rule.attrs) : [],
        localIP: arrJoin(rule.localIP) ?? '',
        localPort: rule.localPort != null ? String(rule.localPort) : '',
        process: toMatcherEntries(rule.process),
        localOS: toMatcherEntries(rule.localOS),
        outboundTag: rule.outboundTag || '',
        balancerTag: rule.balancerTag || '',
        ruleTag: rule.ruleTag || '',
        webhookUrl: rule.webhook?.url || '',
        webhookDeduplication: rule.webhook?.deduplication ?? null,
        webhookHeaders: rule.webhook?.headers ?? {},
      });
    } else {
      initialMatchersRef.current = null;
      methods.clearErrors();
      methods.reset(initialForm());
    }
  }, [open, rule, methods]);

  const attrs = useWatch({ control: methods.control, name: 'attrs' }) ?? [];
  const webhookUrl = useWatch({ control: methods.control, name: 'webhookUrl' }) ?? '';

  function setAttrs(next: [string, string][]) {
    setAttrErrors([]);
    methods.setValue('attrs', next);
  }

  function resolveSubmittedMatcher(
    field: MatcherArrayField,
    current: string,
  ): { ok: true; value: unknown; preserveRaw?: boolean } | { ok: false } {
    const snap = initialMatchersRef.current?.[field];
    if (snap && current === snap.display) {
      methods.clearErrors(field);
      if (snap.raw == null) {
        return { ok: true, value: undefined };
      }
      if (typeof snap.raw === 'string') {
        return { ok: true, value: snap.raw, preserveRaw: true };
      }
      if (Array.isArray(snap.raw) && snap.raw.length === 0) {
        return { ok: true, value: [] };
      }
      return { ok: true, value: [...snap.entries], preserveRaw: true };
    }
    if (snap?.lossy) {
      if (snap.display !== '' && current.trim() === '') {
        methods.clearErrors(field);
        return { ok: true, value: [] };
      }
      methods.setError(field, {
        type: 'manual',
        message: snap.display === '' ? EMPTY_MATCHER_EDIT_ERROR : COMPLEX_MATCHER_EDIT_ERROR,
      });
      return { ok: false };
    }
    if (current.trim() === '') {
      methods.clearErrors(field);
      return { ok: true, value: [] };
    }
    methods.clearErrors(field);
    return { ok: true, value: field === 'user' ? csv(current) : splitMatcherCsv(current) };
  }

  async function submit() {
    methods.clearErrors();
    setFormError('');
    const validated = RuleFormSchema.safeParse(methods.getValues());
    if (!validated.success) {
      const [issue] = validated.error.issues;
      setFormError(`${issue.path.join('.')}: ${issue.message}`);
      return;
    }
    const v = validated.data;
    const domainRes = resolveSubmittedMatcher('domain', v.domain);
    const ipRes = resolveSubmittedMatcher('ip', v.ip);
    const sourceIPRes = resolveSubmittedMatcher('sourceIP', v.sourceIP);
    const localIPRes = resolveSubmittedMatcher('localIP', v.localIP);
    const userRes = resolveSubmittedMatcher('user', v.user);
    if (!domainRes.ok || !ipRes.ok || !sourceIPRes.ok || !localIPRes.ok || !userRes.ok) return;
    const built: Record<string, unknown> = {
      type: 'field',
      enabled: v.enabled,
      comment: v.comment,
      domain: domainRes.value,
      ip: ipRes.value,
      port: v.port,
      sourcePort: v.sourcePort,
      vlessRoute: v.vlessRoute,
      network: v.network,
      sourceIP: sourceIPRes.value,
      user: userRes.value,
      inboundTag: v.inboundTag,
      protocol: v.protocol,
      attrs: Object.fromEntries(v.attrs.filter(([k]) => k)),
      localIP: localIPRes.value,
      localPort: v.localPort,
      process: v.process,
      localOS: v.localOS,
      outboundTag: v.outboundTag === '' ? undefined : v.outboundTag,
      balancerTag: v.balancerTag === '' ? undefined : v.balancerTag,
      ruleTag: v.ruleTag.trim(),
      webhook: webhookToWire(v, rule?.webhook),
    };
    const preservedEmptyStringMatchers = new Set<string>();
    if (domainRes.preserveRaw && domainRes.value === '') preservedEmptyStringMatchers.add('domain');
    if (ipRes.preserveRaw && ipRes.value === '') preservedEmptyStringMatchers.add('ip');
    if (sourceIPRes.preserveRaw && sourceIPRes.value === '') {
      preservedEmptyStringMatchers.add('sourceIP');
    }
    if (localIPRes.preserveRaw && localIPRes.value === '') {
      preservedEmptyStringMatchers.add('localIP');
    }
    if (userRes.preserveRaw && userRes.value === '') preservedEmptyStringMatchers.add('user');
    const managedKeys = new Set([...Object.keys(built), 'source', 'domains']);
    const out: Record<string, unknown> = {};
    if (rule) {
      for (const [key, value] of Object.entries(rule)) {
        if (!managedKeys.has(key) && value !== undefined) out[key] = value;
      }
    }
    for (const [k, v] of Object.entries(built)) {
      if (v == null) continue;
      if (Array.isArray(v) && v.length === 0) continue;
      if (typeof v === 'object' && !Array.isArray(v) && Object.keys(v).length === 0) continue;
      if (v === '' && !preservedEmptyStringMatchers.has(k)) continue;
      out[k] = v;
    }
    // A rule that is switched off never reaches the core, so it may stay unfinished.
    if (v.enabled) {
      const problems = findRuleProblems(v, out, {
        storedRuleTag: rule?.ruleTag ?? '',
        takenRuleTags,
      });
      problems.forEach(({ field, message }, i) => {
        if (field === 'conditions') setFormError(t(message));
        else methods.setError(field, { type: 'manual', message }, { shouldFocus: i === 0 });
      });
      if (problems.length > 0) return;
      if (v.attrs.length > 0) {
        // Until the panel answers the dialog takes no second confirm and does not close.
        setCheckingAttrs(true);
        const errors = await Promise.all(
          v.attrs.map(([name, pattern]) => (name ? validateGoRegex(pattern) : '')),
        );
        setCheckingAttrs(false);
        setAttrErrors(errors);
        if (errors.some(Boolean)) return;
      }
    }
    onConfirm(out);
  }

  const title = isEdit
    ? `${t('edit')} ${t('pages.xray.Routings')}`
    : `+ ${t('pages.xray.Routings')}`;
  const okText = isEdit ? t('pages.clients.submitEdit') : t('create');

  return (
    <Modal
      open={open}
      title={title}
      okText={okText}
      cancelText={t('close')}
      mask={{ closable: false }}
      width={640}
      confirmLoading={checkingAttrs}
      onOk={submit}
      onCancel={onClose}
    >
      <FormProvider {...methods}>
        <Form
          className="compact-form"
          colon={false}
          labelCol={{ md: { span: 8 } }}
          wrapperCol={{ md: { span: 14 } }}
        >
          <FormField name="enabled" label={t('enable')} valueProp="checked">
            <Switch disabled={isApiRule(rule ?? {})} />
          </FormField>

          <FormField name="comment" label={t('comment')}>
            <Input maxLength={200} showCount placeholder={t('comment')} />
          </FormField>

          <FormField
            name="ruleTag"
            label={t('pages.xray.ruleForm.ruleTag')}
            tooltip={t('pages.xray.ruleForm.ruleTagDesc')}
          >
            <Input />
          </FormField>

          <FormField
            name="sourceIP"
            label={t('pages.xray.ruleForm.sourceIps')}
            tooltip={t('pages.xray.rules.useComma')}
          >
            <GeoTokenInput kind="ip" placeholder="0.0.0.0/8, fc00::/7, geoip:ir" />
          </FormField>

          <FormField
            name="sourcePort"
            label={t('pages.xray.ruleForm.sourcePort')}
            tooltip={t('pages.xray.rules.useComma')}
          >
            <Input placeholder="53,443,1000-2000" />
          </FormField>

          <FormField
            name="vlessRoute"
            label={t('pages.xray.ruleForm.vlessRoute')}
            tooltip={t('pages.xray.rules.useComma')}
          >
            <Input placeholder="53,443,1000-2000" />
          </FormField>

          <FormField name="network" label={t('pages.inbounds.network')}>
            <Select options={NETWORKS.map((n) => ({ value: n, label: n || '(any)' }))} />
          </FormField>

          <FormField name="protocol" label={t('pages.inbounds.protocol')}>
            <Select
              mode="multiple"
              tagRender={selectTagRender}
              options={PROTOCOLS.map((p) => ({ value: p, label: p }))}
            />
          </FormField>

          <Form.Item label={t('pages.xray.ruleForm.attributes')}>
            <Button
              size="small"
              aria-label={t('add')}
              icon={<PlusOutlined aria-hidden />}
              onClick={() => setAttrs([...attrs, ['', ''] as [string, string]])}
            />
          </Form.Item>
          {attrs.length > 0 && (
            <Form.Item wrapperCol={{ span: 24 }}>
              {attrs.map((attr, idx) => (
                <Space.Compact key={idx} block className="mb-8">
                  <InputAddon>{`${idx + 1}`}</InputAddon>
                  <Input
                    value={attr[0]}
                    aria-label={t('pages.nodes.name')}
                    placeholder={t('pages.nodes.name')}
                    onChange={(e) => {
                      const next = attrs.map((a, i) =>
                        i === idx ? ([e.target.value, a[1]] as [string, string]) : a,
                      );
                      setAttrs(next);
                    }}
                  />
                  <GoRegexInput
                    value={attr[1]}
                    ariaLabel={t('pages.xray.ruleForm.value')}
                    placeholder={t('pages.xray.ruleForm.value')}
                    externalError={attrErrors[idx] || undefined}
                    onChange={(pattern) => {
                      const next = attrs.map((a, i) =>
                        i === idx ? ([a[0], pattern] as [string, string]) : a,
                      );
                      setAttrs(next);
                    }}
                  />
                  <Button
                    aria-label={t('remove')}
                    icon={<MinusOutlined aria-hidden />}
                    onClick={() => setAttrs(attrs.filter((_, i) => i !== idx))}
                  />
                </Space.Compact>
              ))}
            </Form.Item>
          )}

          <FormField name="ip" label="IP" tooltip={t('pages.xray.rules.useComma')}>
            <GeoTokenInput kind="ip" placeholder="0.0.0.0/8, fc00::/7, geoip:ir" />
          </FormField>

          <FormField name="domain" label={t('domainName')} tooltip={t('pages.xray.rules.useComma')}>
            <GeoTokenInput kind="domain" placeholder="google.com, geosite:cn" />
          </FormField>

          <RoutingUserField key={String(open)} active={open} />

          <FormField
            name="port"
            label={t('pages.inbounds.port')}
            tooltip={t('pages.xray.rules.useComma')}
          >
            <Input placeholder="53,443,1000-2000" />
          </FormField>

          <FormField
            name="localIP"
            label={t('pages.xray.ruleForm.localIps')}
            tooltip={t('pages.xray.rules.useComma')}
          >
            <GeoTokenInput kind="ip" placeholder="0.0.0.0/8, fc00::/7, geoip:ir" />
          </FormField>

          <FormField
            name="localPort"
            label={t('pages.xray.ruleForm.localPort')}
            tooltip={t('pages.xray.rules.useComma')}
          >
            <Input placeholder="53,443,1000-2000" />
          </FormField>

          <FormField
            name="process"
            label={t('pages.xray.ruleForm.process')}
            tooltip={t('pages.xray.ruleForm.processDesc')}
          >
            <Select
              mode="tags"
              tagRender={selectTagRender}
              tokenSeparators={[',']}
              options={PROCESS_SUGGESTIONS.map((value) => ({ value, label: value }))}
            />
          </FormField>

          <FormField
            name="localOS"
            label={t('pages.xray.ruleForm.localOS')}
            tooltip={t('pages.xray.ruleForm.localOSDesc')}
          >
            <Select
              mode="tags"
              tagRender={selectTagRender}
              tokenSeparators={[',']}
              options={OPERATING_SYSTEMS.map((value) => ({ value, label: value }))}
            />
          </FormField>

          {!shared && (
            <FormField name="inboundTag" label={t('pages.xray.ruleForm.inboundTags')}>
              <Select
                mode="multiple"
                tagRender={selectTagRender}
                options={inboundTags.map((tag) => ({
                  value: tag,
                  label: formatInboundTag(tag, remarkByTag),
                }))}
              />
            </FormField>
          )}

          <FormField name="outboundTag" label={t('pages.xray.ruleForm.outboundTag')}>
            {shared ? (
              <AutoComplete options={outboundTags.map((tag) => ({ value: tag }))} />
            ) : (
              <Select
                options={[
                  { value: '', label: `(${t('none')})` },
                  ...outboundTagOptions(
                    outboundTags.filter(Boolean),
                    availability?.outbounds,
                    t('disabled'),
                  ),
                ]}
              />
            )}
          </FormField>

          <FormField
            name="balancerTag"
            label={t('pages.xray.ruleForm.balancerTag')}
            tooltip={t('pages.xray.ruleForm.balancerTagTooltip')}
          >
            {shared ? (
              <AutoComplete options={balancerTags.map((tag) => ({ value: tag }))} />
            ) : (
              <Select
                options={[
                  { value: '', label: `(${t('none')})` },
                  ...outboundTagOptions(
                    balancerTags.filter(Boolean),
                    availability?.balancers,
                    t('disabled'),
                  ),
                ]}
              />
            )}
          </FormField>

          <FormField
            name="webhookUrl"
            label={t('pages.xray.ruleForm.webhookUrl')}
            extra={t('pages.xray.ruleForm.webhookDesc')}
          >
            <Input placeholder="https://example.com/hook" />
          </FormField>
          {webhookUrl.trim() !== '' && (
            <>
              <FormField
                name="webhookDeduplication"
                label={t('pages.xray.ruleForm.webhookDeduplication')}
                tooltip={t('pages.xray.ruleForm.webhookDeduplicationDesc')}
              >
                <InputNumber
                  min={0}
                  max={4294967295}
                  precision={0}
                  suffix={t('pages.xray.seconds')}
                  style={{ width: '100%' }}
                />
              </FormField>
              <FormField name="webhookHeaders" label={t('pages.inbounds.form.headers')}>
                <HeaderMapEditor mode="v1" />
              </FormField>
            </>
          )}

          {formError && <Alert type="error" showIcon title={formError} />}
        </Form>
      </FormProvider>
    </Modal>
  );
}
