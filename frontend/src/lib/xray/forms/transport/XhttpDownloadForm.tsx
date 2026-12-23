import { useId } from 'react';
import { Form, Input, InputNumber, Select, Switch } from 'antd';
import { useTranslation } from 'react-i18next';
import { useFormContext, useWatch } from 'react-hook-form';

import { NativeSelect } from '@/components/form/NativeSelect';
import { selectTagRender } from '@/components/form/SelectTag';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { ALPN_OPTION, UTLS_FINGERPRINT } from '@/schemas/primitives';
import { CertPinListSchema } from '@/schemas/protocols/security/tls';
import { XMUX_FRESH_DEFAULTS } from '@/schemas/protocols/stream/xhttp';

import { XmuxSection } from './XmuxFields';

const root = 'streamSettings.xhttpSettings.downloadSettings';

// The core refuses to build a REALITY client whose fingerprint is unsafe or unknown.
const REALITY_FINGERPRINT_OPTIONS = Object.values(UTLS_FINGERPRINT)
  .filter((fp) => fp !== UTLS_FINGERPRINT.UTLS_UNSAFE)
  .map((fp) => ({ value: fp, label: fp }));

const TLS_FINGERPRINT_OPTIONS = Object.values(UTLS_FINGERPRINT).map((fp) => ({
  value: fp,
  label: fp,
}));
const ALPN_OPTIONS = Object.values(ALPN_OPTION).map((v) => ({ value: v, label: v }));
// A cleared control leaves the key out, so the core keeps its default.
const omitEmpty = {
  output: (value: unknown) =>
    Array.isArray(value) && value.length === 0 ? undefined : value || undefined,
};

