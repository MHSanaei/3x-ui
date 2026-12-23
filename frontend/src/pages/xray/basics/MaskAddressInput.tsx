import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { AutoComplete, Typography } from 'antd';

import { MASK_ADDRESS } from './constants';

// app/log/log.go: a preset, or the bits to keep of an IPv4 address and optionally of an IPv6 one.
function isMaskAddress(value: string): boolean {
  if (value === '' || MASK_ADDRESS.includes(value)) return true;
  const lengths = /^\/?(\d+)(?:\+\/?(\d+))?$/.exec(value);
  if (!lengths) return false;
  const ipv4 = Number(lengths[1]);
  return ipv4 % 8 === 0 && ipv4 <= 32 && Number(lengths[2] ?? 0) <= 128;
}

interface MaskAddressInputProps {
  value: string;
  onChange: (value: string) => void;
  'aria-labelledby'?: string;
}

// An unfinished entry stays here: the core does not start with a mask it cannot read.
export default function MaskAddressInput({ value, onChange, ...aria }: MaskAddressInputProps) {
  const { t } = useTranslation();
  const [draft, setDraft] = useState<string | null>(null);
  return (
    <>
      <AutoComplete
        {...aria}
        value={draft ?? value}
        style={{ width: '100%' }}
        placeholder={t('empty')}
        allowClear
        status={draft === null ? undefined : 'error'}
        options={MASK_ADDRESS.map((preset) => ({ value: preset }))}
        onChange={(next: string | undefined) => {
          const mask = (next ?? '').trim();
          const valid = isMaskAddress(mask);
          setDraft(valid ? null : (next ?? ''));
          if (valid) onChange(mask);
        }}
      />
      {draft !== null && (
        <Typography.Text type="danger">{t('pages.xray.maskAddressInvalid')}</Typography.Text>
      )}
    </>
  );
}
