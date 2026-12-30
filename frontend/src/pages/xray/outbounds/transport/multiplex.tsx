import { useTranslation } from 'react-i18next';
import { InputNumber, Select, Switch } from 'antd';
import { useFormContext, useWatch } from 'react-hook-form';

import { FormField } from '@/components/form/rhf';
import { multiplexScope } from '@/lib/xray/multiplex';

interface MultiplexFormProps {
  protocol: string;
  network: string;
  flow?: string;
}

export default function MultiplexForm({ protocol, network, flow = '' }: MultiplexFormProps) {
  const { t } = useTranslation();
  const { control } = useFormContext();
  const enabled = !!useWatch({ control, name: 'multiplex.enabled' });
  const scope = multiplexScope(protocol, flow, network);
  if (!scope) return null;
  // The core refuses "skip" on XDRIVE, which has no connection outside the multiplexed one.
  const udp443 = network === 'xdrive' ? ['reject', 'allow'] : ['reject', 'allow', 'skip'];
  return (
    <>
      <FormField
        label={t('pages.xray.outboundForm.multiplex')}
        tooltip={t('pages.xray.outboundForm.multiplexHint')}
        name={['multiplex', 'enabled']}
        valueProp="checked"
      >
        <Switch />
      </FormField>
      {enabled && (
        <>
          {scope === 'all' && (
            <>
              <FormField
                label={t('pages.xray.outboundForm.maxInnerConns')}
                tooltip={t('pages.xray.outboundForm.maxInnerConnsHint')}
                name={['multiplex', 'maxInnerConns']}
              >
                <InputNumber min={0} max={32767} precision={0} />
              </FormField>
              <FormField
                label={t('pages.xray.outboundForm.maxReuseTimes')}
                name={['multiplex', 'maxReuseTimes']}
              >
                <InputNumber min={0} precision={0} placeholder="1024" />
              </FormField>
            </>
          )}
          <FormField
            label={t('pages.xray.outboundForm.xudpMaxInnerConns')}
            name={['multiplex', 'xudpMaxInnerConns']}
          >
            <InputNumber min={0} max={32767} precision={0} />
          </FormField>
          <FormField
            label={t('pages.xray.outboundForm.xudpMaxReuseTimes')}
            name={['multiplex', 'xudpMaxReuseTimes']}
          >
            <InputNumber min={0} precision={0} placeholder="1024" />
          </FormField>
          <FormField
            label={t('pages.settings.subFormats.xudpUdp443')}
            name={['multiplex', 'xudpProxyUDP443']}
          >
            <Select options={udp443.map((v) => ({ value: v, label: v }))} />
          </FormField>
        </>
      )}
    </>
  );
}
