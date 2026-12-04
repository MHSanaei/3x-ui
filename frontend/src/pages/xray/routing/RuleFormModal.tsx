import { useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Form, Input, Modal, Select, Space, Switch } from 'antd';
import { PlusOutlined, MinusOutlined } from '@ant-design/icons';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { selectTagRender } from '@/components/form';
import { InputAddon } from '@/components/ui';
import { GeoTokenInput } from '@/components/geodata';
import { FormField } from '@/components/form/rhf';
import { useClientOptions } from '@/api/queries/useClientOptions';
import { useInboundOptions } from '@/api/queries/useInboundOptions';
import { RuleFormSchema, type RuleFormValues } from '@/schemas/xray';
import { buildRemarkByTag, formatInboundTag, isApiRule } from './helpers';

export interface RoutingRule {
  enabled?: boolean;
  comment?: string;
  type?: string;
  domain?: string | string[];
  ip?: string | string[];
  port?: string;
  sourcePort?: string;
  vlessRoute?: string;
  network?: string;
  sourceIP?: string | string[];
  source?: string | string[];
  user?: string | string[];
  inboundTag?: string[];
  protocol?: string[];
  attrs?: Record<string, string>;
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
  outboundTag: '',
  balancerTag: '',
});

const NETWORKS = ['', 'tcp', 'udp', 'tcp,udp'];
const PROTOCOLS = ['http', 'tls', 'bittorrent', 'quic'];

function csv(value: string): string[] {
  if (!value) return [];
  return value
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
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
  balancerTags,
  onClose,
  onConfirm,
}: RuleFormModalProps) {
  const { t } = useTranslation();
  const methods = useForm<RuleFormValues>({ defaultValues: initialForm() });
  const isEdit = rule != null;

  const { data: inboundOptions } = useInboundOptions();
  const remarkByTag = useMemo(() => buildRemarkByTag(inboundOptions || []), [inboundOptions]);

  useEffect(() => {
    if (!open) return;
    if (rule) {
      methods.reset({
        enabled: rule.enabled !== false,
        comment: rule.comment || '',
        domain: Array.isArray(rule.domain) ? rule.domain.join(',') : rule.domain || '',
        ip: Array.isArray(rule.ip) ? rule.ip.join(',') : rule.ip || '',
        port: rule.port || '',
        sourcePort: rule.sourcePort || '',
        vlessRoute: rule.vlessRoute || '',
        network: rule.network || '',
        sourceIP: ((): string => {
          // The backend stores Xray's `source` key while the panel editor uses
          // `sourceIP`; read either so the field round-trips instead of being
          // silently dropped on save (see issue #7385).
          const raw = rule.source ?? rule.sourceIP;
          return Array.isArray(raw) ? raw.join(',') : raw || '';
        })(),
        user: Array.isArray(rule.user) ? rule.user.join(',') : rule.user || '',
        inboundTag: rule.inboundTag || [],
        protocol: rule.protocol || [],
        attrs: rule.attrs ? Object.entries(rule.attrs) : [],
        outboundTag: rule.outboundTag || '',
        balancerTag: rule.balancerTag || '',
      });
    } else {
      methods.reset(initialForm());
    }
  }, [open, rule, methods]);

  const attrs = useWatch({ control: methods.control, name: 'attrs' }) ?? [];

  function submit() {
    const validated = RuleFormSchema.safeParse(methods.getValues());
    if (!validated.success) return;
    const v = validated.data;
    const sourceIPList = csv(v.sourceIP);
    // Rules stored by the backend / Xray use the `source` key; rules created in
    // the panel use the legacy `sourceIP` key. Write the restriction back under
    // whichever key the original rule used so it is not silently dropped.
    const sourceKey = rule?.source !== undefined ? 'source' : 'sourceIP';
    const built: Record<string, unknown> = {
      type: 'field',
      enabled: v.enabled,
      comment: v.comment,
      domain: csv(v.domain),
      ip: csv(v.ip),
      port: v.port,
      sourcePort: v.sourcePort,
      vlessRoute: v.vlessRoute,
      network: v.network,
      [sourceKey]: sourceIPList,
      user: csv(v.user),
      inboundTag: v.inboundTag,
      protocol: v.protocol,
      attrs: Object.fromEntries(v.attrs.filter(([k]) => k)),
      outboundTag: v.outboundTag === '' ? undefined : v.outboundTag,
      balancerTag: v.balancerTag === '' ? undefined : v.balancerTag,
    };
    const managedKeys = new Set([...Object.keys(built), 'source', 'sourceIP']);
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
      if (v === '') continue;
      out[k] = v;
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
      onOk={submit}
      onCancel={onClose}
    >
      <FormProvider {...methods}>
        <Form colon={false} labelCol={{ md: { span: 8 } }} wrapperCol={{ md: { span: 14 } }}>
          <FormField name="enabled" label={t('enable')} valueProp="checked">
            <Switch disabled={isApiRule(rule ?? {})} />
          </FormField>

          <FormField name="comment" label={t('comment')}>
            <Input maxLength={200} showCount placeholder={t('comment')} />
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
              onClick={() => methods.setValue('attrs', [...attrs, ['', ''] as [string, string]])}
            />
          </Form.Item>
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
                    methods.setValue('attrs', next);
                  }}
                />
                <Input
                  value={attr[1]}
                  aria-label={t('pages.xray.ruleForm.value')}
                  placeholder={t('pages.xray.ruleForm.value')}
                  onChange={(e) => {
                    const next = attrs.map((a, i) =>
                      i === idx ? ([a[0], e.target.value] as [string, string]) : a,
                    );
                    methods.setValue('attrs', next);
                  }}
                />
                <Button
                  aria-label={t('remove')}
                  icon={<MinusOutlined aria-hidden />}
                  onClick={() =>
                    methods.setValue(
                      'attrs',
                      attrs.filter((_, i) => i !== idx),
                    )
                  }
                />
              </Space.Compact>
            ))}
          </Form.Item>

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

          <FormField name="outboundTag" label={t('pages.xray.ruleForm.outboundTag')}>
            <Select options={outboundTags.map((tag) => ({ value: tag, label: tag || '(none)' }))} />
          </FormField>

          <FormField
            name="balancerTag"
            label={t('pages.xray.ruleForm.balancerTag')}
            tooltip={t('pages.xray.ruleForm.balancerTagTooltip')}
          >
            <Select options={balancerTags.map((tag) => ({ value: tag, label: tag || '(none)' }))} />
          </FormField>
        </Form>
      </FormProvider>
    </Modal>
  );
}
