import { useId } from 'react';
import { Button, Card, Form, Input, Space, Switch } from 'antd';
import dayjs from 'dayjs';
import { useFieldArray, useFormContext, useWatch } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import { DateTimePicker } from '@/components/form';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import {
  TsubasaClientSchema,
  TsubasaInboundSettingsSchema,
  type TsubasaInboundSettings,
} from '@/schemas/protocols/inbound/tsubasa';
import { RandomUtil } from '@/utils';

export default function TsubasaFields() {
  const { t } = useTranslation();
  const uid = useId();
  const { control, setValue } = useFormContext<{ settings: TsubasaInboundSettings }>();
  const { fields, append, remove } = useFieldArray({ control, name: 'settings.clients' });
  const clients = useWatch({ control, name: 'settings.clients' });
  return (
    <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
      <FormField
        name="settings.tunnelAddress"
        label={t('pages.inbounds.tsubasa.tunnelAddress')}
        rules={{ validate: rhfZodValidate(TsubasaInboundSettingsSchema.shape.tunnelAddress) }}
      >
        <Input dir="ltr" placeholder="10.253.0.1/24" />
      </FormField>
      {fields.map((field, index) => {
        const name = `settings.clients.${index}`;
        const expiry = clients?.[index]?.expiryTime ?? 0;
        const expiryId = uid + '-expiry-' + index;
        return (
          <Card
            key={field.id}
            size="small"
            title={`${t('pages.clients.client')} ${index + 1}`}
            extra={
              <Button danger onClick={() => remove(index)}>
                {t('delete')}
              </Button>
            }
          >
            <FormField
              name={`${name}.email`}
              label={t('pages.clients.email')}
              rules={{ validate: rhfZodValidate(TsubasaClientSchema.shape.email) }}
            >
              <Input autoComplete="off" />
            </FormField>
            <FormField
              name={`${name}.password`}
              label={t('pages.clients.password')}
              rules={{ validate: rhfZodValidate(TsubasaClientSchema.shape.password) }}
            >
              <Input.Password autoComplete="new-password" dir="ltr" />
            </FormField>
            <FormField
              name={`${name}.allowedIPs.0`}
              label={t('pages.inbounds.tsubasa.fixedAddress')}
              rules={{ validate: rhfZodValidate(TsubasaClientSchema.shape.allowedIPs.element) }}
            >
              <Input dir="ltr" placeholder="10.253.0.2/32" />
            </FormField>
            <FormField name={`${name}.enable`} label={t('enable')} valueProp="checked">
              <Switch />
            </FormField>
            <Form.Item
              htmlFor={expiryId}
              label={t('pages.clients.expiryTime')}
              tooltip={t('pages.inbounds.leaveBlankToNeverExpire')}
            >
              <DateTimePicker
                id={expiryId}
                value={expiry > 0 ? dayjs(expiry) : null}
                onChange={(d) =>
                  setValue(`settings.clients.${index}.expiryTime`, d ? d.valueOf() : 0)
                }
              />
            </Form.Item>
          </Card>
        );
      })}
      <Button
        disabled={fields.length >= 64}
        onClick={() =>
          append({
            email: '',
            password: RandomUtil.randomUUID(),
            allowedIPs: [''],
            enable: true,
            expiryTime: 0,
          })
        }
      >
        {t('pages.clients.addClient')}
      </Button>
    </Space>
  );
}
