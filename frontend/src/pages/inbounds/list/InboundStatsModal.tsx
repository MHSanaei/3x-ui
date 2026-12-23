import { useTranslation } from 'react-i18next';
import { onlineStatusLabel } from './onlineStatusLabel';
import { Modal, Tag } from 'antd';

import { SizeFormatter, IntlUtil, ColorUtils } from '@/utils';
import { InfinityIcon } from '@/components/ui';
import { useLiveCounter, type LiveCounterStore } from '@/hooks/useLiveCounters';
import { useMinuteClock } from '@/hooks/useMinuteClock';
import type { NodeRecord } from '@/api/queries/useNodesQuery';

import {
  readStreamHints,
  networkLabel,
  networkL4,
  shadowsocksNetworkLabel,
  tunnelNetworkLabel,
  mixedNetworkLabel,
} from './helpers';
import { InboundSpeedTag, isActiveSpeed } from './InboundSpeedTag';
import type { ClientCountEntry, DBInboundRecord } from './types';

function InboundSpeedRow({ id, speedStore }: { id: number; speedStore: LiveCounterStore<number> }) {
  const { t } = useTranslation();
  const speed = useLiveCounter(speedStore, id);
  if (!isActiveSpeed(speed)) return null;
  return (
    <div className="stat-row">
      <span className="stat-label">{t('pages.inbounds.speed')}</span>
      <InboundSpeedTag speed={speed} />
    </div>
  );
}

interface InboundStatsModalProps {
  open: boolean;
  record: DBInboundRecord | null;
  hasActiveNode: boolean;
  nodesById: Map<number, NodeRecord>;
  clientCount: Record<number, ClientCountEntry>;
  speedStore: LiveCounterStore<number>;
  trafficDiff: number;
  expireDiff: number;
  onClose: () => void;
}

export default function InboundStatsModal({
  open,
  record,
  hasActiveNode,
  nodesById,
  clientCount,
  speedStore,
  trafficDiff,
  expireDiff,
  onClose,
}: InboundStatsModalProps) {
  const { t } = useTranslation();
  const now = useMinuteClock(open);
  const counts = record ? clientCount[record.id] : undefined;
  const online = (counts?.summary ? counts.onlineTotal : counts?.online.length) ?? 0;
  const depleted = counts?.summary?.depleted ?? counts?.depleted.length ?? 0;
  const expiring = counts?.summary?.expiring ?? counts?.expiring.length ?? 0;

  return (
    <Modal
      open={open}
      footer={null}
      width={360}
      centered
      title={record ? `#${record.id} ${record.remark || ''}`.trim() : ''}
      onCancel={onClose}
      destroyOnHidden
    >
      {record && (
        <div className="card-stats">
          <div className="stat-row">
            <span className="stat-label">{t('pages.inbounds.protocol')}</span>
            <Tag color="purple">{record.protocol}</Tag>
            {(record.isWireguard || record.isHysteria) && <Tag color="green">UDP</Tag>}
            {record.isSS &&
              (() => {
                const stream = readStreamHints(record.streamSettings);
                return (
                  <>
                    <Tag color="green">{shadowsocksNetworkLabel(record.settings)}</Tag>
                    {stream.isTls && <Tag color="blue">TLS</Tag>}
                  </>
                );
              })()}
            {record.isTunnel && <Tag color="green">{tunnelNetworkLabel(record.settings)}</Tag>}
            {record.isMixed && <Tag color="green">{mixedNetworkLabel(record.settings)}</Tag>}
            {(record.isMixed || record.isHTTP) && readStreamHints(record.streamSettings).isTls && (
              <Tag color="blue">TLS</Tag>
            )}
            {(record.isVMess || record.isVLess || record.isTrojan) &&
              (() => {
                const stream = readStreamHints(record.streamSettings);
                const l4 = networkL4(stream.network);
                return (
                  <>
                    <Tag color="green">{networkLabel(stream.network)}</Tag>
                    {l4 && <Tag color="green">{l4}</Tag>}
                    {stream.isTls && <Tag color="blue">TLS</Tag>}
                    {stream.isReality && <Tag color="blue">Reality</Tag>}
                  </>
                );
              })()}
          </div>
          <div className="stat-row">
            <span className="stat-label">{t('pages.inbounds.port')}</span>
            <Tag>{record.port}</Tag>
          </div>
          {hasActiveNode && (
            <div className="stat-row">
              <span className="stat-label">{t('pages.inbounds.node')}</span>
              {record.nodeId == null ? (
                <Tag color="default">{t('pages.inbounds.localPanel')}</Tag>
              ) : nodesById.get(record.nodeId) ? (
                <Tag color={nodesById.get(record.nodeId)!.status === 'online' ? 'blue' : 'red'}>
                  {nodesById.get(record.nodeId)!.name}
                </Tag>
              ) : (
                <Tag color="orange">#{record.nodeId}</Tag>
              )}
            </div>
          )}
          <div className="stat-row">
            <span className="stat-label">{t('pages.inbounds.traffic')}</span>
            <Tag color={ColorUtils.usageColor(record.up + record.down, trafficDiff, record.total)}>
              {SizeFormatter.sizeFormat(record.up + record.down)} /{' '}
              {record.total > 0 ? SizeFormatter.sizeFormat(record.total) : <InfinityIcon />}
            </Tag>
          </div>
          <InboundSpeedRow id={record.id} speedStore={speedStore} />
          {counts && (
            <div className="stat-row">
              <span className="stat-label">{t('clients')}</span>
              <Tag color="green" className="client-count-tag">
                {counts.clients}
              </Tag>
              {counts.onlineAttribution && online === 0 && (
                <Tag>
                  {t('online')}: {onlineStatusLabel(counts, t)}
                </Tag>
              )}
              {online > 0 && (
                <Tag color="blue">
                  {online} {t('online')}
                  {counts.onlineAttribution === 'node' && ` (${t('pages.inbounds.node')})`}
                </Tag>
              )}
              {depleted > 0 && (
                <Tag color="red">
                  {depleted} {t('depleted')}
                </Tag>
              )}
              {expiring > 0 && (
                <Tag color="orange">
                  {expiring} {t('depletingSoon')}
                </Tag>
              )}
            </div>
          )}
          <div className="stat-row">
            <span className="stat-label">{t('pages.inbounds.expireDate')}</span>
            {record.expiryTime > 0 ? (
              <Tag color={ColorUtils.usageColor(now, expireDiff, record._expiryTime)}>
                {IntlUtil.formatRelativeTime(record.expiryTime)}
              </Tag>
            ) : (
              <Tag color="purple">
                <InfinityIcon />
              </Tag>
            )}
          </div>
        </div>
      )}
    </Modal>
  );
}
