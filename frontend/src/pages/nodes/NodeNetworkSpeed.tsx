import { useCallback, useSyncExternalStore } from 'react';
import { useTranslation } from 'react-i18next';
import { Tooltip, theme } from 'antd';
import { ArrowDownOutlined, ArrowUpOutlined } from '@ant-design/icons';

import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { useSpeedFormatter } from '@/hooks/useSpeedUnit';

const HEARTBEAT_FRESHNESS_MS = 30_000;

export default function NodeNetworkSpeed({
  node,
  receivedAt,
}: {
  node: NodeRecord;
  receivedAt?: number;
}) {
  const expiration =
    receivedAt && node.heartbeatAgeMillis != null
      ? receivedAt + HEARTBEAT_FRESHNESS_MS - node.heartbeatAgeMillis
      : node.lastHeartbeat
        ? node.lastHeartbeat * 1000 + HEARTBEAT_FRESHNESS_MS
        : 0;
  const subscribe = useCallback(
    (onChange: () => void) => {
      const delay = expiration - Date.now();
      const timer =
        delay > 0 && delay <= HEARTBEAT_FRESHNESS_MS
          ? window.setTimeout(onChange, delay)
          : undefined;
      return () => window.clearTimeout(timer);
    },
    [expiration],
  );
  const isFresh = () => {
    const delay = expiration - Date.now();
    return delay > 0 && delay <= HEARTBEAT_FRESHNESS_MS;
  };
  const fresh = useSyncExternalStore(subscribe, isFresh);
  const available = node.enable && node.status === 'online' && !node.transitive && fresh;
  return (
    <NetworkSpeedValues
      up={available && !node.unavailableMetrics?.includes('netUp') ? node.netUp : undefined}
      down={available && !node.unavailableMetrics?.includes('netDown') ? node.netDown : undefined}
    />
  );
}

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
