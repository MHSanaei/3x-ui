import { useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Card, Segmented, theme } from 'antd';
import { ArrowDownOutlined, ArrowUpOutlined } from '@ant-design/icons';

import { SizeFormatter } from '@/utils';
import { Sparkline } from '@/components/viz';
import { setSpeedUnit, useSpeedFormatter, useSpeedUnit } from '@/hooks/useSpeedUnit';
import type { Status } from '@/models/status';
import { mean, peak } from './useOverviewHistory';

interface ThroughputCardProps {
  status: Status;
  up: number[];
  down: number[];
  labels: string[];
  isMobile: boolean;
}

export default function ThroughputCard({
  status,
  up,
  down,
  labels,
  isMobile,
}: ThroughputCardProps) {
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const accent = token.colorPrimary;
  const downColor = token.colorTextTertiary;
  const available = status.metricAvailable('netTraffic');
  const formatSpeed = useSpeedFormatter();
  const speedUnit = useSpeedUnit();

  const referenceLines = useMemo(
    () => [
      { y: status.netIO.down, color: downColor, dash: '2 4' },
      { y: status.netIO.up, color: accent, dash: '2 4' },
    ],
    [status.netIO.up, status.netIO.down, accent, downColor],
  );

  return (
    <Card hoverable className="ov-wide-card" styles={{ body: { padding: 0 } }}>
      {!available && (
        <Alert
          type="warning"
          showIcon
          title={t('pages.settings.networkTrafficUnavailable')}
          description={status.networkInterface?.error}
        />
      )}
      {status.networkInterface?.name && available && (
        <div className="ov-sub" style={{ padding: '8px 16px 0' }}>
          {status.networkInterface.name}
        </div>
      )}
      <div className="ov-wide-head">
        <div>
          <div className="ov-kicker">{t('pages.index.overallSpeed')}</div>
          <div className="ov-sub">
            {`${t('pages.index.throughputSub')} · ${t('pages.index.peak')} `}
            <bdi>{formatSpeed(peak(down))}</bdi>
          </div>
        </div>
        <div className="ov-wide-legend">
          <div className="ov-legend-label">
            <ArrowUpOutlined aria-hidden style={{ color: accent }} />
            {t('pages.index.upload')}
            <span className="ov-legend-num" dir="ltr">
              {available ? formatSpeed(status.netIO.up) : '—'}
            </span>
          </div>
          <div className="ov-legend-label">
            <ArrowDownOutlined aria-hidden style={{ color: downColor }} />
            {t('pages.index.download')}
            <span className="ov-legend-num" dir="ltr">
              {available ? formatSpeed(status.netIO.down) : '—'}
            </span>
          </div>
        </div>
        <Segmented
          size="small"
          aria-label={t('pages.index.speedUnit')}
          value={speedUnit}
          options={[
            { value: 'bytes', label: 'B/s' },
            { value: 'bits', label: 'bit/s' },
          ]}
          onChange={setSpeedUnit}
        />
      </div>

      <div className="ov-wide-chart">
        <Sparkline
          data={available ? up : []}
          data2={available ? down : []}
          labels={labels}
          height={isMobile ? 140 : 186}
          strokeWidth={1.75}
          fillOpacity={0.24}
          showTooltip
          showLegend={false}
          valueMax={null}
          stroke={accent}
          stroke2={downColor}
          name1={t('pages.index.upload')}
          name2={t('pages.index.download')}
          yFormatter={formatSpeed}
          referenceLines={referenceLines}
        />
      </div>

      <div className="ov-wide-foot">
        <div>
          <div className="ov-kicker">{t('pages.index.sent')}</div>
          <div className="ov-foot-value">
            <bdi>{available ? SizeFormatter.sizeFormat(status.netTraffic.sent) : '—'}</bdi>
          </div>
        </div>
        <span className="ov-foot-sep" />
        <div>
          <div className="ov-kicker">{t('pages.index.received')}</div>
          <div className="ov-foot-value">
            <bdi>{available ? SizeFormatter.sizeFormat(status.netTraffic.recv) : '—'}</bdi>
          </div>
        </div>
        <span className="ov-foot-sep" />
        <div>
          <div className="ov-kicker">{t('pages.index.avgWindow')}</div>
          <div className="ov-foot-value">
            <span className="ov-foot-part" dir="ltr">{`↑ ${formatSpeed(mean(up))}`}</span>{' '}
            <span className="ov-foot-part" dir="ltr">{`↓ ${formatSpeed(mean(down))}`}</span>
          </div>
        </div>
      </div>
    </Card>
  );
}
