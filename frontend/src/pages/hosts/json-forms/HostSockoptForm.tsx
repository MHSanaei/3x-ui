import { useTranslation } from 'react-i18next';

import { SockoptForm } from '@/pages/xray/outbounds/transport';

import OutboundSubtreeJsonForm from './OutboundSubtreeJsonForm';
import { serializeOverride } from './helpers';

/** Serialized to the host's sockoptParams. A host is the dialer side, so the keys xray
 *  applies only to a listener are stripped; the outbound form still seeds them. */
const INBOUND_ONLY_SOCKOPT = ['acceptProxyProtocol', 'V6Only', 'trustedXForwardedFor'];

function serializeClientSockopt(sockopt: unknown): string {
  if (!sockopt || typeof sockopt !== 'object') return serializeOverride(sockopt);
  const copy = { ...(sockopt as Record<string, unknown>) };
  for (const key of INBOUND_ONLY_SOCKOPT) delete copy[key];
  return serializeOverride(copy);
}

export default function HostSockoptForm({
  value,
  onChange,
}: {
  value?: string;
  onChange?: (next: string) => void;
}) {
  const { t } = useTranslation();
  return (
    <OutboundSubtreeJsonForm
      value={value}
      onChange={onChange}
      path={['streamSettings', 'sockopt']}
      serialize={serializeClientSockopt}
      render={() => (
        <SockoptForm
          dialerProxyMode="text"
          dialerProxyPlaceholder={t('pages.hosts.dialerProxyPlaceholder')}
          dialerProxyHint={t('pages.hosts.dialerProxyHint')}
        />
      )}
    />
  );
}
