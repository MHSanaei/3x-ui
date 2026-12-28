import { useId } from 'react';
import { Button, Card, Collapse, Divider, Form, Input, InputNumber, Space, Switch } from 'antd';
import dayjs from 'dayjs';
import { useFieldArray, useFormContext, useWatch } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import { DateTimePicker } from '@/components/form';
import { NativeSelect } from '@/components/form/NativeSelect';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import {
  TsubasaClientSchema,
  TsubasaFixedV4Schema,
  TsubasaInboundSettingsSchema,
  TSUBASA_SERVER_LIMITS,
  TsubasaServerSettingsSchema,
  TsubasaLinkSettingsSchema,
  type TsubasaInboundSettings,
} from '@/schemas/protocols/inbound/tsubasa';
import { RandomUtil } from '@/utils';

function TsubasaServerOptions() {
  const { t } = useTranslation();
  const defaultOption = t('pages.inbounds.tsubasa.serverDefault');
  const { control, setValue } = useFormContext();
  const mode = useWatch({ control, name: 'settings.link.mode' });
  const numericField = (
    key: keyof typeof TSUBASA_SERVER_LIMITS,
    label: string,
    tooltip: string,
  ) => (
    <FormField
      name={`settings.server.${key}`}
      label={label}
      tooltip={tooltip}
      rules={{ validate: rhfZodValidate(TsubasaServerSettingsSchema.shape[key]) }}
    >
      <InputNumber
        min={TSUBASA_SERVER_LIMITS[key][0]}
        max={TSUBASA_SERVER_LIMITS[key][1]}
        precision={0}
        placeholder={defaultOption}
        style={{ width: '100%' }}
      />
    </FormField>
  );
  const booleanField = (key: 'tailRepair' | 'reorder', label: string, tooltip: string) => (
    <FormField
      name={`settings.server.${key}`}
      label={label}
      tooltip={tooltip}
      rules={{ validate: rhfZodValidate(TsubasaServerSettingsSchema.shape[key]) }}
      transform={{
        input: (value) => (value == null ? 'default' : value ? 'on' : 'off'),
        output: (value) => (value === 'default' ? null : value === 'on'),
      }}
    >
      <NativeSelect
        options={[
          { value: 'default', label: defaultOption },
          { value: 'on', label: t('enabled') },
          { value: 'off', label: t('disabled') },
        ]}
      />
    </FormField>
  );

  return (
    <Collapse
      items={[
        {
          key: 'advanced',
          label: t('pages.inbounds.tsubasa.advanced'),
          children: (
            <>
              <p>{t('pages.inbounds.tsubasa.advancedHint')}</p>
              <Divider titlePlacement="start">
                {t('pages.inbounds.tsubasa.transportOptions')}
              </Divider>
              <FormField
                name="settings.server.transport"
                label={t('pages.inbounds.tsubasa.transport')}
                tooltip={t('pages.inbounds.tsubasa.transportHelp')}
                rules={{ validate: rhfZodValidate(TsubasaServerSettingsSchema.shape.transport) }}
                transform={{
                  input: (value) => value ?? 'udp',
                  output: (value) => (value === 'udp' ? null : value),
                }}
              >
                <NativeSelect
                  options={[
                    { value: 'udp', label: 'UDP' },
                    { value: 'faketcp', label: 'FakeTCP' },
                    { value: 'auto', label: t('pages.inbounds.tsubasa.transportAuto') },
                  ]}
                />
              </FormField>
              <FormField
                name="settings.link.mode"
                label={t('pages.inbounds.tsubasa.linkMode')}
                tooltip={t('pages.inbounds.tsubasa.linkModeHelp')}
                rules={{ validate: rhfZodValidate(TsubasaLinkSettingsSchema.shape.mode) }}
                transform={{
                  input: (value) => value ?? 'obfs',
                  output: (value) => (value === 'obfs' ? null : value),
                }}
                onAfterChange={(value) => {
                  if (value !== 'quic') {
                    setValue('settings.link.hostname', '');
                    setValue('settings.link.fallbackIPv4', '');
                  }
                }}
              >
                <NativeSelect
                  options={[
                    { value: 'obfs', label: t('pages.inbounds.tsubasa.linkDefault') },
                    { value: 'quic', label: 'QUIC' },
                  ]}
                />
              </FormField>
              {mode === 'quic' && (
                <>
                  <FormField
                    name="settings.link.hostname"
                    label={t('pages.inbounds.tsubasa.hostname')}
                    tooltip={t('pages.inbounds.tsubasa.hostnameHelp')}
                    rules={{ validate: rhfZodValidate(TsubasaLinkSettingsSchema.shape.hostname) }}
                  >
                    <Input dir="ltr" placeholder="host.example.com" autoComplete="off" />
                  </FormField>
                  <FormField
                    name="settings.link.fallbackIPv4"
                    label={t('pages.inbounds.tsubasa.fallbackIPv4')}
                    tooltip={t('pages.inbounds.tsubasa.fallbackIPv4Help')}
                    rules={{
                      validate: rhfZodValidate(TsubasaLinkSettingsSchema.shape.fallbackIPv4),
                    }}
                  >
                    <Input dir="ltr" autoComplete="off" />
                  </FormField>
                  <p>{t('pages.inbounds.tsubasa.quicIncompatible')}</p>
                </>
              )}{' '}
              <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.streamTuning')}</Divider>
              {numericField(
                'maxRateMbps',
                t('pages.inbounds.tsubasa.maxRateMbps'),
                t('pages.inbounds.tsubasa.maxRateMbpsHelp'),
              )}
              {numericField(
                'connWindowMiB',
                t('pages.inbounds.tsubasa.connWindowMiB'),
                t('pages.inbounds.tsubasa.connWindowMiBHelp'),
              )}
              {booleanField(
                'tailRepair',
                t('pages.inbounds.tsubasa.tailRepair'),
                t('pages.inbounds.tsubasa.tailRepairHelp'),
              )}
              <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.packetTuning')}</Divider>
              {numericField(
                'mtu',
                t('pages.inbounds.tsubasa.mtu'),
                t('pages.inbounds.tsubasa.mtuHelp'),
              )}
              {booleanField(
                'reorder',
                t('pages.inbounds.tsubasa.reorder'),
                t('pages.inbounds.tsubasa.reorderHelp'),
              )}
              <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.sessionTuning')}</Divider>
              {numericField(
                'idleSeconds',
                t('pages.inbounds.tsubasa.idleSeconds'),
                t('pages.inbounds.tsubasa.idleSecondsHelp'),
              )}
            </>
          ),
        },
      ]}
    />
  );
}

