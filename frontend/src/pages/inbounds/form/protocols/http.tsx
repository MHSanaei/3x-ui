import { useTranslation } from 'react-i18next';
import { InputNumber, Switch } from 'antd';

import { FormField } from '@/components/form/rhf';
import AccountsList from './accounts-list';

export default function HttpFields() {
  const { t } = useTranslation();
  return (
    <>
      <AccountsList />
      <FormField
        name={['settings', 'allowTransparent']}
        label={t('pages.inbounds.form.allowTransparent')}
        valueProp="checked"
      >
        <Switch />
      </FormField>
      <FormField name={['settings', 'userLevel']} label={t('pages.xray.tun.userLevel')}>
        <InputNumber min={0} placeholder="0" />
      </FormField>
    </>
  );
}
