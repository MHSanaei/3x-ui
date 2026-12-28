import { memo } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Popover, Tag } from 'antd';

import { SizeFormatter } from '@/utils';

interface Props {
  up?: number | null;
  down?: number | null;
  showDirections?: boolean;
  cap?: number | null;
}

const validCounter = (value: number | null | undefined): value is number =>
  typeof value === 'number' && Number.isFinite(value) && value >= 0;

// The core reports sampled wire-byte counters, not a hard cap or live-session data.
export default memo(function TsubasaRecordedTraffic({
  up,
  down,
  cap,
  showDirections = false,
}: Props) {
  const { t } = useTranslation();
  const available = validCounter(up) && validCounter(down);
  const total = available ? SizeFormatter.sizeFormat(up + down) : null;
  const capped = validCounter(cap) && cap > 0;
  const exhausted = available && capped && (up >= cap || down >= cap - up);
  const label = available
    ? `${t('pages.inbounds.tsubasa.recordedTraffic')}: ${total}`
    : t('pages.inbounds.tsubasa.recordedUnavailable');
  const detail = (
    <div>
      {available && (
        <div>
          ↑ {SizeFormatter.sizeFormat(up)} / ↓ {SizeFormatter.sizeFormat(down)}
        </div>
      )}
      {capped && (
        <div>
          {t('pages.inbounds.tsubasa.quotaCap')}: {SizeFormatter.sizeFormat(cap)}
        </div>
      )}
      <div>{t('pages.inbounds.tsubasa.recordedTrafficHelp')}</div>
      {capped && <div>{t('pages.inbounds.tsubasa.quotaBytesHelp')}</div>}
    </div>
  );
  return (
    <div>
      <Popover content={detail} trigger={['hover', 'focus', 'click']} placement="top">
        <Button
          type="default"
          size="small"
          style={{
            maxWidth: '100%',
            height: 'auto',
            whiteSpace: 'normal',
            overflowWrap: 'anywhere',
          }}
          onClick={(event) => event.stopPropagation()}
        >
          {label}
          {showDirections &&
            available &&
            ` (↑ ${SizeFormatter.sizeFormat(up)} / ↓ ${SizeFormatter.sizeFormat(down)})`}
        </Button>
      </Popover>
      {capped && (
        <div>
          {t('pages.inbounds.tsubasa.quotaCap')}: {SizeFormatter.sizeFormat(cap)}
        </div>
      )}
      {exhausted && <Tag color="orange">{t('pages.inbounds.tsubasa.quotaExhausted')}</Tag>}
    </div>
  );
});
