import { InfoCircleOutlined } from '@ant-design/icons';
import { Badge, Tooltip } from 'antd';
import { useTranslation } from 'react-i18next';

import type { NodeTrafficCheck } from '@/generated/zod';
import { transferDefaults } from '@/schemas/node';
import './TrafficStatus.css';

const checkColors = {
  healthy: 'success',
  failed: 'error',
  pending: 'warning',
  unknown: 'default',
  disabled: 'default',
} as const;

const transferReasons = ['timeout', 'connection', 'partial', 'response', 'tester', 'route'];

interface TrafficStatusProps {
  tag?: string;
  interval?: number;
  threshold?: number;
  result?: NodeTrafficCheck | null;
  outbound?: boolean;
  managedByNode?: boolean;
}

export default function TrafficStatus({
  tag: probeTag,
  interval,
  threshold,
  result,
  outbound,
  managedByNode,
}: TrafficStatusProps) {
  const { t, i18n } = useTranslation();
  const disabled = !interval;
  const tag = disabled ? undefined : probeTag;
  const check = tag && result?.tag === tag ? result : undefined;
  const status = check?.status;
  const reason = check?.reason;
  const httpStatus = check?.httpStatus;
  const state = disabled
    ? 'disabled'
    : status === 'healthy' || status === 'failed' || status === 'pending'
      ? status
      : 'unknown';
  const labels = {
    healthy: t('pages.nodes.trafficMonitor.healthy'),
    failed: t('pages.nodes.trafficMonitor.failed'),
    pending: t('pages.nodes.trafficMonitor.pending'),
    unknown: t('pages.nodes.statusValues.unknown'),
    disabled: outbound ? t('pages.xray.transferOff') : t('pages.nodes.trafficMonitor.off'),
  };
  const title = t('pages.nodes.trafficMonitor.title');
  const time = (unix?: number) =>
    unix ? new Date(unix * 1000).toLocaleString(i18n.language) : t('pages.nodes.never');
  const dot = (key: keyof typeof labels) => <Badge status={checkColors[key]} />;
  return (
    <Tooltip
      trigger={['hover', 'focus']}
      styles={{ root: { maxWidth: 'min(360px, calc(100vw - 24px))' } }}
      title={() => (
        <div className="node-status-tooltip node-traffic-tooltip">
          <h3>
            {title}
            {tag && (
              <>
                {' '}
                · <bdi>{tag}</bdi>
              </>
            )}
          </h3>
          {managedByNode && (
            <div>
              <strong>{t('pages.xray.transferManaged')}</strong>
            </div>
          )}
          {reason && transferReasons.includes(reason) && (
            <div>
              <strong>{t(`pages.nodes.trafficMonitor.reasons.${reason}`)}</strong>
            </div>
          )}
          {!!httpStatus && (
            <div>
              <strong>
                {t('pages.nodes.trafficMonitor.reasons.http', { status: httpStatus })}
              </strong>
            </div>
          )}
          <div>{t('pages.nodes.trafficMonitor.method')}</div>
          {(['healthy', 'failed', 'pending', 'unknown', 'disabled'] as const).map((key) =>
            outbound && key === 'disabled' ? null : (
              <div key={key}>
                {dot(key)} <strong>{labels[key]}</strong> ·{' '}
                {t(`pages.nodes.trafficMonitor.${key}Tip`)}
              </div>
            ),
          )}
          {!disabled && (
            <dl>
              <div>
                <dt>{t('pages.nodes.trafficMonitor.interval')}</dt>
                <dd>{interval}</dd>
              </div>
              {state !== 'unknown' && check && (
                <>
                  <div>
                    <dt>{t('pages.nodes.trafficMonitor.failures')}</dt>
                    <dd>
                      {check.failures ?? 0} /{' '}
                      {threshold || transferDefaults.trafficFailureThreshold}
                    </dd>
                  </div>
                  <div>
                    <dt>{t('pages.nodes.trafficMonitor.lastSuccess')}</dt>
                    <dd>{time(check.lastSuccess)}</dd>
                  </div>
                  <div>
                    <dt>{t('pages.nodes.trafficMonitor.lastCheck')}</dt>
                    <dd>{time(check.lastCheck)}</dd>
                  </div>
                </>
              )}
            </dl>
          )}
        </div>
      )}
    >
      <button
        type="button"
        className={'node-status-button node-traffic-status node-status-' + state}
        onClick={(event) => event.currentTarget.focus()}
        aria-label={title + ' · ' + labels[state]}
      >
        {dot(state)}
        {labels[state]}
        <InfoCircleOutlined className="node-status-info" aria-hidden />
      </button>
    </Tooltip>
  );
}
