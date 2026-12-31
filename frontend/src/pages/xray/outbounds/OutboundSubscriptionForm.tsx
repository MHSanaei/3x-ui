import { useTranslation } from 'react-i18next';
import { useMutation } from '@tanstack/react-query';
import { FormProvider, useForm } from 'react-hook-form';
import { Button, Form, Input, InputNumber, Space, Switch, Tag } from 'antd';
import { EditOutlined, EyeOutlined, PlusOutlined } from '@ant-design/icons';

import { FormField, rhfZodValidate } from '@/components/form/rhf';
import {
  OutboundSubscriptionFormSchema,
  OutboundSubscriptionPreviewSchema,
  type OutboundSubscription,
  type OutboundSubscriptionFormValues,
} from '@/schemas/outboundSubscription';
import { HttpUtil } from '@/utils';
import { getMessage } from '@/utils/messageBus';
import { onNumber } from '@/utils/onNumber';
import { parseMsg } from '@/utils/zodValidate';

const DEFAULT_USER_AGENT = '3x-ui-outbound-sub/1.0';
const DEFAULT_INTERVAL = 600;

export function subscriptionFormValues(
  sub: OutboundSubscription | null,
): OutboundSubscriptionFormValues {
  return {
    remark: sub?.remark ?? '',
    url: sub?.url ?? '',
    tagPrefix: sub?.tagPrefix ?? '',
    userAgent: sub?.userAgent ?? '',
    updateInterval: sub?.updateInterval || DEFAULT_INTERVAL,
    enabled: sub?.enabled ?? true,
    allowPrivate: sub?.allowPrivate ?? false,
    allowInsecure: sub?.allowInsecure ?? false,
    prepend: sub?.prepend ?? false,
  };
}

async function fetchPreview(source: OutboundSubscriptionFormValues) {
  const { url, userAgent, allowPrivate, allowInsecure } = source;
  const msg = await HttpUtil.post(
    '/panel/api/xray/outbound-subs/parse',
    { url, userAgent, allowPrivate, allowInsecure },
    { silent: true },
  );
  return parseMsg(msg, OutboundSubscriptionPreviewSchema, 'xray/outbound-subs/parse');
}

interface IntervalInputProps {
  id?: string;
  'aria-describedby'?: string;
  value?: number;
  onChange?: (seconds: number) => void;
}

function IntervalInput({
  id,
  'aria-describedby': describedBy,
  value = DEFAULT_INTERVAL,
  onChange,
}: IntervalInputProps) {
  const { t } = useTranslation();
  const hours = Math.floor(value / 3600);
  const minutes = Math.floor((value % 3600) / 60);
  const change = (h: number, m: number) => onChange?.(Math.max(60, h * 3600 + m * 60));

  return (
    <Space>
      <InputNumber
        id={id}
        aria-describedby={describedBy}
        min={0}
        value={hours}
        onChange={onNumber((h) => change(h, minutes))}
        style={{ width: 80 }}
      />
      {t('pages.xray.outboundSub.hours')}
      <InputNumber
        aria-label={t('pages.xray.outboundSub.minutes')}
        min={0}
        max={59}
        value={minutes}
        onChange={onNumber((m) => change(hours, m))}
        style={{ width: 80 }}
      />
      {t('pages.xray.outboundSub.minutes')}
    </Space>
  );
}

interface OutboundSubscriptionFormProps {
  sub: OutboundSubscription | null;
  onSave: (values: OutboundSubscriptionFormValues) => Promise<void>;
  onCancel: () => void;
}

