import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Dropdown, Space, Switch, Tag, Tooltip } from 'antd';
import OutboundAvailabilityTag from './OutboundAvailabilityTag';
import OpenVPNStatusTag from './OpenVPNStatusTag';
import {
  RetweetOutlined,
  MoreOutlined,
  EditOutlined,
  DeleteOutlined,
  VerticalAlignTopOutlined,
  ThunderboltOutlined,
  LoadingOutlined,
  ExportOutlined,
  EyeInvisibleOutlined,
  EyeOutlined,
} from '@ant-design/icons';

import { SizeFormatter } from '@/utils';
import { activateOnKey } from '@/utils/a11y';
import { isOutboundDisabled } from '@/lib/xray/outbound-availability';
import { OutboundProtocols as Protocols } from '@/schemas/primitives';
import type {
  OutboundTestMode,
  OutboundTestState,
  OutboundTrafficRow,
} from '@/hooks/useXraySetting';

import type { OutboundRow } from './outbounds-tab-types';
import CountryPill from './CountryPill';
import TestResultPopover from './TestResultPopover';
import {
  countryFlag,
  countryName,
  isTesting,
  isUntestable,
  outboundAddresses,
  showSecurity,
  testResult,
  trafficFor,
} from './outbounds-tab-helpers';

interface OutboundCardListProps {
  rows: OutboundRow[];
  rowOffset?: number;
  testMode: OutboundTestMode;
  outboundsTraffic: OutboundTrafficRow[];
  outboundTestStates: Record<string, OutboundTestState>;
  setFirst: (idx: number) => void;
  openEdit: (idx: number) => void;
  onResetTraffic: (tag: string) => void;
  confirmDelete: (idx: number) => void;
  toggleOutbound: (idx: number, enabled: boolean) => void;
  onTest: (index: number, mode: string) => void;
  reconnectOpenVPN: (tag: string) => void;
}

