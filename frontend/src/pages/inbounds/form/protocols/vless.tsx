import { NativeSelect } from '@/components/form/NativeSelect';
import { useState, useId } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Form, Input, InputNumber, Space, Typography } from 'antd';
import { Controller, useFormContext } from 'react-hook-form';

import { FormField } from '@/components/form/rhf';
import {
  VLESS_AUTH_LABEL_KEYS,
  VLESS_RTT_LABEL_KEYS,
  type VlessAuthKind,
  type VlessRttMode,
} from '@/lib/xray/vless-encryption';

interface VlessFieldsProps {
  saving: boolean;
  selectedVlessAuth: string;
  vlessAuthKind: VlessAuthKind | null;
  vlessRttMode: VlessRttMode | null;
  visionCapable: boolean;
  getNewVlessEnc: (kind: VlessAuthKind, rttMode: VlessRttMode) => void;
  onChangeVlessRttMode: (mode: VlessRttMode) => void;
  clearVlessEnc: () => void;
}

export default function VlessFields({
  saving,
  selectedVlessAuth,
  vlessAuthKind,
  vlessRttMode,
  visionCapable,
  getNewVlessEnc,
  onChangeVlessRttMode,
  clearVlessEnc,
}: VlessFieldsProps) {
  const { t } = useTranslation();
  const uid = useId();
  const { control } = useFormContext();
  const [authKind, setAuthKind] = useState<VlessAuthKind>(vlessAuthKind ?? 'x25519');
  const [rttMode, setRttMode] = useState<VlessRttMode>(vlessRttMode ?? '0rtt');

  const [syncedAuthKind, setSyncedAuthKind] = useState(vlessAuthKind);
  if (vlessAuthKind !== syncedAuthKind) {
    setSyncedAuthKind(vlessAuthKind);
    setAuthKind(vlessAuthKind ?? 'x25519');
  }

  const [syncedRttMode, setSyncedRttMode] = useState(vlessRttMode);
  if (vlessRttMode !== syncedRttMode) {
    setSyncedRttMode(vlessRttMode);
    setRttMode(vlessRttMode ?? '0rtt');
  }

  const authOptions = (Object.entries(VLESS_AUTH_LABEL_KEYS) as [VlessAuthKind, string][]).map(
    ([value, labelKey]) => ({ value, label: t(labelKey) }),
  );
  const rttOptions = (Object.entries(VLESS_RTT_LABEL_KEYS) as [VlessRttMode, string][]).map(
    ([value, labelKey]) => ({ value, label: t(labelKey) }),
  );

  return (
    <>
      <FormField name={['settings', 'decryption']} label={t('pages.inbounds.decryption')}>
        <Input />
      </FormField>
      <FormField name={['settings', 'encryption']} label={t('pages.inbounds.encryption')}>
        <Input />
      </FormField>
      <Form.Item htmlFor={`${uid}-authKind`} label={t('pages.inbounds.vlessAuthGenerate')}>
        <div className="vless-auth-controls">
          <NativeSelect
            id={`${uid}-authKind`}
            value={authKind}
            disabled={saving}
            onChange={(v) => setAuthKind(v)}
            options={authOptions}
            style={{ flex: '1 1 180px', minWidth: 0, maxWidth: 240 }}
          />
          <Space size={8}>
            <NativeSelect
              id={`${uid}-rttMode`}
              aria-label={t('pages.inbounds.vlessRttLabel')}
              value={rttMode}
              disabled={saving}
              onChange={(v) => {
                setRttMode(v);
                onChangeVlessRttMode(v);
              }}
              options={rttOptions}
              style={{ width: 210 }}
            />
            <Button
              type="primary"
              loading={saving}
              onClick={() => getNewVlessEnc(authKind, rttMode)}
            >
              {t('pages.inbounds.vlessAuthGenerateButton')}
            </Button>
            <Button danger onClick={clearVlessEnc}>
              {t('clear')}
            </Button>
          </Space>
        </div>
        <Typography.Text type="secondary" className="vless-auth-state">
          {t('pages.inbounds.vlessAuthSelected', { auth: selectedVlessAuth })}
        </Typography.Text>
      </Form.Item>
      {visionCapable && (
        <Form.Item
          label={t('pages.inbounds.form.visionTestseed')}
          extra="Applies only to clients using the xtls-rprx-vision flow; ignored otherwise."
        >
          <Space.Compact block>
            {[900, 500, 900, 256].map((def, i) => (
              <Controller
                key={i}
                control={control}
                name={`settings.testseed.${i}`}
                defaultValue={def}
                render={({ field }) => (
                  <InputNumber
                    aria-label={`${t('pages.inbounds.form.visionTestseed')} ${i + 1}`}
                    min={i % 2}
                    style={{ width: '25%' }}
                    value={field.value as number}
                    onChange={field.onChange}
                    onBlur={field.onBlur}
                    ref={field.ref}
                  />
                )}
              />
            ))}
          </Space.Compact>
        </Form.Item>
      )}
    </>
  );
}
