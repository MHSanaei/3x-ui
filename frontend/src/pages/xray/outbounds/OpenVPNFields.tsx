import { Form, Input, Segmented, Switch, Upload, message } from 'antd';
import { useState } from 'react';
import { useFormContext } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import FormField from '@/components/form/rhf/FormField';
import type { OutboundFormValues } from '@/schemas/forms/outbound-form';
import { MAX_OPENVPN_PROFILE_BYTES } from '@/schemas/protocols/outbound/openvpn';

export default function OpenVPNFields() {
  const { t } = useTranslation();
  const form = useFormContext<OutboundFormValues>();
  const [mode, setMode] = useState<'paste' | 'file'>('paste');
  const [messages, holder] = message.useMessage();

  return (
    <>
      {holder}
      <Form.Item label={t('pages.xray.openvpnInput')}>
        <Segmented
          options={[
            { label: t('pages.xray.openvpnPaste'), value: 'paste' },
            { label: t('pages.xray.openvpnUpload'), value: 'file' },
          ]}
          value={mode}
          onChange={setMode}
        />
      </Form.Item>
      {mode === 'file' && (
        <Form.Item>
          <Upload.Dragger
            accept=".ovpn"
            maxCount={1}
            showUploadList={false}
            beforeUpload={async (file) => {
              if (
                !file.name.toLowerCase().endsWith('.ovpn') ||
                file.size > MAX_OPENVPN_PROFILE_BYTES
              ) {
                messages.error(t('pages.xray.openvpnInvalidProfile'));
                return Upload.LIST_IGNORE;
              }
              try {
                const text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(
                  await file.arrayBuffer(),
                );
                if (!text.trim() || form.getValues('protocol') !== 'openvpn') {
                  messages.error(t('pages.xray.openvpnInvalidProfile'));
                } else {
                  form.setValue('settings.profile', text, {
                    shouldDirty: true,
                    shouldValidate: true,
                  });
                }
              } catch {
                messages.error(t('pages.xray.openvpnInvalidProfile'));
              }
              return Upload.LIST_IGNORE;
            }}
          >
            {t('pages.xray.openvpnChooseFile')}
          </Upload.Dragger>
        </Form.Item>
      )}
      <FormField name="settings.profile" label={t('pages.xray.openvpnProfile')}>
        <Input.TextArea rows={7} autoComplete="off" spellCheck={false} />
      </FormField>
      <FormField name="settings.username" label={t('username')}>
        <Input autoComplete="off" />
      </FormField>
      <FormField name="settings.password" label={t('password')}>
        <Input.Password autoComplete="new-password" allowClear />
      </FormField>
      <FormField
        name="settings.disabled"
        label={t('pages.xray.openvpnDisabled')}
        valueProp="checked"
      >
        <Switch />
      </FormField>
    </>
  );
}
