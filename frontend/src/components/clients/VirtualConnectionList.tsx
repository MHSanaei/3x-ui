import { useTranslation } from 'react-i18next';
import { Alert, Button, Card, Tag, Typography } from 'antd';
import { DownloadOutlined } from '@ant-design/icons';

import { FileManager } from '@/utils';
import type { VirtualConnection } from '@/schemas/virtualConnection';
import './VirtualConnectionList.css';

interface VirtualConnectionListProps {
  connections: VirtualConnection[];
}

const PROTOCOL_LABEL: Record<VirtualConnection['protocol'], string> = {
  openvpn: 'OpenVPN',
};

const PROTOCOL_HINT: Record<VirtualConnection['protocol'], string> = {
  openvpn: 'subscription.vpn.openvpnHint',
};

function download(connection: VirtualConnection) {
  if (connection.config && connection.configFilename) {
    FileManager.downloadTextFile(connection.config, connection.configFilename);
  }
}

export default function VirtualConnectionList({ connections }: VirtualConnectionListProps) {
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
            <div className="vpn-connection-actions">
              {connection.config && connection.configFilename && (
                <Button
                  type="primary"
                  icon={<DownloadOutlined aria-hidden />}
                  onClick={() => download(connection)}
                >
                  {t('subscription.vpn.downloadProfile')}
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
