import { Tag, Tooltip } from 'antd';
import { useTranslation } from 'react-i18next';

import type { OutboundRow } from './outbounds-tab-types';

export default function OpenVPNStatusTag({
  status,
}: {
  status: NonNullable<OutboundRow['openvpnStatus']>;
}) {
  const { t } = useTranslation();
  const labels = {
    disabled: t('pages.xray.openvpnDisabled'),
    notApplied: t('pages.xray.openvpnNotApplied'),
    connecting: t('pages.xray.openvpnConnecting'),
    connected: t('pages.xray.openvpnConnected'),
    reconnecting: t('pages.xray.openvpnReconnecting'),
    error: t('pages.xray.openvpnError'),
  };
  return (
    <Tooltip title={status.error}>
      <Tag
        color={
          status.state === 'connected' ? 'green' : status.state === 'error' ? 'red' : undefined
        }
      >
        {labels[status.state]}
      </Tag>
    </Tooltip>
  );
}