export default function TsubasaFields() {
  const { t } = useTranslation();
  const uid = useId();
  const { control, setValue } = useFormContext<{ settings: TsubasaInboundSettings }>();
  const { fields, append, remove } = useFieldArray({ control, name: 'settings.clients' });
  const clients = useWatch({ control, name: 'settings.clients' });
  const tunnelAddressV6 = useWatch({ control, name: 'settings.tunnelAddressV6' });
  const hasClientIPv6 = clients?.some((client) => !!client.allowedIPs[1]) ?? false;
  return (
    <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
      <FormField
        name="settings.tunnelAddress"
        label={t('pages.inbounds.tsubasa.tunnelAddress')}
        rules={{ validate: rhfZodValidate(TsubasaInboundSettingsSchema.shape.tunnelAddress) }}
      >
        <Input dir="ltr" placeholder="10.253.0.1/24" />
      </FormField>
      <FormField
        name="settings.tunnelAddressV6"
        label={t('pages.inbounds.tsubasa.tunnelAddressV6')}
        tooltip={t('pages.inbounds.tsubasa.tunnelAddressV6Help')}
        rules={{ validate: rhfZodValidate(TsubasaInboundSettingsSchema.shape.tunnelAddressV6) }}
      >
        <Input dir="ltr" placeholder="fd12:3456:789a::1/64" />
      </FormField>
      {hasClientIPv6 && (
        <Form.Item>
          <Button
            danger
            onClick={() => {
              setValue('settings.tunnelAddressV6', '', { shouldDirty: true });
              clients?.forEach((client, index) => {
                setValue(`settings.clients.${index}.allowedIPs`, client.allowedIPs.slice(0, 1), {
                  shouldDirty: true,
                  shouldValidate: true,
                });
              });
            }}
          >
            {t('pages.inbounds.tsubasa.removeIPv6')}
          </Button>
        </Form.Item>
      )}{' '}
      <TsubasaServerOptions />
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
              rules={{ validate: rhfZodValidate(TsubasaFixedV4Schema) }}
            >
              <Input dir="ltr" placeholder="10.253.0.2/32" />
            </FormField>
            {(tunnelAddressV6 || hasClientIPv6) && (
              <FormField
                name={`${name}.allowedIPs.1`}
                label={t('pages.inbounds.tsubasa.fixedAddressV6')}
                tooltip={t('pages.inbounds.tsubasa.fixedAddressV6Help')}
              >
                <Input dir="ltr" placeholder="fd12:3456:789a::2" />
              </FormField>
            )}{' '}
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
