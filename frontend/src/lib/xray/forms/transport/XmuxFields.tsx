import { useId } from 'react';
import { useTranslation } from 'react-i18next';
import { Form, Input, InputNumber, Switch } from 'antd';
import { useFormContext, useWatch } from 'react-hook-form';

import { FormField } from '@/components/form/rhf';
import { int32RangeUpper } from '@/lib/xray/stream-wire-normalize';
import { XMUX_KEEP_ALIVE_SECONDS, type XHttpXmux } from '@/schemas/protocols/stream/xhttp';

/** The six xmux keys at `base`, a dotted form path. */
export function XmuxFields({ base }: { base: string }) {
  const { t } = useTranslation();
  const { getValues, setValue } = useFormContext();

  // The core refuses a block with both limits, so setting one clears the other.
  function replaceLimit(value: unknown, other: string, cleared: unknown) {
    if (int32RangeUpper(value) <= 0) return;
    if (int32RangeUpper(getValues(`${base}.${other}`)) > 0) setValue(`${base}.${other}`, cleared);
  }

  return (
    <>
      <FormField
        label={t('pages.xray.outboundForm.maxConcurrency')}
        name={`${base}.maxConcurrency`}
        onAfterChange={(value) => replaceLimit(value, 'maxConnections', 0)}
      >
        <Input placeholder="16-32" />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.maxConnections')}
        name={`${base}.maxConnections`}
        onAfterChange={(value) => replaceLimit(value, 'maxConcurrency', '')}
      >
        <Input placeholder="0" />
      </FormField>
      <FormField label={t('pages.xray.outboundForm.maxReuseTimes')} name={`${base}.cMaxReuseTimes`}>
        <Input />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.maxRequestTimes')}
        name={`${base}.hMaxRequestTimes`}
      >
        <Input placeholder="600-900" />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.maxReusableSecs')}
        name={`${base}.hMaxReusableSecs`}
      >
        <Input placeholder="1800-3000" />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.keepAlivePeriod')}
        name={`${base}.hKeepAlivePeriod`}
      >
        <InputNumber
          min={-XMUX_KEEP_ALIVE_SECONDS}
          max={XMUX_KEEP_ALIVE_SECONDS}
          precision={0}
          style={{ width: '100%' }}
        />
      </FormField>
    </>
  );
}

/** An xmux block that exists only while its switch is on; `defaults` are what the core uses without one. */
export function XmuxSection({ base, defaults }: { base: string; defaults: XHttpXmux }) {
  const id = useId();
  const { control, setValue, unregister } = useFormContext();
  const enabled = useWatch({ control, name: base }) != null;
  return (
    <>
      <Form.Item label="XMUX" htmlFor={id}>
        <Switch
          id={id}
          checked={enabled}
          onChange={(on) => {
            if (on) setValue(base, { ...defaults }, { shouldDirty: true });
            else unregister(base);
          }}
        />
      </Form.Item>
      {enabled && <XmuxFields base={base} />}
    </>
  );
}
