import { Alert, Switch } from 'antd';
import { useTranslation } from 'react-i18next';

import { RemarkTemplateField } from '@/components/form';
import { SettingListItem } from '@/components/ui';
import type { AllSetting } from '@/models/setting';

interface SubscriptionPlaceholderTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}

export default function SubscriptionPlaceholderTab({
  allSetting,
  updateSetting,
}: SubscriptionPlaceholderTabProps) {
  const { t } = useTranslation();

  return (
    <>
      <Alert
        type="info"
        showIcon
        style={{ margin: '4px 20px 12px' }}
        title={t('pages.settings.subPlaceholder')}
        description={t('pages.settings.subPlaceholderIntro')}
      />
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subPlaceholderEnable')}
        description={t('pages.settings.subPlaceholderEnableDesc')}
      >
        <Switch
          aria-label={t('pages.settings.subPlaceholderEnable')}
          checked={allSetting.subPlaceholderEnable}
          onChange={(v) => updateSetting({ subPlaceholderEnable: v })}
        />
      </SettingListItem>
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subPlaceholderExpiredTemplate')}
        description={t('pages.settings.subPlaceholderExpiredTemplateDesc')}
      >
        <RemarkTemplateField
          value={allSetting.subPlaceholderExpiredTemplate}
          onChange={(v) => updateSetting({ subPlaceholderExpiredTemplate: v })}
          maxLength={256}
        />
      </SettingListItem>
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subPlaceholderDepletedTemplate')}
        description={t('pages.settings.subPlaceholderDepletedTemplateDesc')}
      >
        <RemarkTemplateField
          value={allSetting.subPlaceholderDepletedTemplate}
          onChange={(v) => updateSetting({ subPlaceholderDepletedTemplate: v })}
          maxLength={256}
        />
      </SettingListItem>
      <SettingListItem
        paddings="small"
        title={t('pages.settings.subPlaceholderDisabledTemplate')}
        description={t('pages.settings.subPlaceholderDisabledTemplateDesc')}
      >
        <RemarkTemplateField
          value={allSetting.subPlaceholderDisabledTemplate}
          onChange={(v) => updateSetting({ subPlaceholderDisabledTemplate: v })}
          maxLength={256}
        />
      </SettingListItem>
    </>
  );
}