export default function OutboundCardList({
  rows,
  rowOffset = 0,
  testMode,
  outboundsTraffic,
  outboundTestStates,
  setFirst,
  openEdit,
  onResetTraffic,
  confirmDelete,
  toggleOutbound,
  onTest,
  reconnectOpenVPN,
}: OutboundCardListProps) {
  const { t, i18n } = useTranslation();
  const [showEgressIp, setShowEgressIp] = useState<Record<string, boolean>>({});

  const setCardEgressVisible = (key: string, visible: boolean) => {
    setShowEgressIp((prev) => ({ ...prev, [key]: visible }));
  };

  const renderEgress = (testKey: string) => {
    const result = testResult(outboundTestStates, testKey);
    const egress = result?.egress;
    const isEgressVisible = !!showEgressIp[testKey];
    const flag = countryFlag(egress?.country);
    const name = countryName(egress?.country, i18n.language);
    const addresses = [
      egress?.ipv4 ? { label: 'v4', value: egress.ipv4 } : null,
      egress?.ipv6 ? { label: 'v6', value: egress.ipv6 } : null,
    ].filter((item): item is { label: string; value: string } => Boolean(item));

    if (!egress || (addresses.length === 0 && !egress.country)) {
      return null;
    }

    return (
      <div className="card-egress">
        <div className="card-egress-row">
          <span>{t('pages.xray.outbound.egress')}:</span>
          <Tooltip title={t('pages.index.toggleIpVisibility')}>
            {isEgressVisible ? (
              <EyeOutlined
                className="ip-toggle-icon"
                role="button"
                tabIndex={0}
                aria-label={t('pages.index.toggleIpVisibility')}
                onClick={() => setCardEgressVisible(testKey, false)}
                onKeyDown={activateOnKey(() => setCardEgressVisible(testKey, false))}
              />
            ) : (
              <EyeInvisibleOutlined
                className="ip-toggle-icon"
                role="button"
                tabIndex={0}
                aria-label={t('pages.index.toggleIpVisibility')}
                onClick={() => setCardEgressVisible(testKey, true)}
                onKeyDown={activateOnKey(() => setCardEgressVisible(testKey, true))}
              />
            )}
          </Tooltip>
          {egress.country && (
            <CountryPill flag={flag} name={name || egress.country} warp={egress.warp} />
          )}
        </div>
        {addresses.map((addr) => (
          <Tooltip key={addr.label} title={addr.value}>
            <div className="card-egress-row">
              <span className="egress-family">{addr.label}:</span>
              <span
                className={
                  isEgressVisible ? 'address-visible egress-ip' : 'address-hidden egress-ip'
                }
              >
                {addr.value}
              </span>
            </div>
          </Tooltip>
        ))}
      </div>
    );
  };

  if (rows.length === 0) {
    return (
      <div className="card-empty">
        <ExportOutlined style={{ fontSize: 32, marginBottom: 8 }} aria-hidden="true" />
        <div>{t('noData')}</div>
      </div>
    );
  }
  return (
    <>
      {rows.map((record, index) => {
        const rowIndex = rowOffset + index;
        return (
          <div
            key={record.key}
            className={`outbound-card${record.lostVia !== undefined ? ' outbound-lost' : ''}`}
          >
            <div className="card-head">
              <div className="card-identity">
                <span className="card-num">{rowIndex + 1}</span>
                <Tooltip title={record.tag}>
                  <span className="tag-name">{record.tag}</span>
                </Tooltip>
                <Tag color="green">{record.protocol}</Tag>
                {record.openvpnStatus && <OpenVPNStatusTag status={record.openvpnStatus} />}
                {[
                  Protocols.VMess,
                  Protocols.VLESS,
                  Protocols.Trojan,
                  Protocols.Shadowsocks,
                ].includes(record.protocol as never) && (
                  <>
                    <Tag>{record.streamSettings?.network}</Tag>
                    {showSecurity(record.streamSettings?.security) && (
                      <Tag color="purple">{record.streamSettings?.security}</Tag>
                    )}
                  </>
                )}
                <OutboundAvailabilityTag row={record} />
              </div>
              <Space size={8}>
                <Switch
                  size="small"
                  aria-label={`${t('enable')} ${record.tag ?? ''}`.trim()}
                  checked={!isOutboundDisabled(record)}
                  onChange={(checked) => toggleOutbound(rowIndex, checked)}
                />
                <Dropdown
                  trigger={['click']}
                  menu={{
                    items: [
                      ...(record.openvpnStatus && record.tag
                        ? [
                            {
                              key: 'openvpn-reconnect',
                              label: t('pages.xray.openvpnReconnect'),
                              disabled: ['disabled', 'notApplied'].includes(
                                record.openvpnStatus.state,
                              ),
                              onClick: () => reconnectOpenVPN(record.tag ?? ''),
                            },
                          ]
                        : []),
                      ...(rowIndex > 0
                        ? [
                            {
                              key: 'top',
                              label: (
                                <>
                                  <VerticalAlignTopOutlined aria-hidden />{' '}
                                  {t('pages.xray.outbound.moveToTop')}
                                </>
                              ),
                              onClick: () => setFirst(rowIndex),
                            },
                          ]
                        : []),
                      {
                        key: 'edit',
                        label: (
                          <>
                            <EditOutlined aria-hidden /> {t('edit')}
                          </>
                        ),
                        onClick: () => openEdit(rowIndex),
                      },
                      {
                        key: 'reset',
                        label: (
                          <>
                            <RetweetOutlined aria-hidden /> {t('pages.inbounds.resetTraffic')}
                          </>
                        ),
                        onClick: () => onResetTraffic(record.tag || ''),
                      },
                      {
                        key: 'del',
                        danger: true,
                        label: (
                          <>
                            <DeleteOutlined aria-hidden /> {t('delete')}
                          </>
                        ),
                        onClick: () => confirmDelete(rowIndex),
                      },
                    ],
                  }}
                >
                  <Button
                    shape="circle"
                    size="small"
                    icon={<MoreOutlined aria-hidden />}
                    aria-label={t('more')}
                  />
                </Dropdown>
              </Space>
            </div>
            {outboundAddresses(record).length > 0 && (
              <div className="address-list">
                {outboundAddresses(record).map((addr) => (
                  <Tooltip key={addr} title={addr}>
                    <span className="address-pill">{addr}</span>
                  </Tooltip>
                ))}
              </div>
            )}
            {renderEgress(record.testKey)}
            <div className="card-foot">
              <span className="traffic-up">
                ↑ {SizeFormatter.sizeFormat(trafficFor(outboundsTraffic, record).up)}
              </span>
              <span className="traffic-sep" />
              <span className="traffic-down">
                ↓ {SizeFormatter.sizeFormat(trafficFor(outboundsTraffic, record).down)}
              </span>
              <span className="card-test">
                {record.lostVia === undefined && testResult(outboundTestStates, record.testKey) ? (
                  <TestResultPopover result={testResult(outboundTestStates, record.testKey)!} />
                ) : isTesting(outboundTestStates, record.testKey) ? (
                  <LoadingOutlined aria-hidden />
                ) : null}
                <Button
                  type="primary"
                  shape="circle"
                  size="small"
                  loading={isTesting(outboundTestStates, record.testKey)}
                  disabled={isUntestable(record) || isTesting(outboundTestStates, record.testKey)}
                  icon={<ThunderboltOutlined aria-hidden />}
                  aria-label={t('check')}
                  onClick={() => onTest(record.key, testMode)}
                />
              </span>
            </div>
          </div>
        );
      })}
    </>
  );
}
