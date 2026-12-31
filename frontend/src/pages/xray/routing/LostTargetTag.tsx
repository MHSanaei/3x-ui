import { useTranslation } from 'react-i18next';
import { Tag, Tooltip } from 'antd';

export default function LostTargetTag({ target }: { target?: string }) {
  const { t } = useTranslation();
  if (!target) return null;
  return (
    <Tooltip title={t('pages.xray.rules.targetUnavailable', { tag: target })}>
      <Tag color="warning">{t('pages.xray.outbound.unavailable')}</Tag>
    </Tooltip>
  );
}
