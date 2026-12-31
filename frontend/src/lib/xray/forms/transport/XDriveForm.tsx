import { NativeSelect } from '@/components/form/NativeSelect';
import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Input, InputNumber, Select, Switch, Typography } from 'antd';
import { useFormContext, useWatch } from 'react-hook-form';

import { JsonEditor } from '@/components/form';
import { selectTagRender } from '@/components/form/SelectTag';
import { FormField } from '@/components/form/rhf';
import { useExternalRevision } from '@/hooks/useExternalRevision';
import { XDriveServiceSchema } from '@/schemas/protocols/stream/xdrive';

import { XmuxSection } from './XmuxFields';

const BASE = ['streamSettings', 'xdriveSettings'] as const;

const SERVICE_LABEL_KEYS: Partial<Record<string, string>> = {
  local: 'pages.inbounds.form.xdrive.serviceLocal',
  template: 'pages.inbounds.form.xdrive.serviceTemplate',
};
const SERVICE_NAMES: Partial<Record<string, string>> = { 'google-drive': 'Google Drive', s3: 'S3' };

// Core defaults (transport/internet/xdrive/params.go), shown as placeholders so an
// empty field keeps meaning "use the core's value".
const TUNING_FIELDS = [
  ['segmentBytes', 'segmentBytes', 524288],
  ['flushIntervalMs', 'flushInterval', 20],
  ['pollIntervalMs', 'pollInterval', 50],
  ['maxPollIntervalMs', 'maxPollInterval', 500],
  ['eagerWindowMs', 'eagerWindow', 2000],
  ['holeTimeoutMs', 'holeTimeout', 30000],
  ['sessionTtlSeconds', 'sessionTtl', 300],
  ['concurrency', 'concurrency', 8],
] as const;

// xray-core 26.11.9 (#7340, #7352) gives the Google Drive backend its own defaults.
const GOOGLE_DRIVE_TUNING_DEFAULTS: Partial<Record<string, number>> = {
  flushIntervalMs: 10,
  maxPollIntervalMs: 200,
  concurrency: 64,
};

const GOOGLE_DRIVE_SECRETS = ['clientId', 'clientSecret', 'refreshToken'] as const;
const S3_SECRETS = [
  ['accessKeyId', true],
  ['secretAccessKey', true],
  ['sessionToken', false],
] as const;

// Text that is no JSON object yet stays in the form as it is, where it keeps the form from saving.
type Template = Record<string, unknown> | string | undefined;

function readTemplate(text: string): Template {
  if (text.trim() === '') return undefined;
  try {
    const parsed: unknown = JSON.parse(text);
    const isObject = !!parsed && typeof parsed === 'object' && !Array.isArray(parsed);
    return isObject ? (parsed as Record<string, unknown>) : text;
  } catch {
    return text;
  }
}

interface TemplateEditorProps {
  value?: Template;
  onChange?: (next: Template) => void;
}

function TemplateEditor({ value, onChange }: TemplateEditorProps) {
  const { revision, noteEmit } = useExternalRevision(value);
  return (
    <TemplateText
      key={revision}
      value={value}
      onChange={(next) => {
        noteEmit();
        onChange?.(next);
      }}
    />
  );
}

function TemplateText({ value, onChange }: TemplateEditorProps) {
  const { t } = useTranslation();
  const [text, setText] = useState(() =>
    typeof value === 'object' ? JSON.stringify(value, null, 2) : (value ?? ''),
  );
  return (
    <>
      <JsonEditor
        value={text}
        minHeight="160px"
        onChange={(next) => {
          setText(next);
          onChange?.(readTemplate(next));
        }}
      />
      {typeof value === 'string' && (
        <Typography.Text type="danger">
          {t('pages.inbounds.form.xdrive.templateInvalid')}
        </Typography.Text>
      )}
    </>
  );
}

