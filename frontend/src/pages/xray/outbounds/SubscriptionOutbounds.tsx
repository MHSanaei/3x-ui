import { useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Space, Switch, Table, Tag, Tooltip } from 'antd';
import { ThunderboltOutlined, LoadingOutlined } from '@ant-design/icons';
import type { ColumnsType } from 'antd/es/table';

import { SizeFormatter } from '@/utils';
import {
  outboundLostVia,
  subscriptionItemId,
  type OutboundAvailability,
  type SubscriptionSwitches,
} from '@/lib/xray/outbound-availability';
import { OutboundProtocols as Protocols } from '@/schemas/primitives';
import type { SubscriptionItem, UnlistedItem } from '@/schemas/xray';
import { outboundTestKey } from '@/hooks/useXraySetting';
import type {
  OutboundTestMode,
  OutboundTestState,
  OutboundTrafficRow,
} from '@/hooks/useXraySetting';

import type { OutboundRow } from './outbounds-tab-types';
import OutboundAvailabilityTag from './OutboundAvailabilityTag';
import TestResultPopover from './TestResultPopover';
import {
  effectiveTestMode,
  isTesting,
  isUntestable,
  outboundAddresses,
  showSecurity,
  testModeLabel,
  testResult,
  trafficFor,
} from './outbounds-tab-helpers';

interface SubscriptionOutboundsProps {
  subscriptionOutbounds: unknown[];
  items?: SubscriptionItem[];
  /** Disabled items the provider does not list now: they can only be enabled. */
  unlisted?: UnlistedItem[];
  pendingSwitches?: SubscriptionSwitches;
  onToggle: (position: number, enabled: boolean) => void;
  onToggleUnlisted?: (item: UnlistedItem, enabled: boolean) => void;
  availability: OutboundAvailability;
  outboundsTraffic: OutboundTrafficRow[];
  outboundTestStates: Record<string, OutboundTestState>;
  testMode: OutboundTestMode;
  isMobile: boolean;
  onTest: (outbound: unknown, mode: string) => void;
}

const NONE: UnlistedItem[] = [];

