import { useTranslation } from 'react-i18next';
import { Tooltip, theme } from 'antd';
import { ArrowDownOutlined, ArrowUpOutlined } from '@ant-design/icons';

import { useSpeedFormatter } from '@/hooks/useSpeedUnit';

export function NetworkSpeedValues({
  up,
  down,
  uploadFirst,
}: {
  up?: number | null;
  down?: number | null;
  uploadFirst?: boolean;
}) {
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const formatSpeed = useSpeedFormatter();
  const directions = [
    {
      rate: down,
      isUpload: false,
      label: t('pages.index.download'),
      Icon: ArrowDownOutlined,
      color: token.colorTextTertiary,
    },
    {
      rate: up,
      isUpload: true,
      label: t('pages.index.upload'),
      Icon: ArrowUpOutlined,
      color: token.colorPrimary,
    },
  ];
  return (
    <span className="node-network-speed">
      {(uploadFirst ? directions.reverse() : directions).map(
        ({ rate, label, Icon, color, isUpload }) => {
          const value =
            typeof rate === 'number' && Number.isFinite(rate) && rate >= 0
              ? formatSpeed(rate)
              : '—';
          return (
            <Tooltip key={label} title={label}>
              <span
                role="img"
                aria-label={label + ' ' + value}
                className={'node-network-direction' + (isUpload ? ' node-network-up' : '')}
                dir="ltr"
              >
                <Icon aria-hidden style={{ color }} />
                <span aria-hidden>{value}</span>
              </span>
            </Tooltip>
          );
        },
      )}
    </span>
  );
}