/** One add or edit session: give it a new key per session, so late replies miss the next one. */
export default function OutboundSubscriptionForm({
  sub,
  onSave,
  onCancel,
}: OutboundSubscriptionFormProps) {
  const { t } = useTranslation();
  const methods = useForm<OutboundSubscriptionFormValues>({
    defaultValues: subscriptionFormValues(sub),
  });
  const previewMut = useMutation({ mutationFn: fetchPreview });
  const found = previewMut.data?.success ? (previewMut.data.obj ?? []) : [];

  async function showPreview() {
    if (!(await methods.trigger('url'))) return;
    // Callbacks given here are skipped once this session's form is gone.
    previewMut.mutate(methods.getValues(), {
      onSuccess: (msg) => {
        if (!msg.success) getMessage().error(msg.msg);
        else if (!msg.obj?.length) getMessage().info(t('pages.xray.outboundSub.previewEmpty'));
      },
    });
  }

  return (
    <FormProvider {...methods}>
      {sub && (
        <div style={{ marginBottom: 8, display: 'flex', alignItems: 'center', gap: 8 }}>
          <Tag color="blue">{t('edit')}</Tag>
          <span style={{ fontWeight: 600 }}>{sub.remark || sub.url}</span>
        </div>
      )}
      <Form layout="vertical" size="small">
        <FormField name="remark" label={t('pages.xray.outboundSub.remark')}>
          <Input placeholder={t('pages.xray.outboundSub.remarkPlaceholder')} />
        </FormField>
        <FormField
          name="url"
          label={t('pages.xray.outboundSub.url')}
          required
          rules={{ validate: rhfZodValidate(OutboundSubscriptionFormSchema.shape.url) }}
        >
          <Input placeholder={t('pages.xray.outboundSub.urlPlaceholder')} />
        </FormField>
        <FormField name="tagPrefix" label={t('pages.xray.outboundSub.tagPrefix')}>
          <Input placeholder={t('pages.xray.outboundSub.tagPrefixPlaceholder')} />
        </FormField>
        <FormField name="userAgent" label={t('pages.xray.outboundSub.userAgent')}>
          <Input placeholder={DEFAULT_USER_AGENT} />
        </FormField>
        <FormField
          name="updateInterval"
          label={t('pages.xray.outboundSub.interval')}
          extra={t('pages.xray.outboundSub.intervalHint')}
        >
          <IntervalInput />
        </FormField>
        <FormField name="enabled" label={t('pages.xray.outboundSub.enabled')} valueProp="checked">
          <Switch />
        </FormField>
        <FormField
          name="allowPrivate"
          label={t('pages.xray.outboundSub.allowPrivate')}
          extra={t('pages.xray.outboundSub.allowPrivateHint')}
          valueProp="checked"
        >
          <Switch />
        </FormField>
        <FormField
          name="allowInsecure"
          label={t('pages.hosts.fields.allowInsecure')}
          extra={t('pages.hosts.hints.allowInsecure')}
          valueProp="checked"
        >
          <Switch />
        </FormField>
        <FormField
          name="prepend"
          label={t('pages.xray.outboundSub.prepend')}
          extra={t('pages.xray.outboundSub.prependHint')}
          valueProp="checked"
        >
          <Switch />
        </FormField>
        <Space wrap>
          <Button
            type="primary"
            onClick={() => void methods.handleSubmit(onSave)()}
            loading={methods.formState.isSubmitting}
            icon={sub ? <EditOutlined aria-hidden /> : <PlusOutlined aria-hidden />}
          >
            {sub ? t('save') : t('pages.xray.outboundSub.addButton')}
          </Button>
          <Button
            onClick={() => void showPreview()}
            loading={previewMut.isPending}
            icon={<EyeOutlined aria-hidden />}
          >
            {t('pages.xray.outboundSub.preview')}
          </Button>
          {sub && <Button onClick={onCancel}>{t('cancel')}</Button>}
        </Space>
        {found.length > 0 && (
          <div style={{ marginTop: 8 }}>
            <div style={{ fontSize: 12, color: '#888', marginBottom: 4 }}>
              {found.length} · {t('pages.xray.Outbounds')}
            </div>
            <div
              style={{
                display: 'flex',
                flexWrap: 'wrap',
                gap: 4,
                maxHeight: 120,
                overflow: 'auto',
              }}
            >
              {found.map((outbound, i) => (
                <Tag key={i}>
                  {outbound.tag || '—'}
                  {outbound.protocol ? ` · ${outbound.protocol}` : ''}
                </Tag>
              ))}
            </div>
          </div>
        )}
      </Form>
    </FormProvider>
  );
}
