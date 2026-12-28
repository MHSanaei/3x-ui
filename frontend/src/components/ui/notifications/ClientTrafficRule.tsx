import { InputNumber } from 'antd';
import { Trans, useTranslation } from 'react-i18next';
import type { AllSetting } from '@/models/setting';

interface Props {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}

export function ClientTrafficRule({ allSetting, updateSetting }: Props) {
  const { t } = useTranslation();
  const label = t('pages.settings.eventClientTrafficHigh');

  // An emptied field keeps the saved number: unticking the event is the off switch.
  const set = (key: 'clientTrafficAlertMB' | 'clientTrafficAlertMinutes') => (v: number | null) => {
    if (v !== null) updateSetting({ [key]: v });
  };

  return (
    <span style={{ lineHeight: '32px' }}>
      <Trans
        i18nKey="pages.settings.eventClientTrafficRule"
        components={{
          mb: (
            <InputNumber
              size="small"
              min={1}
              max={104857600}
              precision={0}
              value={allSetting.clientTrafficAlertMB}
              onChange={set('clientTrafficAlertMB')}
              aria-label={`${label} (MB)`}
              style={{ width: 96 }}
            />
          ),
          minutes: (
            <InputNumber
              size="small"
              min={1}
              max={1440}
              precision={0}
              value={allSetting.clientTrafficAlertMinutes}
              onChange={set('clientTrafficAlertMinutes')}
              aria-label={`${label} (${t('minute')})`}
              style={{ width: 72 }}
            />
          ),
        }}
      />
    </span>
  );
}
