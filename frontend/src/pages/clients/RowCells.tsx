import { memo, useSyncExternalStore } from 'react';
import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Popover, Switch, Tag, Tooltip } from 'antd';
import {
  CopyOutlined,
  DeleteOutlined,
  EditOutlined,
  InfoCircleOutlined,
  QrcodeOutlined,
  RetweetOutlined,
} from '@ant-design/icons';

import { formatInboundLabel } from '@/lib/inbounds/label';
import { useSpeedFormatter } from '@/hooks/useSpeedUnit';
import type { ClientSpeedEntry, InboundOption } from '@/hooks/useClients';
import { isActiveSpeed } from '@/components/clients/ClientSpeedTag';

const ICON_BUTTON_STYLE = { fontSize: 15 } as const;

interface ClientRowActionsProps {
  email: string;
  enabled?: boolean;
  managedByInbound?: boolean;
  toggling?: boolean;
  onToggleEnable?: (email: string, next: boolean) => void;
  onShowQr: (email: string) => void;
  onShowInfo: (email: string) => void;
  onResetTraffic: (email: string) => void;
  onEdit: (email: string) => void;
  onClone: (email: string) => void;
  onDelete: (email: string) => void;
}

// Keep actions keyed by email so traffic pushes do not realign every row tooltip.
// The page resolves the live row when an operator invokes an action.
export const ClientRowActions = memo(function ClientRowActions({
  email,
  enabled = false,
  managedByInbound = false,
  toggling = false,
  onToggleEnable,
  onShowQr,
  onShowInfo,
  onResetTraffic,
  onEdit,
  onClone,
  onDelete,
}: ClientRowActionsProps) {
  const { t } = useTranslation();
  return (
    <div className="client-actions-cell-inner">
      <div className="client-actions-grid">
        <Tooltip title={t('pages.clients.qrCode')}>
          <Button
            size="small"
            type="text"
            style={ICON_BUTTON_STYLE}
            icon={<QrcodeOutlined aria-hidden />}
            aria-label={t('pages.clients.qrCode')}
            onClick={() => onShowQr(email)}
          />
        </Tooltip>
        <Tooltip title={t('pages.clients.clientInfo')}>
          <Button
            size="small"
            type="text"
            style={ICON_BUTTON_STYLE}
            icon={<InfoCircleOutlined aria-hidden />}
            aria-label={t('pages.clients.clientInfo')}
            onClick={() => onShowInfo(email)}
          />
        </Tooltip>
        {!managedByInbound && (
          <>
            <Tooltip title={t('pages.inbounds.clone')}>
              <Button
                size="small"
                type="text"
                style={ICON_BUTTON_STYLE}
                icon={<CopyOutlined aria-hidden />}
                aria-label={t('pages.inbounds.clone')}
                onClick={() => onClone(email)}
              />
            </Tooltip>
          </>
        )}
        <Tooltip
          title={t(
            managedByInbound
              ? 'pages.inbounds.tsubasa.resetClientRecorded'
              : 'pages.inbounds.resetTraffic',
          )}
        >
          <Button
            size="small"
            type="text"
            style={ICON_BUTTON_STYLE}
            icon={<RetweetOutlined aria-hidden />}
            aria-label={t(
              managedByInbound
                ? 'pages.inbounds.tsubasa.resetClientRecorded'
                : 'pages.inbounds.resetTraffic',
            )}
            onClick={() => onResetTraffic(email)}
          />
        </Tooltip>
        <Tooltip title={t(managedByInbound ? 'pages.inbounds.tsubasa.manage' : 'edit')}>
          <Button
            size="small"
            type="text"
            style={ICON_BUTTON_STYLE}
            icon={<EditOutlined aria-hidden />}
            aria-label={t('edit')}
            onClick={() => onEdit(email)}
          />
        </Tooltip>
        <Tooltip title={t('delete')}>
          <Button
            size="small"
            type="text"
            danger
            style={ICON_BUTTON_STYLE}
            icon={<DeleteOutlined aria-hidden />}
            aria-label={t('delete')}
            onClick={() => onDelete(email)}
          />
        </Tooltip>
      </div>
      {onToggleEnable && (
        <Switch
          checked={enabled}
          size="small"
          loading={toggling}
          title={t('pages.clients.enabled')}
          aria-label={t('pages.clients.enabled')}
          onChange={(next) => onToggleEnable(email, next)}
        />
      )}
    </div>
  );
});