export function XhttpDownloadForm({ mode }: { mode?: string }) {
  const { t } = useTranslation();
  const id = useId();
  const { control, getValues, setValue, unregister } = useFormContext();
  const download = useWatch({ control, name: root });
  const security = download?.security;
  const securityBlock = security === 'reality' ? 'realitySettings' : 'tlsSettings';

  return (
    <>
      <Form.Item label={t('pages.inbounds.form.separateDownload')} htmlFor={id}>
        <Switch
          id={id}
          checked={!!download}
          disabled={!download && mode === 'stream-one'}
          onChange={(enabled) => {
            if (enabled) {
              const upload = getValues('streamSettings.xhttpSettings') ?? {};
              const xhttpSettings: Record<string, unknown> = { path: upload.path || '/' };
              for (const key of [
                'host',
                'headers',
                'sessionIDPlacement',
                'sessionIDKey',
                'sessionIDTable',
                'sessionIDLength',
                'seqPlacement',
                'seqKey',
                'xPaddingBytes',
                'xPaddingObfsMode',
                'xPaddingKey',
                'xPaddingHeader',
                'xPaddingPlacement',
                'xPaddingMethod',
              ]) {
                if (upload[key] !== undefined) xhttpSettings[key] = structuredClone(upload[key]);
              }
              setValue(
                root,
                { network: 'xhttp', port: 443, security: 'tls', xhttpSettings },
                { shouldDirty: true },
              );
            } else {
              unregister(root);
            }
          }}
        />
      </Form.Item>
      {download && (
        <>
          <FormField
            name={root + '.address'}
            label={t('pages.inbounds.address')}
            rules={{
              required: 'pages.xray.outboundForm.addressRequired',
              validate: (v) => !!String(v).trim() || 'pages.xray.outboundForm.addressRequired',
            }}
          >
            <Input />
          </FormField>
          <FormField
            name={root + '.port'}
            label={t('pages.inbounds.port')}
            rules={{ required: 'pages.xray.outboundForm.portRequired', min: 1, max: 65535 }}
          >
            <InputNumber min={1} max={65535} precision={0} />
          </FormField>
          <FormField name={root + '.xhttpSettings.host'} label={t('host')}>
            <Input />
          </FormField>
          <FormField name={root + '.xhttpSettings.path'} label={t('path')}>
            <Input placeholder="/" />
          </FormField>
          <FormField
            name={root + '.security'}
            label={t('security')}
            onAfterChange={(value) => {
              unregister(root + '.tlsSettings');
              unregister(root + '.realitySettings');
              if (value === 'reality')
                setValue(root + '.realitySettings', { fingerprint: 'chrome' });
            }}
          >
            <NativeSelect
              options={['none', 'tls', 'reality'].map((value) => ({ value, label: value }))}
            />
          </FormField>
          {(security === 'tls' || security === 'reality') && (
            <FormField name={root + '.' + securityBlock + '.serverName'} label="SNI">
              <Input />
            </FormField>
          )}
          {security === 'tls' && (
            <>
              <FormField name={root + '.tlsSettings.alpn'} label="ALPN" transform={omitEmpty}>
                <Select mode="multiple" tagRender={selectTagRender} options={ALPN_OPTIONS} />
              </FormField>
              <FormField
                name={root + '.tlsSettings.fingerprint'}
                label={t('pages.inbounds.form.fingerprint')}
                transform={omitEmpty}
              >
                <Select allowClear placeholder={t('none')} options={TLS_FINGERPRINT_OPTIONS} />
              </FormField>
              <FormField
                name={root + '.tlsSettings.verifyPeerCertByName'}
                label={t('pages.xray.outboundForm.verifyPeerName')}
                transform={omitEmpty}
              >
                <Input />
              </FormField>
              <FormField
                name={root + '.tlsSettings.pinnedPeerCertSha256'}
                label={t('pages.xray.outboundForm.pinnedSha256')}
                transform={omitEmpty}
                rules={{ validate: rhfZodValidate(CertPinListSchema) }}
              >
                <Input placeholder={t('pages.inbounds.form.pinnedPeerCertSha256Placeholder')} />
              </FormField>
            </>
          )}
          {security === 'reality' && (
            <>
              <FormField
                name={
                  root +
                  '.realitySettings.' +
                  (download.realitySettings?.publicKey !== undefined &&
                  !download.realitySettings?.password
                    ? 'publicKey'
                    : 'password')
                }
                label={t('pages.inbounds.publicKey')}
                rules={{
                  required: true,
                  pattern: {
                    value: /^[A-Za-z0-9_-]{43}$/,
                    message: 'Enter a 32-byte unpadded base64url REALITY public key.',
                  },
                }}
              >
                <Input />
              </FormField>
              <FormField
                name={root + '.realitySettings.fingerprint'}
                label={t('pages.inbounds.form.fingerprint')}
              >
                <NativeSelect options={REALITY_FINGERPRINT_OPTIONS} />
              </FormField>
              <FormField
                name={root + '.realitySettings.shortId'}
                label={t('pages.xray.outboundForm.shortId')}
                rules={{
                  pattern: {
                    value: /^(?:[0-9a-fA-F]{2}){0,8}$/,
                    message: 'Enter up to 8 hexadecimal bytes.',
                  },
                }}
              >
                <Input />
              </FormField>
              <FormField
                name={root + '.realitySettings.spiderX'}
                label={t('pages.inbounds.form.spiderX')}
                transform={omitEmpty}
                rules={{ pattern: { value: /^\//, message: 'Start the path with /.' } }}
              >
                <Input placeholder="/" />
              </FormField>
              <FormField
                name={root + '.realitySettings.mldsa65Verify'}
                label={t('pages.inbounds.form.mldsa65Verify')}
                transform={omitEmpty}
                rules={{
                  pattern: {
                    value: /^[A-Za-z0-9_-]{2603}$/,
                    message: 'Enter a 1952-byte unpadded base64url ML-DSA-65 key.',
                  },
                }}
              >
                <Input.TextArea autoSize={{ minRows: 2, maxRows: 6 }} />
              </FormField>
            </>
          )}
          <XmuxSection base={root + '.xhttpSettings.xmux'} defaults={XMUX_FRESH_DEFAULTS} />
        </>
      )}
    </>
  );
}
