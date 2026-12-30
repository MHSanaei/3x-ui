import { useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Divider, Form, Input, InputNumber, Modal, Select, Space, Switch } from 'antd';
import { MinusOutlined, PlusOutlined } from '@ant-design/icons';
import { FormProvider, useForm, useWatch } from 'react-hook-form';

import { InputAddon } from '@/components/ui';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import {
  DnsQueryStrategySchema,
  DnsServerObjectInnerSchema,
  DnsServerObjectSchema,
  defaultDnsPortForAddress,
  type DnsServerObject,
} from '@/schemas/dns';

export type DnsServerValue =
  | string
  | (DnsServerObject & {
      expectIPs?: string[];
      [key: string]: unknown;
    });

interface DnsServerModalProps {
  open: boolean;
  server: DnsServerValue | null;
  isEdit: boolean;
  onClose: () => void;
  onConfirm: (value: DnsServerValue) => void;
}

const STRATEGIES = DnsQueryStrategySchema.options;

// The three cache fields hold null while the server follows the global DNS setting.
type DnsServerForm = {
  id: string;
  address: string;
  port: number;
  domains: string[];
  expectedIPs: string[];
  unexpectedIPs: string[];
  queryStrategy: string;
  skipFallback: boolean;
  disableCache: boolean | null;
  finalQuery: boolean;
  tag: string;
  clientIP: string;
  serveStale: boolean | null;
  serveExpiredTTL: number | null;
  timeoutMs: number;
};

function defaultFormValues(): DnsServerForm {
  return {
    id: '',
    address: 'localhost',
    port: 53,
    domains: [],
    expectedIPs: [],
    unexpectedIPs: [],
    queryStrategy: 'UseIP',
    skipFallback: false,
    disableCache: null,
    finalQuery: false,
    tag: '',
    clientIP: '',
    serveStale: null,
    serveExpiredTTL: null,
    timeoutMs: 4000,
  };
}

function valuesFromServer(server: DnsServerValue | null): DnsServerForm {
  const defaults = defaultFormValues();
  if (server == null) return defaults;
  if (typeof server === 'string') {
    return { ...defaults, address: server };
  }
  const parsed = DnsServerObjectSchema.safeParse(server);
  const data = parsed.success ? parsed.data : null;
  const address = (data?.address ?? server.address) || 'localhost';
  return {
    ...defaults,
    ...(data ?? {}),
    address,
    port:
      defaultDnsPortForAddress(address) === undefined
        ? defaults.port
        : (data?.port ?? server.port ?? defaults.port),
    domains: data?.domains ?? server.domains ?? [],
    expectedIPs: data?.expectedIPs ?? server.expectedIPs ?? server.expectIPs ?? [],
    unexpectedIPs: data?.unexpectedIPs ?? server.unexpectedIPs ?? [],
    queryStrategy: data?.queryStrategy ?? server.queryStrategy ?? 'UseIP',
    skipFallback: data?.skipFallback ?? server.skipFallback ?? false,
    disableCache: data?.disableCache ?? server.disableCache ?? null,
    finalQuery: data?.finalQuery ?? server.finalQuery ?? false,
    id: data?.id ?? server.id ?? '',
    tag: data?.tag ?? server.tag ?? '',
    clientIP: data?.clientIP ?? server.clientIP ?? '',
    serveStale: data?.serveStale ?? server.serveStale ?? null,
    serveExpiredTTL: data?.serveExpiredTTL ?? server.serveExpiredTTL ?? null,
    timeoutMs: data?.timeoutMs ?? server.timeoutMs ?? 4000,
  };
}

// Options the form has no field for, so that an edit does not drop them.
function unlistedOptions(server: DnsServerValue | null): Record<string, unknown> {
  if (server == null || typeof server === 'string') return {};
  const parsed = DnsServerObjectSchema.safeParse(server);
  const listed = new Set([...Object.keys(defaultFormValues()), 'expectIPs']);
  return Object.fromEntries(
    Object.entries(parsed.success ? parsed.data : server).filter(([key]) => !listed.has(key)),
  );
}

