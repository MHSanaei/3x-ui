import { useTranslation } from 'react-i18next';
import { InputNumber, Select, Switch } from 'antd';
import { useFormContext, useWatch } from 'react-hook-form';

import { FormField } from '@/components/form/rhf';

// The legacy outbound-level mux, which JSON subscriptions still send to older clients.
export default function MuxForm() {
  const { t } = useTranslation();
  const { control } = useFormContext();
  const muxEnabled = !!useWatch({ control, name: 'mux.enabled' });
  return (
    <>
      <FormField label={t('pages.settings.mux')} name={['mux', 'enabled']} valueProp="checked">
        <Switch />
      </FormField>
      {muxEnabled && (
        <>
          <FormField
            label={t('pages.settings.subFormats.concurrency')}
            tooltip={t('pages.settings.subFormats.concurrencyHint')}
            name={['mux', 'concurrency']}
          >
            <InputNumber min={-1} max={1024} />
          </FormField>
          <FormField
            label={t('pages.settings.subFormats.xudpConcurrency')}
            name={['mux', 'xudpConcurrency']}
          >
            <InputNumber min={-1} max={1024} />
          </FormField>
          <FormField
            label={t('pages.settings.subFormats.xudpUdp443')}
            name={['mux', 'xudpProxyUDP443']}
          >
            <Select
              options={['reject', 'allow', 'skip'].map((v) => ({
                value: v,
                label: v,
              }))}
            />
          </FormField>
        </>
      )}
    </>
  );
}