const POPOVER_CHIP_STYLE = { margin: 2 } as const;
const OVERFLOW_LIST_STYLE = {
  display: 'flex',
  flexDirection: 'column' as const,
  gap: 4,
  maxWidth: 280,
  maxHeight: 280,
  overflowY: 'auto' as const,
};

interface ClientInboundChipsProps {
  ids: number[];
  inboundsById: Record<number, InboundOption>;
  protocolColors: Record<string, string>;
  chipLimit: number;
}

// Attachments never change on a traffic push either, so the same memoisation
// applies: one Tooltip per visible chip plus a Popover for the overflow.
export const ClientInboundChips = memo(function ClientInboundChips({
  ids,
  inboundsById,
  protocolColors,
  chipLimit,
}: ClientInboundChipsProps) {
  if (ids.length === 0) return <span className="cell-empty">—</span>;

  const label = (id: number) => {
    const ib = inboundsById[id];
    return formatInboundLabel(ib?.tag, ib?.remark);
  };
  const chip = (id: number, inPopover = false) => {
    const proto = (inboundsById[id]?.protocol || '').toLowerCase();
    return (
      <Tooltip key={id} title={label(id)}>
        <Tag
          color={protocolColors[proto] ?? 'default'}
          className={inPopover ? undefined : 'client-inbound-chip'}
          style={inPopover ? POPOVER_CHIP_STYLE : undefined}
        >
          {label(id)}
        </Tag>
      </Tooltip>
    );
  };

  const visible = ids.slice(0, chipLimit);
  const overflow = ids.slice(chipLimit);
  return (
    <div className="client-inbound-chips">
      {visible.map((id) => chip(id))}
      {overflow.length > 0 && (
        <Popover
          trigger="click"
          placement="bottomRight"
          content={<div style={OVERFLOW_LIST_STYLE}>{overflow.map((id) => chip(id, true))}</div>}
        >
          <Tag color="default" className="client-inbound-overflow" data-row-click-ignore>
            +{overflow.length}
          </Tag>
        </Popover>
      )}
    </div>
  );
});

export interface ClientSpeedStore {
  subscribe: (listener: () => void) => () => void;
  getSpeed: (email: string) => ClientSpeedEntry | undefined;
}

interface ClientStatusSpeedCellProps {
  email: string;
  statusBadge: ReactNode;
  speedStore: ClientSpeedStore;
}

export const ClientStatusSpeedCell = memo(function ClientStatusSpeedCell({
  email,
  statusBadge,
  speedStore,
}: ClientStatusSpeedCellProps) {
  const formatSpeed = useSpeedFormatter();
  const speed = useSyncExternalStore(
    speedStore.subscribe,
    () => speedStore.getSpeed(email),
    () => speedStore.getSpeed(email),
  );
  const active = isActiveSpeed(speed);

  return (
    <div className="client-status-speed-cell">
      <div className="client-status-speed-badge">{statusBadge}</div>
      {active ? (
        <div className="client-speed-stack">
          <span className="client-speed-line client-speed-up">↑ {formatSpeed(speed.up)}</span>
          <span className="client-speed-line client-speed-down">↓ {formatSpeed(speed.down)}</span>
        </div>
      ) : (
        <span className="client-speed-idle" aria-hidden="true">
          —
        </span>
      )}
    </div>
  );
});
