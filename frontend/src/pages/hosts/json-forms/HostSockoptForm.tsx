import { useMemo } from 'react';
import { useTranslation } from 'react-i18next';

import { useRawHostsQuery, type RawHost } from '@/api/queries/useRawHostsQuery';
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

// The tag the subscription renderer resolves to this host's outbound for the same client.
const hostDialerProxyValue = (groupId: string) => `host-${groupId}`;

function hostOptionLabel(host: RawHost): string {
  const name = host.remark || host.address || 'Host';
  const address = host.address && host.remark ? ` (${host.address})` : '';
  return `${name}${address}`;
}

export default function HostSockoptForm({
  value,
  onChange,
  excludeGroupId,
}: {
  value?: string;
  onChange?: (next: string) => void;
  // The edited host's own rows share this form's sockopt, so chaining to them is a loop.
  excludeGroupId?: string;
}) {
  const { t } = useTranslation();
  const { hosts } = useRawHostsQuery();
  // A disabled host renders no hop, so chaining through it would drop the config.
  // A group is one choice however many inbounds it spans.
  const dialerProxyOptions = useMemo(() => {
    const seen = new Set<string>();
    return hosts.flatMap((host) => {
      const groupId = host.groupId;
      if (!groupId || host.isDisabled || groupId === excludeGroupId || seen.has(groupId)) return [];
      seen.add(groupId);
      return [{ value: hostDialerProxyValue(groupId), label: hostOptionLabel(host) }];
    });
  }, [hosts, excludeGroupId]);
  return (
    <OutboundSubtreeJsonForm
      value={value}
      onChange={onChange}
      path={['streamSettings', 'sockopt']}
      serialize={serializeClientSockopt}
      render={() => (
        <SockoptForm
          dialerProxyOptions={dialerProxyOptions}
          dialerProxyPlaceholder={t('pages.hosts.dialerProxyPlaceholder')}
          dialerProxyHint={t('pages.hosts.dialerProxyHint')}
        />
      )}
    />
  );
}
