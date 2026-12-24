import { useId } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Form, Input, Radio, Select, Space, Switch, Typography } from 'antd';
import { MinusOutlined, PlusOutlined } from '@ant-design/icons';
import { useFormContext, useWatch } from 'react-hook-form';

import { CipherSuitesSelect, selectTagRender } from '@/components/form';
import { NativeSelect } from '@/components/form/NativeSelect';
import { FormField } from '@/components/form/rhf';
import { DOMAIN_STRATEGY_OPTION, TLS_VERSION_OPTION, UTLS_FINGERPRINT } from '@/schemas/primitives';
import { newSockoptSettings } from '@/schemas/protocols/stream/sockopt';

const TLS = 'streamSettings.tlsSettings';

// An absent key keeps the core's default, so an emptied control has to remove it again.
const ABSENT_WHEN_EMPTY = {
  input: (value: unknown) => value ?? '',
  output: (value: unknown) => value || undefined,
};

const VERSION_KEYS = ['minVersion', 'maxVersion'] as const;

// Their handshake runs on crypto/tls, which takes these keys whatever the fingerprint says.
function dialsQuicOnly(protocol: unknown, network: unknown, alpn: unknown): boolean {
  if (protocol === 'hysteria') return true;
  return network === 'xhttp' && Array.isArray(alpn) && alpn.length === 1 && alpn[0] === 'h3';
}

export function TlsHandshakeFields() {
  const { t } = useTranslation();
  const uid = useId();
  const { control } = useFormContext();
  const [protocol, network, tls] = useWatch({
    control,
    name: ['protocol', 'streamSettings.network', TLS],
  }) as [unknown, unknown, Record<string, unknown> | undefined];
  const curves = tls?.curvePreferences;
  const isTuned =
    Boolean(tls?.minVersion || tls?.maxVersion || tls?.cipherSuites) ||
    tls?.enableSessionResumption === true ||
    (Array.isArray(curves) && curves.length > 0);
  const isIgnored =
    isTuned &&
    tls?.fingerprint !== UTLS_FINGERPRINT.UTLS_UNSAFE &&
    !dialsQuicOnly(protocol, network, tls?.alpn);
  const versions = [
    { value: '', label: t('pages.inbounds.form.autoOption') },
    ...Object.values(TLS_VERSION_OPTION).map((v) => ({ value: v as string, label: v as string })),
  ];
  return (
    <>
      <Form.Item
        htmlFor={`${uid}-minVersion`}
        label={t('pages.inbounds.form.minMaxVersion')}
        extra={
          isIgnored && (
            <Typography.Text type="warning">
              {t('pages.xray.outboundForm.tlsKeysNeedUnsafe')}
            </Typography.Text>
          )
        }
      >
        <Space.Compact block>
          {VERSION_KEYS.map((key) => (
            <FormField key={key} name={`${TLS}.${key}`} noStyle transform={ABSENT_WHEN_EMPTY}>
              <NativeSelect
                id={`${uid}-${key}`}
                aria-label={key === 'maxVersion' ? t('pages.inbounds.form.maxVersion') : undefined}
                style={{ width: '50%' }}
                options={versions}
              />
            </FormField>
          ))}
        </Space.Compact>
      </Form.Item>
      <FormField
        name={`${TLS}.cipherSuites`}
        label={t('pages.inbounds.form.cipherSuites')}
        transform={ABSENT_WHEN_EMPTY}
      >
        <CipherSuitesSelect placeholder={t('pages.inbounds.form.autoOption')} />
      </FormField>
      <FormField name={`${TLS}.curvePreferences`} label={t('pages.inbounds.form.curvePreferences')}>
        <Select
          mode="tags"
          tagRender={selectTagRender}
          tokenSeparators={[',', ' ']}
          placeholder={t('pages.inbounds.form.autoOption')}
          options={['X25519MLKEM768', 'X25519', 'P-256', 'P-384', 'P-521'].map((c) => ({
            value: c,
            label: c,
          }))}
        />
      </FormField>
      <FormField
        name={`${TLS}.enableSessionResumption`}
        label={t('pages.inbounds.form.sessionResumption')}
        valueProp="checked"
      >
        <Switch />
      </FormField>
    </>
  );
}

const CERT_LINES = {
  input: (value: unknown) => (Array.isArray(value) ? value.join('\n') : value),
  output: (raw: unknown) => (typeof raw === 'string' ? raw.split('\n') : raw),
};

function validateCaCertificate(value: unknown) {
  const text = Array.isArray(value) ? value.join('') : String(value ?? '');
  return text.trim() !== '' || 'pages.xray.outboundForm.trustedCaRequired';
}

type CaCertificate = { usage?: string; certificateFile?: string; certificate?: string[] };

