import { memo } from 'react';
import { useTranslation } from 'react-i18next';
import { Badge, Button, Checkbox, Dropdown, Switch, Tag, Tooltip } from 'antd';
import {
  CopyOutlined,
  DeleteOutlined,
  EditOutlined,
  InfoCircleOutlined,
  MoreOutlined,
  QrcodeOutlined,
  RetweetOutlined,
} from '@ant-design/icons';

import ClientCardComment from '@/components/clients/ClientCardComment';
import ClientSpeedTag, { isActiveSpeed } from '@/components/clients/ClientSpeedTag';
import ClientTrafficCell from '@/components/clients/ClientTrafficCell';
import type { ClientRecord } from '@/hooks/useClients';
import { useLiveCounter } from '@/hooks/useLiveCounters';
import type { LiveCounterStore } from '@/hooks/useLiveCounters';
import { isRowInfoClick } from './rowClick';

export type Bucket = 'active' | 'deactive' | 'depleted' | 'expiring';

function bucketBadgeStatus(bucket: Bucket | null): 'success' | 'warning' | 'error' | 'default' {
  switch (bucket) {
    case 'depleted':
      return 'error';
    case 'expiring':
      return 'warning';
    case 'active':
      return 'success';
    default:
      return 'default';
  }
}

interface ClientCardSpeedProps {
  email: string;
  speedStore: LiveCounterStore<string>;
}

function ClientCardSpeed({ email, speedStore }: ClientCardSpeedProps) {
  const speed = useLiveCounter(speedStore, email);
  if (!isActiveSpeed(speed)) return null;
  return (
    <div className="client-card-speed">
      <ClientSpeedTag speed={speed} />
    </div>
  );
}

interface ClientCardProps {
  row: ClientRecord;
  bucket: Bucket | null;
  online: boolean;
  selected: boolean;
  toggling: boolean;
  trafficDiff: number;
  speedStore: LiveCounterStore<string>;
  onSelect: (email: string, checked: boolean) => void;
  onToggleEnable: (row: ClientRecord, next: boolean) => void;
  onShowInfo: (email: string) => void;
  onShowQr: (email: string) => void;
  onResetTraffic: (email: string) => void;
  onEdit: (email: string) => void;
  onClone: (email: string) => void;
  onDelete: (email: string) => void;
}

// Speed is read inside ClientCardSpeed, so a live tick leaves the card itself alone.
const ClientCard = memo(function ClientCard({
  row,
  bucket,
  online,
  selected,
  toggling,
  trafficDiff,
  speedStore,
  onSelect,
  onToggleEnable,
  onShowInfo,
  onShowQr,
  onResetTraffic,
  onEdit,
  onClone,
  onDelete,
}: ClientCardProps) {
  const { t } = useTranslation();
  const cardClass = ['client-card'];
  if (selected) cardClass.push('is-selected');
  if (bucket === 'depleted' || bucket === 'expiring') cardClass.push(`is-${bucket}`);
  return (
    // Mouse shortcut only: the card's info button stays the keyboard path.
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions, jsx-a11y/click-events-have-key-events
    <div
      className={cardClass.join(' ')}
      onClick={(e) => {
        if (isRowInfoClick(e)) onShowInfo(row.email);
      }}
    >
      <div className="card-head">
        <Checkbox checked={selected} onChange={(e) => onSelect(row.email, e.target.checked)} />
        {row.enable && bucket !== 'depleted' && online ? (
          <span className="online-dot" style={{ marginInlineEnd: 0 }} />
        ) : (
          <Badge status={bucketBadgeStatus(bucket)} />
        )}
        <span className="tag-name">{row.email}</span>
        {bucket === 'depleted' && (
          <Tag color="red" className="status-tag">
            {t('depleted')}
          </Tag>
        )}
        {bucket === 'expiring' && (
          <Tag color="orange" className="status-tag">
            {t('depletingSoon')}
          </Tag>
        )}
        <div className="card-actions">
          <Tooltip title={t('pages.clients.clientInfo')}>
            <Button
              type="text"
              size="small"
              className="row-action-trigger"
              icon={<InfoCircleOutlined aria-hidden />}
              aria-label={t('pages.clients.clientInfo')}
              onClick={() => onShowInfo(row.email)}
            />
          </Tooltip>
          <Switch
            checked={!!row.enable}
            size="small"
            loading={toggling}
            aria-label={t('pages.clients.enabled')}
            onChange={(next) => onToggleEnable(row, next)}
          />
          <Dropdown
            trigger={['click']}
            placement="bottomRight"
            menu={{
              items: [
                {
                  key: 'qr',
                  label: (
                    <>
                      <QrcodeOutlined aria-hidden /> {t('pages.clients.qrCode')}
                    </>
                  ),
                  onClick: () => onShowQr(row.email),
                },
                {
                  key: 'reset',
                  label: (
                    <>
                      <RetweetOutlined aria-hidden /> {t('pages.inbounds.resetTraffic')}
                    </>
                  ),
                  onClick: () => onResetTraffic(row.email),
                },
                {
                  key: 'edit',
                  label: (
                    <>
                      <EditOutlined aria-hidden /> {t('edit')}
                    </>
                  ),
                  onClick: () => onEdit(row.email),
                },
                {
                  key: 'clone',
                  label: (
                    <>
                      <CopyOutlined aria-hidden /> {t('pages.inbounds.clone')}
                    </>
                  ),
                  onClick: () => onClone(row.email),
                },
                {
                  key: 'delete',
                  danger: true,
                  label: (
                    <>
                      <DeleteOutlined aria-hidden /> {t('delete')}
                    </>
                  ),
                  onClick: () => onDelete(row.email),
                },
              ],
            }}
          >
            <Button
              type="text"
              size="small"
              className="row-action-trigger"
              icon={<MoreOutlined aria-hidden />}
              aria-label={t('more')}
            />
          </Dropdown>
        </div>
      </div>
      <ClientCardComment comment={row.comment} />
      <ClientTrafficCell
        compact
        up={row.traffic?.up}
        down={row.traffic?.down}
        total={row.totalGB}
        enabled={row.enable}
        trafficDiff={trafficDiff}
      />
      <ClientCardSpeed email={row.email} speedStore={speedStore} />
    </div>
  );
});

export default ClientCard;