// Outbounds imported from active subscriptions. The provider owns their content,
// so they can only be tested and switched off, not edited, deleted or moved.
export default function SubscriptionOutbounds({
  subscriptionOutbounds,
  items,
  unlisted = NONE,
  pendingSwitches,
  onToggle,
  onToggleUnlisted,
  availability,
  outboundsTraffic,
  outboundTestStates,
  testMode,
  isMobile,
  onTest,
}: SubscriptionOutboundsProps) {
  const { t } = useTranslation();

  const rows = useMemo<OutboundRow[]>(
    () =>
      [
        ...subscriptionOutbounds,
        ...unlisted.map((item) => ({
          tag: item.tag,
          enabled: !!pendingSwitches?.get(subscriptionItemId(item)),
        })),
      ].map(
        (o, i) =>
          ({
            ...(o as object),
            key: i,
            testKey: outboundTestKey(o),
            lostVia: outboundLostVia(o, availability),
          }) as OutboundRow,
      ),
    [subscriptionOutbounds, unlisted, pendingSwitches, availability],
  );

  if (rows.length === 0) return null;

  const unlistedItem = (record: OutboundRow) =>
    unlisted[record.key - subscriptionOutbounds.length] as UnlistedItem | undefined;

  // Without an identity of its own an outbound cannot be disabled, but a held one can be enabled.
  const enableSwitch = (record: OutboundRow) => {
    const gone = unlistedItem(record);
    const item = gone ?? items?.[record.key];
    if (!item) return null;
    const enabled = record.enabled !== false;
    const unsaved = !!pendingSwitches?.has(subscriptionItemId(item));
    const locked = !item.key || (!!item.issue && enabled && !unsaved);
    const reason =
      item.issue === 'repeated'
        ? t('pages.xray.outboundSub.switchRepeated')
        : t('pages.xray.outboundSub.switchUnknown');
    return (
      <Tooltip title={locked ? reason : undefined}>
        <span>
          <Switch
            size="small"
            aria-label={`${t('enable')} ${record.tag ?? ''}`.trim()}
            checked={enabled}
            disabled={locked}
            onChange={(checked) =>
              gone ? onToggleUnlisted?.(gone, checked) : onToggle(record.key, checked)
            }
          />
        </span>
      </Tooltip>
    );
  };

  const identityCell = (record: OutboundRow) => (
    <div className="identity-cell">
      <span className="tag-line">
        {!isMobile && enableSwitch(record)}
        <Tooltip title={record.tag}>
          <span className="tag-name">{record.tag || '—'}</span>
        </Tooltip>
        <OutboundAvailabilityTag row={record} />
      </span>
      <div className="protocol-line">
        {unlistedItem(record) ? (
          <Tooltip title={t('pages.xray.outboundSub.unlistedHint')}>
            <Tag>{t('pages.xray.outboundSub.unlisted')}</Tag>
          </Tooltip>
        ) : (
          <Tag color="green">{record.protocol}</Tag>
        )}
        {[Protocols.VMess, Protocols.VLESS, Protocols.Trojan, Protocols.Shadowsocks].includes(
          record.protocol as never,
        ) && (
          <>
            <Tag>{record.streamSettings?.network}</Tag>
            {showSecurity(record.streamSettings?.security) && (
              <Tag color="purple">{record.streamSettings?.security}</Tag>
            )}
          </>
        )}
      </div>
    </div>
  );

  const addressCell = (record: OutboundRow) => {
    const addrs = outboundAddresses(record);
    return (
      <div className="address-list">
        {addrs.length === 0 ? (
          <span className="empty">—</span>
        ) : (
          addrs.map((addr) => (
            <Tooltip key={addr} title={addr}>
              <span className="address-pill">{addr}</span>
            </Tooltip>
          ))
        )}
      </div>
    );
  };

  const trafficCell = (record: OutboundRow) => {
    const tr = trafficFor(outboundsTraffic, record);
    return (
      <>
        <span className="traffic-up">↑ {SizeFormatter.sizeFormat(tr.up)}</span>
        <span className="traffic-sep" />
        <span className="traffic-down">↓ {SizeFormatter.sizeFormat(tr.down)}</span>
      </>
    );
  };

  const latencyCell = (record: OutboundRow) => {
    const r = testResult(outboundTestStates, record.testKey);
    if (!r)
      return isTesting(outboundTestStates, record.testKey) ? (
        <LoadingOutlined aria-label={t('loading')} />
      ) : (
        <span className="empty">—</span>
      );
    return <TestResultPopover result={r} />;
  };

  const testButton = (record: OutboundRow) =>
    unlistedItem(record) ? null : (
      <Tooltip title={`${t('check')} (${testModeLabel(effectiveTestMode(record, testMode), t)})`}>
        <Button
          aria-label={t('check')}
          type="primary"
          shape="circle"
          size={isMobile ? 'small' : undefined}
          loading={isTesting(outboundTestStates, record.testKey)}
          disabled={
            record.lostVia !== undefined ||
            isUntestable(record) ||
            isTesting(outboundTestStates, record.testKey)
          }
          icon={<ThunderboltOutlined aria-hidden />}
          onClick={() => onTest(subscriptionOutbounds[record.key], testMode)}
        />
      </Tooltip>
    );

  const header = (
    <div className="subscription-outbounds-head">
      <div className="subscription-outbounds-title">
        {t('pages.xray.outboundSub.fromSubsTitle')}
      </div>
      <div className="subscription-outbounds-desc">{t('pages.xray.outboundSub.fromSubsDesc')}</div>
    </div>
  );

  if (isMobile) {
    return (
      <div className="subscription-outbounds" style={{ marginTop: 16 }}>
        {header}
        {rows.map((record, index) => (
          <div key={record.key} className="outbound-card">
            <div className="card-head">
              <div className="card-identity">
                <span className="card-num">{index + 1}</span>
                {identityCell(record)}
              </div>
              <Space size={8}>
                {enableSwitch(record)}
                {testButton(record)}
              </Space>
            </div>
            {outboundAddresses(record).length > 0 && addressCell(record)}
            <div className="card-foot">
              {trafficCell(record)}
              <span className="card-test">{latencyCell(record)}</span>
            </div>
          </div>
        ))}
      </div>
    );
  }

  const columns: ColumnsType<OutboundRow> = [
    {
      title: '#',
      key: 'num',
      align: 'center',
      width: 60,
      render: (_v, _record, index) => <span className="row-index">{index + 1}</span>,
    },
    {
      title: t('pages.xray.outbound.tag'),
      key: 'identity',
      align: 'left',
      render: (_v, record) => identityCell(record),
    },
    {
      title: t('pages.inbounds.address'),
      key: 'address',
      align: 'left',
      render: (_v, record) => addressCell(record),
    },
    {
      title: t('pages.inbounds.traffic'),
      key: 'traffic',
      align: 'left',
      width: 200,
      render: (_v, record) => trafficCell(record),
    },
    {
      title: t('pages.nodes.latency'),
      key: 'testResult',
      align: 'left',
      width: 140,
      render: (_v, record) => latencyCell(record),
    },
    {
      title: t('check'),
      key: 'test',
      align: 'center',
      width: 80,
      render: (_v, record) => testButton(record),
    },
  ];

  return (
    <div className="subscription-outbounds" style={{ marginTop: 16 }}>
      {header}
      <Table
        columns={columns}
        dataSource={rows}
        rowKey={(r) => r.key}
        pagination={false}
        size="small"
      />
    </div>
  );
}