export default function XDriveForm() {
  const { t } = useTranslation();
  const { control, getValues, setValue } = useFormContext();
  const service = useWatch({ control, name: `${BASE.join('.')}.service` }) as string | undefined;
  const serviceOptions = XDriveServiceSchema.options.map((value) => {
    const labelKey = SERVICE_LABEL_KEYS[value];
    return { value, label: labelKey ? t(labelKey) : (SERVICE_NAMES[value] ?? value) };
  });

  return (
    <>
      <FormField
        label={t('pages.inbounds.form.xdrive.service')}
        name={[...BASE, 'service']}
        onAfterChange={() => {
          const template = `${BASE.join('.')}.template`;
          if (typeof getValues(template) === 'string') setValue(template, undefined);
        }}
      >
        <NativeSelect options={serviceOptions} />
      </FormField>
      <FormField
        label={t('pages.inbounds.form.xdrive.remoteFolder')}
        name={[...BASE, 'remoteFolder']}
        required
      >
        <Input
          placeholder={
            service === 'local' ? '/var/lib/xdrive' : service === 's3' ? 'xdrive' : 'xray-tunnel'
          }
        />
      </FormField>
      {service === 'google-drive' &&
        GOOGLE_DRIVE_SECRETS.map((key, index) => (
          <FormField
            key={key}
            label={t(`pages.inbounds.form.xdrive.${key}`)}
            name={[...BASE, 'secrets', index]}
            required
          >
            {key === 'clientId' ? <Input /> : <Input.Password />}
          </FormField>
        ))}
      {service === 's3' && (
        <>
          {S3_SECRETS.map(([key, required], index) => (
            <FormField
              key={key}
              label={t(`pages.inbounds.form.xdrive.${key}`)}
              name={[...BASE, 'secrets', index]}
              required={required}
            >
              {key === 'accessKeyId' ? <Input /> : <Input.Password />}
            </FormField>
          ))}
          <FormField
            label={t('pages.inbounds.form.xdrive.s3Endpoint')}
            name={[...BASE, 's3', 'endpoint']}
            required
          >
            <Input placeholder="https://s3.amazonaws.com" />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.xdrive.s3Region')}
            name={[...BASE, 's3', 'region']}
          >
            <Input placeholder="us-east-1" />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.xdrive.s3Bucket')}
            name={[...BASE, 's3', 'bucket']}
            required
          >
            <Input />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.xdrive.s3PathStyle')}
            tooltip={t('pages.inbounds.form.xdrive.s3PathStyleDesc')}
            name={[...BASE, 's3', 'pathStyle']}
            transform={{ input: (value) => value !== false }}
          >
            <Switch />
          </FormField>
        </>
      )}
      {service === 'template' && (
        <>
          <FormField
            label={t('pages.inbounds.form.xdrive.secrets')}
            tooltip={t('pages.inbounds.form.xdrive.secretsDesc')}
            name={[...BASE, 'secrets']}
          >
            <Select mode="tags" tagRender={selectTagRender} tokenSeparators={[',']} open={false} />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.xdrive.template')}
            name={[...BASE, 'template']}
            required
            rules={{ validate: (value) => typeof value !== 'string' }}
          >
            <TemplateEditor />
          </FormField>
        </>
      )}
      {service !== 'local' && (
        <>
          <FormField
            label={t('pages.inbounds.form.xdrive.front')}
            tooltip={t('pages.inbounds.form.xdrive.frontDesc')}
            name={['streamSettings', 'address']}
            transform={{ output: (raw) => String(raw ?? '').trim() || undefined }}
          >
            <Input placeholder="www.googleapis.com" />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.xdrive.frontPort')}
            name={['streamSettings', 'port']}
          >
            <InputNumber min={1} max={65535} placeholder="443" />
          </FormField>
        </>
      )}
      {TUNING_FIELDS.map(([key, label, coreDefault]) => (
        <FormField key={key} label={t(`pages.inbounds.form.xdrive.${label}`)} name={[...BASE, key]}>
          <InputNumber
            min={0}
            placeholder={String(
              (service === 'google-drive' && GOOGLE_DRIVE_TUNING_DEFAULTS[key]) || coreDefault,
            )}
            style={{ width: '100%' }}
          />
        </FormField>
      ))}
      <XmuxSection
        base="streamSettings.xdriveSettings.xmux"
        defaults={{
          maxConnections: service === 'google-drive' ? 4 : 1,
          hMaxReusableSecs: '1800-3000',
        }}
      />
    </>
  );
}
