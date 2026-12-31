import { useTranslation } from 'react-i18next';
import { Input, Select } from 'antd';

import { FormField } from '@/components/form/rhf';

type FieldPath = (string | number)[];

interface ResponseFieldsProps {
  typeName: FieldPath;
  dataName: FieldPath;
  type?: string;
}

// What a refused client is sent: a blackhole's response and a freedom block rule's reply.
export default function ResponseFields({ typeName, dataName, type }: ResponseFieldsProps) {
  const { t } = useTranslation();
  return (
    <>
      <FormField label={t('pages.xray.outboundForm.responseType')} name={typeName}>
        <Select
          options={[
            { value: '', label: '(empty)' },
            { value: 'none', label: 'none' },
            { value: 'http', label: 'http' },
            { value: 'custom', label: 'custom' },
          ]}
        />
      </FormField>
      {type === 'custom' && (
        <FormField label={t('pages.xray.outboundForm.customResponseData')} name={dataName}>
          <Input.TextArea rows={3} placeholder="SFRUUC8xLjEgNDAzIEZvcmJpZGRlbg0KDQo=" />
        </FormField>
      )}
    </>
  );
}
