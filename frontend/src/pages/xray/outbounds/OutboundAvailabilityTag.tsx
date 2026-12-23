import { useTranslation } from 'react-i18next';
import { Tag, Tooltip } from 'antd';

import type { OutboundRow } from './outbounds-tab-types';

export default function OutboundAvailabilityTag({ row }: { row: OutboundRow }) {
  const { t } = useTranslation();
  if (row.lostVia === undefined) return null;
  if (row.lostVia === '') return <Tag className="outbound-state">{t('disabled')}</Tag>;
  return (
    <Tooltip title={t('pages.xray.outbound.unavailableVia', { tag: row.lostVia })}>
      <Tag className="outbound-state" color="warning">
        {t('pages.xray.outbound.unavailable')}
      </Tag>
    </Tooltip>
  );
}
