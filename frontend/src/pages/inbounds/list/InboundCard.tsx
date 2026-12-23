import { memo } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Checkbox, Dropdown, Switch, Tooltip } from 'antd';
import { InfoCircleOutlined, MoreOutlined } from '@ant-design/icons';

import { activateOnKey } from '@/utils/a11y';
import { buildRowActionsMenu } from './RowActions';
import { formatHostRemarksLabel } from './helpers';
import type { DBInboundRecord, RowAction } from './types';

function HostRemarksSuffix({ remarks }: { remarks: string[] | undefined }) {
  if (!remarks?.length) return null;
  const { display, full } = formatHostRemarksLabel(remarks);
  return (
    <Tooltip title={full}>
      <span className="inbound-host-remarks"> ({display})</span>
    </Tooltip>
  );
}

interface InboundCardProps {
  record: DBInboundRecord;
  hostRemarks: string[] | undefined;
  selected: boolean;
  subEnable: boolean;
  canMove: boolean;
  hasClients: boolean;
  onSelect: (id: number, checked: boolean) => void;
  onShowStats: (record: DBInboundRecord) => void;
  onSwitchEnable: (record: DBInboundRecord, next: boolean) => void;
  onRowAction: (action: { key: RowAction; dbInbound: DBInboundRecord }) => void;
}

const InboundCard = memo(function InboundCard({
  record,
  hostRemarks,
  selected,
  subEnable,
  canMove,
  hasClients,
  onSelect,
  onShowStats,
  onSwitchEnable,
  onRowAction,
}: InboundCardProps) {
  const { t } = useTranslation();
  return (
    <div className={`inbound-card${selected ? ' is-selected' : ''}`}>
      <div className="card-head">
        <Checkbox checked={selected} onChange={(e) => onSelect(record.id, e.target.checked)} />
        <span className="card-id">#{record.id}</span>
        <span className="tag-name">
          <span className="inbound-remark">{record.remark}</span>
          <HostRemarksSuffix remarks={hostRemarks} />
        </span>
        <div className="card-actions">
          <Tooltip title={t('pages.inbounds.inboundInfo')}>
            <InfoCircleOutlined
              className="row-action-trigger"
              role="button"
              tabIndex={0}
              aria-label={t('pages.inbounds.inboundInfo')}
              onClick={() => onShowStats(record)}
              onKeyDown={activateOnKey(() => onShowStats(record))}
            />
          </Tooltip>
          <Switch
            aria-label={t('pages.inbounds.enable')}
            checked={record.enable}
            size="small"
            onChange={(next) => onSwitchEnable(record, next)}
          />
          <Dropdown
            trigger={['click']}
            placement="bottomRight"
            menu={{
              items: buildRowActionsMenu({
                record,
                subEnable,
                t,
                isMobile: true,
                canMove,
                hasClients,
              }),
              onClick: ({ key }) => onRowAction({ key: key as RowAction, dbInbound: record }),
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
    </div>
  );
});

export default InboundCard;
