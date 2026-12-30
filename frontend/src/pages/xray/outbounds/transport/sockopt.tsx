import { useId } from 'react';
import { useTranslation } from 'react-i18next';
import { AutoComplete, Form, Input, InputNumber, Select, Switch, Typography } from 'antd';
import { useFormContext, useWatch } from 'react-hook-form';

import { FormField } from '@/components/form/rhf';
import { SockoptCustomField } from '@/lib/xray/forms/fields';
import { DOMAIN_STRATEGY_OPTION, TCP_CONGESTION_OPTION } from '@/schemas/primitives';
import { newHappyEyeballs, newSockoptSettings } from '@/schemas/protocols/stream/sockopt';

import { outboundTagOptions } from '@/lib/xray/outbound-tag-options';
import { ADDRESS_PORT_STRATEGY_OPTIONS } from '../outbound-form-constants';

interface SockoptFormProps {
  outboundTags?: string[];
  disabledTags?: ReadonlySet<string>;
  dialerProxyMode?: 'select' | 'text';
  dialerProxyPlaceholder?: string;
  dialerProxyHint?: string;
  // Only valid where outboundTags is the set the dial actually resolves against.
  warnMissingDialerProxy?: boolean;
  forFreedom?: boolean;
}

// Freedom's own card writes the domain strategy into this same sockopt, and the core refuses
// a freedom outbound with an address and port strategy, so neither is offered there.
export default function SockoptForm({
  outboundTags,
  disabledTags,
  dialerProxyMode = 'select',
  dialerProxyPlaceholder,
  dialerProxyHint,
  warnMissingDialerProxy = false,
  forFreedom = false,
}: SockoptFormProps) {
  const { t } = useTranslation();
  const uid = useId();
  const { control, setValue } = useFormContext();
  const sockopt = useWatch({ control, name: 'streamSettings.sockopt' });
  const hasSockopt = !!sockopt;
  const dialerProxy = (useWatch({ control, name: 'streamSettings.sockopt.dialerProxy' }) ??
    '') as string;
  const happyEyeballs = useWatch({ control, name: 'streamSettings.sockopt.happyEyeballs' });
  const hasHe = happyEyeballs != null;
  // Unknown tags (still loading) must not read as missing, so only warn on a real list.
  const dialerProxyMissing =
    dialerProxyMode === 'select' &&
    warnMissingDialerProxy &&
    !!dialerProxy &&
    !!outboundTags &&
    !outboundTags.includes(dialerProxy);
  const dialerProxyOptions = outboundTagOptions(
    Array.from(new Set([...(outboundTags ?? []), dialerProxy].filter(Boolean))),
    disabledTags,
    t('disabled'),
  );
  return (
    <>
      <Form.Item label={t('pages.xray.outboundForm.sockopts')} htmlFor={`${uid}-sockopt`}>
        <Switch
          id={`${uid}-sockopt`}
          checked={hasSockopt}
          onChange={(checked) => {
            setValue('streamSettings.sockopt', checked ? newSockoptSettings() : undefined);
          }}
        />
      </Form.Item>
      {hasSockopt && (
        <>
          <FormField
            label={t('pages.inbounds.form.dialerProxy')}
            name={['streamSettings', 'sockopt', 'dialerProxy']}
            tooltip={dialerProxyHint ?? t('pages.xray.outboundForm.dialerProxyHint')}
            extra={
              dialerProxyMissing && (
                <Typography.Text type="warning">
                  {t('pages.xray.outboundForm.dialerProxyMissing')}
                </Typography.Text>
              )
            }
          >
            {dialerProxyMode === 'text' ? (
              <Input allowClear placeholder={dialerProxyPlaceholder} />
            ) : (
              <Select
                allowClear
                showSearch
                placeholder={t('pages.xray.outboundForm.dialerProxyPlaceholder')}
                options={dialerProxyOptions}
              />
            )}
          </FormField>
          {!forFreedom && (
            <FormField
              label={t('pages.xray.wireguard.domainStrategy')}
              name={['streamSettings', 'sockopt', 'domainStrategy']}
            >
              <Select
                options={Object.values(DOMAIN_STRATEGY_OPTION).map((v) => ({
                  value: v,
                  label: v,
                }))}
              />
            </FormField>
          )}
          {!forFreedom && (
            <FormField
              label={t('pages.inbounds.form.addressPortStrategy')}
              name={['streamSettings', 'sockopt', 'addressPortStrategy']}
            >
              <Select options={ADDRESS_PORT_STRATEGY_OPTIONS} />
            </FormField>
          )}
          <FormField
            label={t('pages.xray.outboundForm.keepAliveInterval')}
            name={['streamSettings', 'sockopt', 'tcpKeepAliveInterval']}
          >
            <InputNumber min={-2_147_483_648} max={2_147_483_647} precision={0} />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.tcpFastOpen')}
            name={['streamSettings', 'sockopt', 'tcpFastOpen']}
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.multipathTcp')}
            name={['streamSettings', 'sockopt', 'tcpMptcp']}
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.penetrate')}
            name={['streamSettings', 'sockopt', 'penetrate']}
            valueProp="checked"
          >
            <Switch />
          </FormField>
          <FormField
            label={t('pages.xray.outboundForm.markFwmark')}
            name={['streamSettings', 'sockopt', 'mark']}
          >
            <InputNumber min={0} />
          </FormField>
          <FormField
            label={t('pages.xray.outboundForm.interface')}
            name={['streamSettings', 'sockopt', 'interface']}
          >
            <Input />
          </FormField>
          <FormField label="TProxy" name={['streamSettings', 'sockopt', 'tproxy']}>
            <Select
              options={[
                { value: 'off', label: 'off' },
                { value: 'redirect', label: 'redirect' },
                { value: 'tproxy', label: 'tproxy' },
              ]}
            />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.tcpCongestion')}
            name={['streamSettings', 'sockopt', 'tcpcongestion']}
          >
            <AutoComplete
              allowClear
              options={Object.values(TCP_CONGESTION_OPTION).map((v) => ({ value: v, label: v }))}
              placeholder={t('pages.inbounds.form.systemDefault')}
            />
          </FormField>
          <FormField
            label={t('pages.xray.outboundForm.tcpUserTimeoutMs')}
            name={['streamSettings', 'sockopt', 'tcpUserTimeout']}
          >
            <InputNumber min={0} />
          </FormField>
          <FormField
            label={t('pages.xray.outboundForm.tcpKeepAliveIdleS')}
            name={['streamSettings', 'sockopt', 'tcpKeepAliveIdle']}
          >
            <InputNumber min={-2_147_483_648} max={2_147_483_647} precision={0} />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.tcpMaxSeg')}
            name={['streamSettings', 'sockopt', 'tcpMaxSeg']}
          >
            <InputNumber min={0} />
          </FormField>
          <FormField
            label={t('pages.inbounds.form.tcpWindowClamp')}
            name={['streamSettings', 'sockopt', 'tcpWindowClamp']}
            tooltip={t('pages.inbounds.form.tcpWindowClampHint')}
          >
            <InputNumber min={0} />
          </FormField>
          <Form.Item label="Happy Eyeballs" htmlFor={`${uid}-happyEyeballs`}>
            <Switch
              id={`${uid}-happyEyeballs`}
              checked={hasHe}
              onChange={(v) => {
                setValue(
                  'streamSettings.sockopt.happyEyeballs',
                  v ? newHappyEyeballs() : undefined,
                );
              }}
            />
          </Form.Item>
          {hasHe && (
            <>
              <FormField
                label={t('pages.inbounds.form.tryDelayMs')}
                name={['streamSettings', 'sockopt', 'happyEyeballs', 'tryDelayMs']}
              >
                <InputNumber min={0} placeholder="0 (disabled) — 250 recommended" />
              </FormField>
              <FormField
                label={t('pages.inbounds.form.prioritizeIPv6')}
                name={['streamSettings', 'sockopt', 'happyEyeballs', 'prioritizeIPv6']}
                valueProp="checked"
              >
                <Switch />
              </FormField>
              <FormField
                label={t('pages.inbounds.form.interleave')}
                name={['streamSettings', 'sockopt', 'happyEyeballs', 'interleave']}
              >
                <InputNumber min={1} />
              </FormField>
              <FormField
                label={t('pages.inbounds.form.maxConcurrentTry')}
                name={['streamSettings', 'sockopt', 'happyEyeballs', 'maxConcurrentTry']}
              >
                <InputNumber min={0} />
              </FormField>
            </>
          )}
          <FormField name={['streamSettings', 'sockopt', 'customSockopt']} noStyle>
            <SockoptCustomField />
          </FormField>
        </>
      )}
    </>
  );
}
