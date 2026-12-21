import { useTranslation } from 'react-i18next';
import { Input } from 'antd';

import { FormField } from '@/components/form/rhf';

export default function VirtualTunnelFields({ protocol }: { protocol: string }) {
  const { t } = useTranslation();
  const hasCredentials = protocol !== 'openvpn';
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
      {hasCredentials && (
        <>
          <FormField
            name={['settings', 'username']}
            label={t('pages.inbounds.form.tunnelUsername')}
          >
            <Input autoComplete="off" />
          </FormField>
          <FormField
            name={['settings', 'password']}
            label={t('pages.inbounds.form.tunnelPassword')}
          >
            <Input.Password autoComplete="new-password" />
          </FormField>
        </>
      )}
      {protocol === 'l2tp' && (
        <FormField name={['settings', 'ipsecPsk']} label={t('pages.inbounds.form.tunnelIpsecPsk')}>
          <Input.Password autoComplete="new-password" />
        </FormField>
      )}
      {protocol === 'ikev2' && (
        <FormField name={['settings', 'psk']} label={t('pages.inbounds.form.tunnelPsk')}>
          <Input.Password autoComplete="new-password" />
        </FormField>
      )}
    </>
  );
}
