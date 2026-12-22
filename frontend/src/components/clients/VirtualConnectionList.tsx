import { useTranslation } from 'react-i18next';
import { Alert, Button, Card, Tag, Tooltip, Typography } from 'antd';
import { CopyOutlined, DownloadOutlined } from '@ant-design/icons';

import { FileManager } from '@/utils';
import type { VirtualConnection } from '@/schemas/virtualConnection';
import './VirtualConnectionList.css';

interface VirtualConnectionListProps {
  connections: VirtualConnection[];
  onCopy: (value: string, toast?: string) => void;
}

const PROTOCOL_LABEL: Record<VirtualConnection['protocol'], string> = {
  openvpn: 'OpenVPN',
  l2tp: 'L2TP / IPsec',
  pptp: 'PPTP',
  ikev2: 'IKEv2',
  anyconnect: 'AnyConnect',
};

const PROTOCOL_HINT: Record<VirtualConnection['protocol'], string> = {
  openvpn: 'subscription.vpn.openvpnHint',
  l2tp: 'subscription.vpn.l2tpHint',
  pptp: 'subscription.vpn.pptpHint',
  ikev2: 'subscription.vpn.ikev2Hint',
  anyconnect: 'subscription.vpn.anyconnectHint',
};

interface DetailFieldProps {
  label: string;
  value: string;
  onCopy: (value: string, toast?: string) => void;
}

function DetailField({ label, value, onCopy }: DetailFieldProps) {
  const { t } = useTranslation();
  return (
    <div className="vpn-connection-field">
      <span className="vpn-connection-label">{label}</span>
      <span className="vpn-connection-value" dir="ltr">
        {value}
      </span>
      <Tooltip title={t('copy')}>
        <Button
          size="small"
          type="text"
          icon={<CopyOutlined aria-hidden />}
          aria-label={`${t('copy')} ${label}`}
          onClick={() => onCopy(value)}
        />
      </Tooltip>
    </div>
  );
}

function download(connection: VirtualConnection, kind: 'config' | 'ca') {
  if (kind === 'config' && connection.config && connection.configFilename) {
    FileManager.downloadTextFile(connection.config, connection.configFilename);
    return;
  }
  if (kind === 'ca' && connection.ca) {
    // iOS and Android only offer certificate installation for .crt/.cer.
    const extension = connection.protocol === 'ikev2' ? 'crt' : 'pem';
    FileManager.downloadTextFile(`${connection.ca}\n`, `ca-${connection.inboundId}.${extension}`);
  }
}

export default function VirtualConnectionList({ connections, onCopy }: VirtualConnectionListProps) {
  const { t } = useTranslation();

  if (connections.length === 0) return null;

  return (
    <div className="vpn-connection-list">
      {connections.map((connection) => {
        const label = PROTOCOL_LABEL[connection.protocol];
        return (
          <Card key={connection.inboundId} size="small" className="vpn-connection-card">
            <div className="vpn-connection-heading">
              <Tag color="geekblue">{label}</Tag>
              <span className="vpn-connection-remark">
                {connection.remark || connection.tag || `#${connection.inboundId}`}
              </span>
              {!connection.enable && <Tag color="default">{t('subscription.vpn.disabled')}</Tag>}
            </div>
            <Alert
              type="info"
              showIcon
              title={t(PROTOCOL_HINT[connection.protocol])}
              className="vpn-connection-hint"
            />
            <div className="vpn-connection-details">
              <DetailField
                label={t('subscription.vpn.server')}
                value={connection.server}
                onCopy={onCopy}
              />
              <DetailField
                label={t('subscription.vpn.port')}
                value={String(connection.port)}
                onCopy={onCopy}
              />
              {connection.transport && (
                <DetailField
                  label={t('subscription.vpn.transport')}
                  value={connection.transport.toUpperCase()}
                  onCopy={onCopy}
                />
              )}
              {connection.serverIdentity && (
                <DetailField
                  label={t('subscription.vpn.serverIdentity')}
                  value={connection.serverIdentity}
                  onCopy={onCopy}
                />
              )}
              <DetailField label={t('username')} value={connection.username} onCopy={onCopy} />
              <DetailField label={t('password')} value={connection.password} onCopy={onCopy} />
              {connection.psk && (
                <DetailField
                  label={t('subscription.vpn.preSharedKey')}
                  value={connection.psk}
                  onCopy={onCopy}
                />
              )}
            </div>
            <div className="vpn-connection-actions">
              {connection.config && connection.configFilename && (
                <Button
                  type="primary"
                  icon={<DownloadOutlined aria-hidden />}
                  onClick={() => download(connection, 'config')}
                >
                  {t('subscription.vpn.downloadProfile')}
                </Button>
              )}
              {connection.ca && (
                <Button
                  icon={<DownloadOutlined aria-hidden />}
                  onClick={() => download(connection, 'ca')}
                >
                  {t('subscription.vpn.downloadCa')}
                </Button>
              )}
              <Typography.Text type="secondary" className="vpn-connection-file">
                {connection.configFilename}
              </Typography.Text>
            </div>
          </Card>
        );
      })}
    </div>
  );
}
