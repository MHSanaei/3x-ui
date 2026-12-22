import { useId, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Form, Input, InputNumber, Select, Space, Switch } from 'antd';
import { MinusOutlined, PlusOutlined } from '@ant-design/icons';
import { useFieldArray, useFormContext } from 'react-hook-form';

import { selectTagRender } from '@/components/form';
import { FormField } from '@/components/form/rhf';

interface StringListProps {
  name: string[];
  label: ReactNode;
  tooltip?: string;
  placeholder: (index: number) => string;
}

function StringList({ name, label, tooltip, placeholder }: StringListProps) {
  const { t } = useTranslation();
  const labelId = useId();
  const { control } = useFormContext();
  const { fields, append, remove } = useFieldArray({ control, name: name.join('.') });
  return (
    <Form.Item label={<span id={labelId}>{label}</span>} tooltip={tooltip}>
      <Button aria-label={t('add')} size="small" onClick={() => append('')}>
        <PlusOutlined aria-hidden />
      </Button>
      {fields.map((field, j) => (
        <Space.Compact key={field.id} block className="mt-4">
          <FormField name={[...name, j]} noStyle>
            <Input
              aria-labelledby={labelId}
              aria-describedby={tooltip ? `${labelId}-hint` : undefined}
              placeholder={placeholder(j)}
            />
          </FormField>
          <Button aria-label={t('remove')} size="small" onClick={() => remove(j)}>
            <MinusOutlined aria-hidden />
          </Button>
        </Space.Compact>
      ))}
      {tooltip && (
        <span id={`${labelId}-hint`} hidden>
          {tooltip}
        </span>
      )}
    </Form.Item>
  );
}

// Named autoSystemWfpBlockLeak values of xray-core 26.11.9 (#7315); ports, port ranges
// and a CIDR prefix ("1.1.1.0/24:53") are typed, and the core validates them at save.
const WFP_BLOCK_LEAK_OPTIONS = [
  'all',
  'allexceptlan',
  'dns',
  'windnsclient',
  'misconfigtun',
  'tcp',
  'udp',
  'icmp',
].map((value) => ({ value, label: value }));

export default function TunFields() {
  const { t } = useTranslation();
  return (
    <>
      <FormField name={['settings', 'name']} label={t('pages.inbounds.info.interfaceName')}>
        <Input placeholder="xray0" />
      </FormField>
      <FormField
        name={['settings', 'desc']}
        label={t('pages.inbounds.form.tunDesc')}
        tooltip={t('pages.inbounds.form.tunDescTooltip')}
      >
        <Input id="tun-desc" placeholder="Wintun" />
      </FormField>
      <FormField
        name={['settings', 'guid']}
        label={t('pages.inbounds.form.tunGuid')}
        tooltip={t('pages.inbounds.form.tunGuidTooltip')}
      >
        <Input id="tun-guid" placeholder="xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx" />
      </FormField>
      <FormField name={['settings', 'mtu']} label="MTU">
        <InputNumber min={0} />
      </FormField>
      <StringList
        name={['settings', 'gateway']}
        label={t('pages.inbounds.info.gateway')}
        placeholder={(j) => (j === 0 ? '10.0.0.1/16' : 'fc00::1/64')}
      />
      <StringList
        name={['settings', 'dns']}
        label="DNS"
        placeholder={(j) => (j === 0 ? '1.1.1.1' : '8.8.8.8')}
      />
      <FormField name={['settings', 'userLevel']} label={t('pages.xray.tun.userLevel')}>
        <InputNumber min={0} />
      </FormField>
      <StringList
        name={['settings', 'autoSystemRoutingTable']}
        label={t('pages.inbounds.info.autoSystemRoutes')}
        tooltip={t('pages.inbounds.form.autoSystemRoutesTooltip')}
        placeholder={(j) => (j === 0 ? '0.0.0.0/0' : '::/0')}
      />
      <FormField
        name={['settings', 'autoOutboundsInterface']}
        label={t('pages.inbounds.form.autoOutboundsInterface')}
        tooltip={t('pages.inbounds.form.autoOutboundsInterfaceTooltip')}
      >
        <Input placeholder="auto" />
      </FormField>
      <FormField
        name={['settings', 'autoSystemDnsToGateway']}
        label={t('pages.inbounds.form.autoSystemDnsToGateway')}
        tooltip={t('pages.inbounds.form.autoSystemDnsToGatewayTooltip')}
        valueProp="checked"
      >
        <Switch id="tun-auto-dns-gateway" />
      </FormField>
      <FormField
        name={['settings', 'autoSystemWfpBlockLeak']}
        label={t('pages.inbounds.form.autoSystemWfpBlockLeak')}
        tooltip={t('pages.inbounds.form.autoSystemWfpBlockLeakTooltip')}
      >
        <Select
          id="tun-wfp-block-leak"
          mode="tags"
          tagRender={selectTagRender}
          tokenSeparators={[',', ' ']}
          allowClear
          options={WFP_BLOCK_LEAK_OPTIONS}
        />
      </FormField>
    </>
  );
}
