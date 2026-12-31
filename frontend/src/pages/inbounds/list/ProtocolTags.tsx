import { Tag } from 'antd';

import {
  mixedNetworkLabel,
  networkLabel,
  readStreamHints,
  shadowsocksNetworkLabel,
  tunnelNetworkLabel,
} from './helpers';
import type { DBInboundRecord } from './types';

function networkTags(record: DBInboundRecord): string[] {
  if (record.isWireguard || record.isAmneziawg || record.isHysteria || record.isTuic) {
    return ['UDP'];
  }
  if (record.protocol === 'openvpn') {
    const settings = (record.settings ?? {}) as { transport?: string };
    return [(settings.transport || 'udp').toUpperCase()];
  }
  if (record.isSS) return [shadowsocksNetworkLabel(record.settings)];
  if (record.isTunnel) return [tunnelNetworkLabel(record.settings)];
  if (record.isMixed) return [mixedNetworkLabel(record.settings)];
  if (record.isVMess || record.isVLess || record.isTrojan) {
    const { network, isUdp } = readStreamHints(record.streamSettings);
    // Other transport names imply TCP.
    return [networkLabel(network), ...(isUdp ? ['UDP'] : [])];
  }
  return [];
}

function securityTag(record: DBInboundRecord): string | undefined {
  if (record.protocol === 'openvpn') return 'TLS';
  const proxied = record.isVMess || record.isVLess || record.isTrojan || record.isSS;
  if (!proxied && !record.isMixed && !record.isHTTP) return undefined;
  const { isTls, isReality } = readStreamHints(record.streamSettings);
  if (isTls) return 'TLS';
  return proxied && isReality ? 'Reality' : undefined;
}

export function ProtocolTags({ record }: { record: DBInboundRecord }) {
  const security = securityTag(record);
  return (
    <>
      <Tag color="purple">{record.protocol}</Tag>
      {networkTags(record).map((label) => (
        <Tag key={label} color="green">
          {label}
        </Tag>
      ))}
      {security && <Tag color="blue">{security}</Tag>}
    </>
  );
}