function valuesToWire(values: DnsServerForm, server: DnsServerValue | null): DnsServerValue {
  const unlisted = unlistedOptions(server);
  const defaultPort = defaultDnsPortForAddress(values.address);
  const isPlain =
    Object.keys(unlisted).length === 0 &&
    values.domains.length === 0 &&
    values.expectedIPs.length === 0 &&
    values.unexpectedIPs.length === 0 &&
    (defaultPort === undefined || values.port === defaultPort) &&
    values.queryStrategy === 'UseIP' &&
    values.skipFallback === false &&
    values.disableCache === null &&
    values.finalQuery === false &&
    !values.id &&
    !values.tag &&
    !values.clientIP &&
    values.serveStale === null &&
    values.serveExpiredTTL === null &&
    values.timeoutMs === 4000;
  if (isPlain) return values.address;

  const out: Record<string, unknown> = {
    ...unlisted,
    address: values.address,
    domains: values.domains.filter(Boolean),
    expectedIPs: values.expectedIPs.filter(Boolean),
    unexpectedIPs: values.unexpectedIPs.filter(Boolean),
    queryStrategy: values.queryStrategy,
    skipFallback: values.skipFallback,
    finalQuery: values.finalQuery,
    timeoutMs: values.timeoutMs,
  };
  if (defaultPort !== undefined) {
    out.port = values.port;
  }
  for (const key of ['disableCache', 'serveStale', 'serveExpiredTTL'] as const) {
    if (values[key] !== null) out[key] = values[key];
  }
  if (values.id) out.id = values.id;
  if (values.tag) out.tag = values.tag;
  if (values.clientIP) out.clientIP = values.clientIP;
  return out as DnsServerValue;
}

const shape = DnsServerObjectInnerSchema.shape;

const inheritableSwitch = {
  input: (value: unknown) => (typeof value === 'boolean' ? String(value) : 'inherit'),
  output: (value: unknown) => (value === 'inherit' ? null : value === 'true'),
};

