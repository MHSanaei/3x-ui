import { useTranslation } from 'react-i18next';

import { SockoptForm } from '@/pages/xray/outbounds/transport';

import OutboundSubtreeJsonForm from './OutboundSubtreeJsonForm';
import { serializeOverride } from './helpers';

/*
 * Sockopt override editor — reuses the outbound SockoptForm (which carries its
 * own enable Switch and writes streamSettings.sockopt). Serialized to the host's
 * sockoptParams JSON string.
 *
 * A host is the client/dialer side, so the inbound-only sockopt keys are dropped
 * from the output. Verified against xray-core transport/internet/sockopt_*.go:
 * only V6Only and the handler-level acceptProxyProtocol / trustedXForwardedFor
 * are inbound-only — tproxy (IP_TRANSPARENT) and keepalive/interface ARE applied
 * on the outbound/dialer socket, so they stay. The outbound form no longer shows
 * the inbound-only keys, but its default object still seeds them, so strip here.
 */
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
