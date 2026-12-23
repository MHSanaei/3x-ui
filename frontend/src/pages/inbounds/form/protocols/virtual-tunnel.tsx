import { useTranslation } from 'react-i18next';
import { Input } from 'antd';

import { FormField } from '@/components/form/rhf';

export default function VirtualTunnelFields({ protocol }: { protocol: string }) {
  const { t } = useTranslation();
  return (
    <>
      {protocol === 'openvpn' && (
        <FormField
          name={['settings', 'transport']}
          label={t('pages.inbounds.form.tunnelTransport')}
        >
          <Input />
        </FormField>
      )}
      <FormField name={['settings', 'ipv4PoolCidr']} label={t('pages.inbounds.form.tunnelPool')}>
        <Input />
      </FormField>
      <FormField name={['settings', 'dnsServers']} label={t('pages.inbounds.form.tunnelDns')}>
        <Input />
      </FormField>
    </>
  );
}