export default function DnsServerModal({
  open,
  server,
  isEdit,
  onClose,
  onConfirm,
}: DnsServerModalProps) {
  const { t } = useTranslation();
  const methods = useForm<DnsServerForm>({
    defaultValues: defaultFormValues(),
  });
  const address = useWatch({ control: methods.control, name: 'address' }) ?? '';
  // Xray ignores port for a URL address and localhost/fakedns, so valuesToWire
  // omits it; hiding the field prevents users from typing a discarded port.
  const portApplies = defaultDnsPortForAddress(address) !== undefined;
  const domains = useWatch({ control: methods.control, name: 'domains' }) ?? [];
  const expectedIPs = useWatch({ control: methods.control, name: 'expectedIPs' }) ?? [];
  const unexpectedIPs = useWatch({ control: methods.control, name: 'unexpectedIPs' }) ?? [];

  useEffect(() => {
    if (!open) return;
    methods.reset(valuesFromServer(server));
  }, [open, server, methods]);

  const inheritableOptions = [
    { value: 'inherit', label: t('pages.xray.dns.inheritGlobal') },
    { value: 'true', label: t('enabled') },
    { value: 'false', label: t('disabled') },
  ];

  const title = isEdit ? t('pages.xray.dns.edit') : t('pages.xray.dns.add');

  return (
    <Modal
      open={open}
      title={title}
      okText={t('confirm')}
      cancelText={t('close')}
      mask={{ closable: false }}
      onOk={methods.handleSubmit((values) => onConfirm(valuesToWire(values, server)))}
      onCancel={onClose}
    >
      <FormProvider {...methods}>
        <Form
          className="compact-form"
          colon={false}
          labelCol={{ md: { span: 8 } }}
          wrapperCol={{ md: { span: 14 } }}
        >
          <FormField
            label={t('pages.inbounds.address')}
            name="address"
            rules={{ validate: rhfZodValidate(shape.address) }}
          >
            <Input />
          </FormField>
          {portApplies && (
            <FormField
              label={t('pages.inbounds.port')}
              name="port"
              rules={{ validate: rhfZodValidate(shape.port) }}
            >
              <InputNumber min={1} max={65535} />
            </FormField>
          )}
          <FormField
            label={t('pages.xray.dns.serverId')}
            tooltip={t('pages.xray.dns.serverIdDesc')}
            name="id"
          >
            <Input />
          </FormField>
          <FormField label={t('pages.xray.dns.tag')} name="tag">
            <Input />
          </FormField>
          <FormField label={t('pages.xray.dns.clientIp')} name="clientIP">
            <Input />
          </FormField>
          <FormField label={t('pages.xray.dns.strategy')} name="queryStrategy">
            <Select
              style={{ width: '100%' }}
              options={STRATEGIES.map((s) => ({ value: s, label: s }))}
            />
          </FormField>
          <FormField
            label={t('pages.xray.dns.timeoutMs')}
            name="timeoutMs"
            rules={{ validate: rhfZodValidate(shape.timeoutMs) }}
          >
            <InputNumber min={0} step={500} />
          </FormField>

          <Divider style={{ margin: '5px 0' }} />

          <Form.Item label={t('pages.xray.dns.domains')}>
            <Button
              size="small"
              type="primary"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              onClick={() => methods.setValue('domains', [...domains, ''])}
            />
            {domains.map((_, i) => (
              <Space.Compact key={i} block style={{ marginTop: 4 }}>
                <FormField name={`domains.${i}`} noStyle>
                  <Input aria-label={t('pages.xray.dns.domains')} />
                </FormField>
                <InputAddon
                  ariaLabel={t('remove')}
                  onClick={() =>
                    methods.setValue(
                      'domains',
                      domains.filter((__, idx) => idx !== i),
                    )
                  }
                >
                  <MinusOutlined aria-hidden />
                </InputAddon>
              </Space.Compact>
            ))}
          </Form.Item>

          <Form.Item label={t('pages.xray.dns.expectIPs')}>
            <Button
              size="small"
              type="primary"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              onClick={() => methods.setValue('expectedIPs', [...expectedIPs, ''])}
            />
            {expectedIPs.map((_, i) => (
              <Space.Compact key={i} block style={{ marginTop: 4 }}>
                <FormField name={`expectedIPs.${i}`} noStyle>
                  <Input aria-label={t('pages.xray.dns.expectIPs')} />
                </FormField>
                <InputAddon
                  ariaLabel={t('remove')}
                  onClick={() =>
                    methods.setValue(
                      'expectedIPs',
                      expectedIPs.filter((__, idx) => idx !== i),
                    )
                  }
                >
                  <MinusOutlined aria-hidden />
                </InputAddon>
              </Space.Compact>
            ))}
          </Form.Item>

          <Form.Item label={t('pages.xray.dns.unexpectIPs')}>
            <Button
              size="small"
              type="primary"
              icon={<PlusOutlined aria-hidden />}
              aria-label={t('add')}
              onClick={() => methods.setValue('unexpectedIPs', [...unexpectedIPs, ''])}
            />
            {unexpectedIPs.map((_, i) => (
              <Space.Compact key={i} block style={{ marginTop: 4 }}>
                <FormField name={`unexpectedIPs.${i}`} noStyle>
                  <Input aria-label={t('pages.xray.dns.unexpectIPs')} />
                </FormField>
                <InputAddon
                  ariaLabel={t('remove')}
                  onClick={() =>
                    methods.setValue(
                      'unexpectedIPs',
                      unexpectedIPs.filter((__, idx) => idx !== i),
                    )
                  }
                >
                  <MinusOutlined aria-hidden />
                </InputAddon>
              </Space.Compact>
            ))}
          </Form.Item>

          <Divider style={{ margin: '5px 0' }} />

          <FormField
            label={t('pages.xray.dns.skipFallback')}
            name="skipFallback"
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField label={t('pages.xray.dns.finalQuery')} name="finalQuery" valueProp="checked">
            <Switch />
          </FormField>
          <FormField
            label={t('pages.xray.dns.disableCache')}
            name="disableCache"
            transform={inheritableSwitch}
          >
            <Select options={inheritableOptions} />
          </FormField>
          <FormField
            label={t('pages.xray.dns.serveStale')}
            name="serveStale"
            transform={inheritableSwitch}
          >
            <Select options={inheritableOptions} />
          </FormField>
          <FormField label={t('pages.xray.dns.serveExpiredTTL')} name="serveExpiredTTL">
            <InputNumber
              min={0}
              step={60}
              placeholder={t('pages.xray.dns.inheritGlobal')}
              style={{ width: '100%' }}
            />
          </FormField>
        </Form>
      </FormProvider>
    </Modal>
  );
}
