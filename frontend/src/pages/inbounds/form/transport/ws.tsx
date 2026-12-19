import { useId } from 'react';
import { useFormContext } from 'react-hook-form';
import { useTranslation } from 'react-i18next';
import { Button, Form, Input, InputNumber, Space, Switch } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';

import { HeaderMapEditor } from '@/components/form';
import { FormField } from '@/components/form/rhf';
import { RandomUtil } from '@/utils';

export default function WsForm() {
  const { t } = useTranslation();
  const { setValue } = useFormContext();
  const uid = useId();
  return (
    <>
      <FormField
        name={['streamSettings', 'wsSettings', 'acceptProxyProtocol']}
        label={t('pages.inbounds.form.proxyProtocol')}
        valueProp="checked"
      >
        <Switch />
      </FormField>
      <FormField name={['streamSettings', 'wsSettings', 'host']} label={t('host')}>
        <Input />
      </FormField>
      <Form.Item htmlFor={`${uid}-path`} label={t('path')}>
        <Space.Compact block style={{ display: 'flex' }}>
          <FormField name={['streamSettings', 'wsSettings', 'path']} noStyle>
            <Input id={`${uid}-path`} style={{ flex: 1 }} />
          </FormField>
          <Button
            aria-label={t('regenerate')}
            icon={<ReloadOutlined aria-hidden />}
            onClick={() =>
              setValue('streamSettings.wsSettings.path', RandomUtil.randomURLPath(), {
                shouldDirty: true,
              })
            }
          />
        </Space.Compact>
      </Form.Item>
      <FormField
        name={['streamSettings', 'wsSettings', 'heartbeatPeriod']}
        label={t('pages.inbounds.form.heartbeatPeriod')}
      >
        <InputNumber min={0} />
      </FormField>
      <FormField
        label={t('pages.inbounds.form.headers')}
        name={['streamSettings', 'wsSettings', 'headers']}
      >
        <HeaderMapEditor mode="v1" />
      </FormField>
    </>
  );
}