export function TrustedCaFields() {
  const { t } = useTranslation();
  const uid = useId();
  const { control, setValue, clearErrors } = useFormContext();
  const path = `${TLS}.certificates`;
  const stored = useWatch({ control, name: path }) as CaCertificate[] | undefined;
  const certificates = Array.isArray(stored) ? stored : [];
  const update = (next: CaCertificate[]) => {
    clearErrors(path);
    setValue(path, next.length > 0 ? next : undefined, { shouldDirty: true });
  };
  const replace = (index: number, next: CaCertificate) =>
    update(certificates.map((cert, i) => (i === index ? next : cert)));
  return (
    <>
      <FormField
        name={`${TLS}.disableSystemRoot`}
        label={t('pages.inbounds.form.disableSystemRoot')}
        valueProp="checked"
      >
        <Switch />
      </FormField>
      <Form.Item
        label={t('pages.xray.outboundForm.trustedCa')}
        tooltip={t('pages.xray.outboundForm.trustedCaTip')}
      >
        <Button
          type="primary"
          size="small"
          icon={<PlusOutlined aria-hidden />}
          aria-label={t('pages.xray.outboundForm.trustedCaAdd')}
          aria-describedby={`${uid}-trusted-ca-hint`}
          onClick={() => update([...certificates, { usage: 'verify', certificateFile: '' }])}
        />
        <span id={`${uid}-trusted-ca-hint`} hidden>
          {t('pages.xray.outboundForm.trustedCaTip')}
        </span>
      </Form.Item>
      {certificates.map((cert, index) => {
        // The core reads the file whenever one is named.
        const isFile = Boolean(cert.certificateFile) || !Array.isArray(cert.certificate);
        return (
          // Rows carry no id of their own, and a removed one re-reads its fields by position.
          <div key={index}>
            <Form.Item label={`${t('certificate')} ${index + 1}`}>
              <Space>
                <Radio.Group
                  buttonStyle="solid"
                  value={isFile}
                  onChange={(e) =>
                    replace(
                      index,
                      e.target.value
                        ? { usage: 'verify', certificateFile: '' }
                        : { usage: 'verify', certificate: [] },
                    )
                  }
                >
                  <Radio.Button value={true}>{t('pages.inbounds.certificatePath')}</Radio.Button>
                  <Radio.Button value={false}>
                    {t('pages.inbounds.certificateContent')}
                  </Radio.Button>
                </Radio.Group>
                <Button
                  danger
                  icon={<MinusOutlined aria-hidden />}
                  aria-label={t('remove')}
                  onClick={() => update(certificates.filter((_, i) => i !== index))}
                />
              </Space>
            </Form.Item>
            {isFile ? (
              <FormField
                key="file"
                name={`${path}.${index}.certificateFile`}
                label={t('pages.inbounds.publicKey')}
                rules={{ validate: validateCaCertificate }}
              >
                <Input placeholder="/etc/ssl/private-ca.pem" />
              </FormField>
            ) : (
              <FormField
                key="content"
                name={`${path}.${index}.certificate`}
                label={t('pages.inbounds.publicKey')}
                transform={CERT_LINES}
                rules={{ validate: validateCaCertificate }}
              >
                <Input.TextArea autoSize={{ minRows: 3, maxRows: 8 }} />
              </FormField>
            )}
          </div>
        );
      })}
    </>
  );
}

// The core dials with these while it looks up the ECH config by DNS, which only a client does.
export function EchSockoptFields() {
  const { t } = useTranslation();
  const uid = useId();
  const { control, setValue } = useFormContext();
  const path = `${TLS}.echSockopt`;
  const isOn = Boolean(useWatch({ control, name: path }));
  return (
    <>
      <Form.Item
        htmlFor={`${uid}-echSockopt`}
        label={t('pages.inbounds.form.echSockopt')}
        tooltip={t('pages.inbounds.form.echSockoptTip')}
      >
        <Switch
          id={`${uid}-echSockopt`}
          aria-describedby={`${uid}-echSockopt-hint`}
          checked={isOn}
          onChange={(on) =>
            setValue(path, on ? newSockoptSettings() : undefined, { shouldDirty: true })
          }
        />
        <span id={`${uid}-echSockopt-hint`} hidden>
          {t('pages.inbounds.form.echSockoptTip')}
        </span>
      </Form.Item>
      {isOn && (
        <>
          <FormField name={`${path}.dialerProxy`} label={t('pages.inbounds.form.dialerProxy')}>
            <Input />
          </FormField>
          <FormField
            name={`${path}.domainStrategy`}
            label={t('pages.xray.wireguard.domainStrategy')}
          >
            <NativeSelect
              options={Object.values(DOMAIN_STRATEGY_OPTION).map((v) => ({ value: v, label: v }))}
            />
          </FormField>
          <FormField
            name={`${path}.tcpFastOpen`}
            label={t('pages.inbounds.form.tcpFastOpen')}
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField
            name={`${path}.tcpMptcp`}
            label={t('pages.inbounds.form.multipathTcp')}
            valueProp="checked"
          >
            <Switch />
          </FormField>
        </>
      )}
    </>
  );
}
