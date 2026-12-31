import { useTranslation } from 'react-i18next';
import { Input, Select } from 'antd';

import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { ShadowsocksOutboundFormSettingsSchema } from '@/schemas/forms/outbound-form';
import { SSMethodSchema } from '@/schemas/protocols/shared/shadowsocks';

import { SS_METHOD_OPTIONS } from '../outbound-form-constants';

export default function ShadowsocksFields() {
  const { t } = useTranslation();
  return (
    <>
      <FormField
        label={t('password')}
        name={['settings', 'password']}
        rules={{ validate: rhfZodValidate(ShadowsocksOutboundFormSettingsSchema.shape.password) }}
      >
        <Input />
      </FormField>
      <FormField
        label={t('encryption')}
        name={['settings', 'method']}
        rules={{ validate: rhfZodValidate(SSMethodSchema) }}
      >
        <Select options={SS_METHOD_OPTIONS} />
      </FormField>
    </>
  );
}
