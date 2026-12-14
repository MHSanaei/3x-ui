import { useTranslation } from 'react-i18next';
import { Input, Select, Switch } from 'antd';

import { selectTagRender } from '@/components/form';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { CertPinListSchema } from '@/schemas/protocols/security/tls';

import { ALPN_OPTIONS, UTLS_OPTIONS } from '../outbound-form-constants';

export default function TlsForm() {
  const { t } = useTranslation();
  return (
    <>
      <FormField label="SNI" name={['streamSettings', 'tlsSettings', 'serverName']}>
        <Input placeholder={t('pages.xray.outboundForm.serverNamePlaceholder')} />
      </FormField>
      <FormField label="uTLS" name={['streamSettings', 'tlsSettings', 'fingerprint']}>
        <Select
          allowClear
          placeholder={t('none')}
          options={[{ value: '', label: t('none') }, ...UTLS_OPTIONS]}
        />
      </FormField>
      <FormField label="ALPN" name={['streamSettings', 'tlsSettings', 'alpn']}>
        <Select mode="multiple" tagRender={selectTagRender} options={ALPN_OPTIONS} />
      </FormField>
      <FormField label="ECH" name={['streamSettings', 'tlsSettings', 'echConfigList']}>
        <Input />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.verifyPeerName')}
        name={['streamSettings', 'tlsSettings', 'verifyPeerCertByName']}
      >
        <Input placeholder="cloudflare-dns.com" />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.pinnedSha256')}
        name={['streamSettings', 'tlsSettings', 'pinnedPeerCertSha256']}
        rules={{ validate: rhfZodValidate(CertPinListSchema) }}
      >
        <Input placeholder={t('pages.inbounds.form.pinnedPeerCertSha256Placeholder')} />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.useSystemCA')}
        name={['streamSettings', 'tlsSettings', 'useSystemCA']}
        valueProp="checked"
      >
        <Switch />
      </FormField>
    </>
  );
}
