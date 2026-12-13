import { Button, Input, Select, Space, Switch, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import names from '../../../../internal/smproxy/headers.json';

type Header = { name: string; value: string };
export default function SMProxySettingsContent({
  allSetting,
  updateSetting,
}: {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}) {
  const { t, i18n } = useTranslation();
  let headers: Header[] = [];
  try {
    const parsed: unknown = JSON.parse(allSetting.subSMProxyHeaders || '[]');
    if (Array.isArray(parsed)) headers = parsed;
  } catch {
    /* The backend validates persisted values. */
  }
  const update = (next: Header[]) => updateSetting({ subSMProxyHeaders: JSON.stringify(next) });
  return (
    <>
      <SettingListItem
        title={t('pages.settings.smproxyDetect')}
        description={t('pages.settings.smproxyDetectHint')}
      >
        <Switch
          checked={allSetting.subSMProxyAutoDetect}
          onChange={(v) => updateSetting({ subSMProxyAutoDetect: v })}
        />
      </SettingListItem>
      <SettingListItem
        title={t('pages.settings.smproxyCrypt')}
        description={t('pages.settings.smproxyCryptHint')}
      >
        <Switch
          checked={allSetting.subSMProxyLinkEnable}
          onChange={(v) => updateSetting({ subSMProxyLinkEnable: v })}
        />
      </SettingListItem>
      <Typography.Paragraph type="secondary">
        {t('pages.settings.smproxyHeadersHint')}
      </Typography.Paragraph>
      <Space orientation="vertical" style={{ width: '100%' }}>
        {headers.map((header, i) => (
          <div key={i} style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
            <Select
              aria-label={t('pages.settings.smproxyHeaderName')}
              showSearch
              style={{ minWidth: 230, flex: 1 }}
              value={header.name}
              options={names.map((value) => ({
                value,
                label: value,
                disabled: headers.some((h, n) => n !== i && h.name === value),
              }))}
              onChange={(name) => update(headers.map((h, n) => (n === i ? { ...h, name } : h)))}
            />
            <Input.TextArea
              aria-label={t('pages.settings.smproxyHeaderValue')}
              style={{ minWidth: 180, flex: 2 }}
              autoSize={{ minRows: 1, maxRows: 5 }}
              value={header.value}
              onChange={(e) =>
                update(headers.map((h, n) => (n === i ? { ...h, value: e.target.value } : h)))
              }
            />
            <Button onClick={() => update(headers.filter((_, n) => n !== i))}>{t('remove')}</Button>
          </div>
        ))}
        <Button
          disabled={headers.length >= 64}
          onClick={() =>
            update([
              ...headers,
              {
                name: names.find((name) => !headers.some((h) => h.name === name)) || 's-providerid',
                value: '',
              },
            ])
          }
        >
          {t('pages.settings.smproxyHeaderAdd')}
        </Button>
      </Space>
      <Typography.Paragraph style={{ marginTop: 16 }}>
        <a
          href={`https://docs.sanaei.dev/${i18n.language.startsWith('ru') ? 'ru/' : ''}docs/config/smproxy`}
          target="_blank"
          rel="noopener noreferrer"
        >
          {t('pages.settings.smproxyDocumentation')}
        </a>
      </Typography.Paragraph>
    </>
  );
}
