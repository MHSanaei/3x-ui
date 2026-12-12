import { ClockCircleOutlined, LaptopOutlined } from '@ant-design/icons';
import { Typography } from 'antd';
import { useTranslation } from 'react-i18next';

import { formatRelative } from './subPageModel';
import type { SubDevice } from './subPageModel';

interface SubDevicesProps {
  devices: SubDevice[];
  lang: string;
}

/**
 * The sub page's recent-devices card: the addresses this account recently
 * connected from, newest first. Renders nothing while there is no history.
 */
export default function SubDevices({ devices, lang }: SubDevicesProps) {
  const { t } = useTranslation();
  if (devices.length === 0) return null;
  const now = Date.now();
  return (
    <section className="sub-devices" aria-label={t('subscription.devices')}>
      <Typography.Text className="sub-devices-title" type="secondary">
        <LaptopOutlined aria-hidden />
        {t('subscription.devices')}
      </Typography.Text>
      <ul className="sub-devices-list">
        {devices.map((device) => (
          <li key={device.ip} className="sub-devices-row">
            <span className="sub-devices-ip">{device.ip}</span>
            <span className="sub-devices-seen">
              <ClockCircleOutlined aria-hidden />
              {formatRelative(device.lastSeenMs, now, lang)}
            </span>
          </li>
        ))}
      </ul>
    </section>
  );
}
