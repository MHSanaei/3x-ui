import { useId } from 'react';
import {
  Button,
  Card,
  Collapse,
  Divider,
  Form,
  Input,
  InputNumber,
  Select,
  Space,
  Switch,
} from 'antd';
import dayjs from 'dayjs';
import { useFieldArray, useFormContext, useWatch } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import { DateTimePicker, selectTagRender } from '@/components/form';
import { NativeSelect } from '@/components/form/NativeSelect';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import {
  TsubasaClientSchema,
  TSUBASA_MAX_QUOTA_BYTES,
  TsubasaCarrySettingsSchema,
  TsubasaRelaySettingsSchema,
  TsubasaFixedV4Schema,
  TsubasaInboundSettingsSchema,
  TSUBASA_SERVER_LIMITS,
  TsubasaServerSettingsSchema,
  TsubasaLinkSettingsSchema,
  type TsubasaInboundSettings,
} from '@/schemas/protocols/inbound/tsubasa';
import { RandomUtil } from '@/utils';

function TsubasaRelayOptions() {
  const { t } = useTranslation();
  const { control, setValue, unregister } = useFormContext();
  const carry = useWatch({ control, name: 'settings.carry' });
  const relay = useWatch({ control, name: 'settings.relay' });
  const clients = useWatch({ control, name: 'settings.clients' }) as
    | TsubasaInboundSettings['clients']
    | undefined;
  const rosterEmails = [
    ...new Set((clients ?? []).map((client) => client.email.trim()).filter(Boolean)),
  ];
  const removeProfile = (name: 'settings.carry' | 'settings.relay') => {
    unregister(name);
    setValue(name, undefined, { shouldDirty: true });
  };
  return (
    <>
      <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.carryTitle')}</Divider>
      <p>{t('pages.inbounds.tsubasa.carryHelp')}</p>
      {!carry ? (
        <Button
          onClick={() =>
            setValue(
              'settings.carry',
              {
                enabled: false,
                port: null,
                password: RandomUtil.randomUUID(),
              },
              { shouldDirty: true },
            )
          }
        >
          {t('pages.inbounds.tsubasa.carryAdd')}
        </Button>
      ) : (
        <>
          <FormField
            name="settings.carry.enabled"
            label={t('pages.inbounds.tsubasa.carryEnabled')}
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField
            name="settings.carry.port"
            label={t('pages.inbounds.tsubasa.carryPort')}
            rules={{ validate: rhfZodValidate(TsubasaCarrySettingsSchema.shape.port) }}
          >
            <InputNumber min={1} max={65535} precision={0} style={{ width: '100%' }} />
          </FormField>
          <FormField
            name="settings.carry.portEnd"
            label={t('pages.inbounds.tsubasa.carryPortEnd')}
            rules={{ validate: rhfZodValidate(TsubasaCarrySettingsSchema.shape.portEnd) }}
          >
            <InputNumber min={1} max={65535} precision={0} style={{ width: '100%' }} />
          </FormField>
          <FormField
            name="settings.carry.password"
            label={t('pages.inbounds.tsubasa.carryPassword')}
            tooltip={t('pages.inbounds.tsubasa.relaySecretInvalid')}
            rules={{ validate: rhfZodValidate(TsubasaCarrySettingsSchema.shape.password) }}
          >
            <Input.Password dir="ltr" autoComplete="new-password" />
          </FormField>
          <Button danger onClick={() => removeProfile('settings.carry')}>
            {t('pages.inbounds.tsubasa.carryRemove')}
          </Button>
        </>
      )}
      <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.relayTitle')}</Divider>
      <p>{t('pages.inbounds.tsubasa.relayHelp')}</p>
      {!relay ? (
        <Button
          onClick={() =>
            setValue(
              'settings.relay',
              {
                enabled: false,
                endpoint: '',
                password: RandomUtil.randomUUID(),
                clients: [],
              },
              { shouldDirty: true },
            )
          }
        >
          {t('pages.inbounds.tsubasa.relayAdd')}
        </Button>
      ) : (
        <>
          <FormField
            name="settings.relay.enabled"
            label={t('pages.inbounds.tsubasa.relayEnabled')}
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField
            name="settings.relay.endpoint"
            label={t('pages.inbounds.tsubasa.relayEndpoint')}
            tooltip={t('pages.inbounds.tsubasa.relayEndpointInvalid')}
            rules={{ validate: rhfZodValidate(TsubasaRelaySettingsSchema.shape.endpoint) }}
          >
            <Input dir="ltr" autoComplete="off" placeholder="relay.example.com:15300" />
          </FormField>
          <FormField
            name="settings.relay.password"
            label={t('pages.inbounds.tsubasa.relayPassword')}
            tooltip={t('pages.inbounds.tsubasa.relaySecretDistinct')}
            rules={{ validate: rhfZodValidate(TsubasaRelaySettingsSchema.shape.password) }}
          >
            <Input.Password dir="ltr" autoComplete="new-password" />
          </FormField>
          <FormField
            name="settings.relay.transport"
            label={t('pages.inbounds.tsubasa.relayTransport')}
            rules={{ validate: rhfZodValidate(TsubasaRelaySettingsSchema.shape.transport) }}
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
            name="settings.relay.mode"
            label={t('pages.inbounds.tsubasa.relayMode')}
            rules={{ validate: rhfZodValidate(TsubasaRelaySettingsSchema.shape.mode) }}
            transform={{
              input: (value) => value ?? 'obfs',
              output: (value) => (value === 'obfs' ? null : value),
            }}
          >
            <NativeSelect
              options={[
                { value: 'obfs', label: t('pages.inbounds.tsubasa.linkDefault') },
                { value: 'quic', label: 'QUIC' },
                { value: 'tls', label: t('pages.inbounds.tsubasa.tlsLook') },
                { value: 'none', label: t('pages.inbounds.tsubasa.noObfuscation') },
              ]}
            />
          </FormField>
          {(relay.mode === 'quic' || relay.mode === 'tls' || relay.hostname) && (
            <FormField
              name="settings.relay.hostname"
              label={t('pages.inbounds.tsubasa.relayHostname')}
              tooltip={t('pages.inbounds.tsubasa.relayHostnameInvalid')}
              rules={{ validate: rhfZodValidate(TsubasaRelaySettingsSchema.shape.hostname) }}
            >
              <Input dir="ltr" autoComplete="off" placeholder="host.example.com" />
            </FormField>
          )}
          <FormField
            name="settings.relay.clients"
            label={t('pages.inbounds.tsubasa.relayClients')}
            tooltip={t('pages.inbounds.tsubasa.relayClientsInvalid')}
            rules={{ validate: rhfZodValidate(TsubasaRelaySettingsSchema.shape.clients) }}
          >
            <Select
              mode="multiple"
              tagRender={selectTagRender}
              allowClear
              options={rosterEmails.map((email) => ({ value: email, label: email }))}
            />
          </FormField>
          <Button danger onClick={() => removeProfile('settings.relay')}>
            {t('pages.inbounds.tsubasa.relayRemove')}
          </Button>
        </>
      )}
    </>
  );
}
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
  const booleanField = (
    key: 'tailRepair' | 'reorder' | 'gateway' | 'streams' | 'clientToClient',
    label: string,
    tooltip: string,
  ) => (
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
                  if (value !== 'quic' && value !== 'tls') {
                    setValue('settings.link.hostname', '');
                    setValue('settings.link.fallbackIPv4', '');
                  }
                }}
              >
                <NativeSelect
                  options={[
                    { value: 'obfs', label: t('pages.inbounds.tsubasa.linkDefault') },
                    { value: 'quic', label: 'QUIC' },
                    { value: 'tls', label: t('pages.inbounds.tsubasa.tlsLook') },
                    { value: 'none', label: t('pages.inbounds.tsubasa.noObfuscation') },
                  ]}
                />
              </FormField>
              {(mode === 'quic' || mode === 'tls') && (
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
                  <p>
                    {t(
                      mode === 'tls'
                        ? 'pages.inbounds.tsubasa.tlsIncompatible'
                        : 'pages.inbounds.tsubasa.quicIncompatible',
                    )}
                  </p>
                </>
              )}{' '}
              {mode === 'none' && <p>{t('pages.inbounds.tsubasa.noObfuscationHelp')}</p>}
              <FormField
                name="settings.link.also"
                label={t('pages.inbounds.tsubasa.also')}
                tooltip={t('pages.inbounds.tsubasa.alsoHelp')}
                rules={{ validate: rhfZodValidate(TsubasaLinkSettingsSchema.shape.also) }}
                transform={{
                  input: (value) => (Array.isArray(value) ? value.join('\n') : (value ?? '')),
                  output: (value) => value,
                }}
              >
                <Input.TextArea dir="ltr" rows={4} autoComplete="off" />
              </FormField>{' '}
              <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.accessOptions')}</Divider>
              {booleanField(
                'gateway',
                t('pages.inbounds.tsubasa.gateway'),
                t('pages.inbounds.tsubasa.gatewayHelp'),
              )}
              {booleanField(
                'clientToClient',
                t('pages.inbounds.tsubasa.clientToClient'),
                t('pages.inbounds.tsubasa.clientToClientHelp'),
              )}
              <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.streamTuning')}</Divider>
              {booleanField(
                'streams',
                t('pages.inbounds.tsubasa.streams'),
                t('pages.inbounds.tsubasa.streamsHelp'),
              )}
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
              {numericField(
                'reorderHoldMs',
                t('pages.inbounds.tsubasa.reorderHoldMs'),
                t('pages.inbounds.tsubasa.reorderHoldMsHelp'),
              )}
              {numericField(
                'reorderDepth',
                t('pages.inbounds.tsubasa.reorderDepth'),
                t('pages.inbounds.tsubasa.reorderDepthHelp'),
              )}
              {numericField(
                'tunMtu',
                t('pages.inbounds.tsubasa.tunMtu'),
                t('pages.inbounds.tsubasa.tunMtuHelp'),
              )}
              <Divider titlePlacement="start">{t('pages.inbounds.tsubasa.sessionTuning')}</Divider>
              {numericField(
                'idleSeconds',
                t('pages.inbounds.tsubasa.idleSeconds'),
                t('pages.inbounds.tsubasa.idleSecondsHelp'),
              )}
              <TsubasaRelayOptions />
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
            <FormField
              name={`${name}.totalGB`}
              label={t('pages.inbounds.tsubasa.clientQuotaBytes')}
              tooltip={t('pages.inbounds.tsubasa.quotaBytesHelp')}
              rules={{ validate: rhfZodValidate(TsubasaClientSchema.shape.totalGB) }}
              transform={{ input: (value) => value ?? 0, output: (value) => value ?? 0 }}
            >
              <InputNumber
                min={0}
                max={TSUBASA_MAX_QUOTA_BYTES}
                precision={0}
                style={{ width: '100%' }}
              />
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
