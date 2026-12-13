import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, Segmented } from 'antd';
import { AndroidOutlined, AppleOutlined } from '@ant-design/icons';

import { APP_ICONS } from './appIcons';
import type { AppPlatform, SubApp } from './subPageModel';

interface SubAppsTabProps {
  apps: Record<AppPlatform, SubApp[]>;
  initialPlatform: AppPlatform;
  onOpen: (url: string) => void;
}

const PLATFORM_OPTIONS = [
  { value: 'android' as const, label: 'Android', icon: <AndroidOutlined aria-hidden /> },
  { value: 'ios' as const, label: 'iOS', icon: <AppleOutlined aria-hidden /> },
];

function AppIcon({ name }: { name: string }) {
  const icon = APP_ICONS[name];
  if (!icon) {
    return (
      <span className="sub-app-mark" aria-hidden="true">
        {name.charAt(0)}
      </span>
    );
  }
  if (icon.tinted) {
    const mask = `url("${icon.src}")`;
    return (
      <span className="sub-app-mark" aria-hidden="true">
        <span className="sub-app-glyph" style={{ maskImage: mask, WebkitMaskImage: mask }} />
      </span>
    );
  }
  return <img className="sub-app-logo" src={icon.src} alt="" width={32} height={32} />;
}

export default function SubAppsTab({ apps, initialPlatform, onOpen }: SubAppsTabProps) {
  const { t } = useTranslation();
  const [platform, setPlatform] = useState<AppPlatform>(initialPlatform);

  return (
    <div className="sub-apps">
      <Segmented<AppPlatform> value={platform} onChange={setPlatform} options={PLATFORM_OPTIONS} />
      <div className="sub-app-grid">
        {apps[platform].map((app) => (
          <div
            key={app.name}
            className={app.name === 'SMProxy' ? 'sub-row sub-app-smproxy' : 'sub-row'}
          >
            <AppIcon name={app.name} />
            <span className="sub-app-name">{app.name}</span>
            {app.name === 'SMProxy' &&
            (window.__SUB_PAGE_DATA__?.smproxyLinkEnable ||
              window.__SUB_PAGE_DATA__?.smproxyCryptSelected) ? (
              <Button
                size="small"
                onClick={() => {
                  const url = new URL(window.location.href);
                  url.searchParams.set('html', '1');
                  if (window.__SUB_PAGE_DATA__?.smproxyCryptSelected)
                    url.searchParams.delete('smproxy');
                  else url.searchParams.set('smproxy', 'crypt2');
                  window.location.href = url.href;
                }}
              >
                {window.__SUB_PAGE_DATA__?.smproxyCryptSelected
                  ? t('pages.clients.smproxyPlain')
                  : 'crypt2'}
              </Button>
            ) : null}
            {app.name === 'SMProxy' &&
            window.__SUB_PAGE_DATA__?.smproxyCryptSelected &&
            !app.url ? (
              <Alert type="error" title={t('pages.clients.smproxyError')} />
            ) : null}
            <Button disabled={!app.url} type="primary" size="small" onClick={() => onOpen(app.url)}>
              {t('add')}
            </Button>
          </div>
        ))}
      </div>
    </div>
  );
}
