import { useQuery } from '@tanstack/react-query';

import { keys } from '@/api/queryKeys';
import { fetchXrayConfig } from '@/hooks/useXraySetting';
import { isOutboundProtocol } from '@/schemas/primitives';
import {
  externalOutboundsOf,
  isPinnableOutbound,
  resolveOutboundAvailability,
} from '@/lib/xray/outbound-availability';

// Traffic pinned to a disabled outbound has nowhere to go, so no picker offers one.
function availabilityOf(data: Awaited<ReturnType<typeof fetchXrayConfig>>) {
  return resolveOutboundAvailability(data?.xraySetting, externalOutboundsOf(data));
}

// Available outbound (and balancer-eligible) tags the user can route an mtproto
// inbound's Telegram traffic to. Shares the cached xray config query so opening
// the inbound form costs no extra request when the Xray page was already
// visited; `select` derives just the tag list without disturbing other readers.
export function useOutboundTags(opts?: { excludeBlackhole?: boolean }) {
  const excludeBlackhole = opts?.excludeBlackhole ?? false;
  return useQuery({
    queryKey: keys.xray.config(),
    queryFn: fetchXrayConfig,
    staleTime: Infinity,
    select: (data): string[] => {
      const lost = availabilityOf(data);
      const tags = new Set<string>();
      for (const o of data?.xraySetting?.outbounds ?? []) {
        const ob = o as { tag?: string; protocol?: string } | null;
        if (!ob?.tag || !isPinnableOutbound(ob.tag, lost)) continue;
        if (excludeBlackhole && isOutboundProtocol(ob, 'blackhole')) continue;
        tags.add(ob.tag);
      }
      for (const t of data?.subscriptionOutboundTags ?? []) {
        if (t && isPinnableOutbound(t, lost)) tags.add(t);
      }
      // Balancers are valid routing targets too — injectMtprotoEgress emits a
      // balancerTag rule when the chosen tag names a balancer.
      const balancers = (
        data?.xraySetting?.routing as { balancers?: Array<{ tag?: string }> } | undefined
      )?.balancers;
      for (const b of balancers ?? []) {
        if (b?.tag && !lost.balancers.has(b.tag)) tags.add(b.tag);
      }
      return [...tags];
    },
  });
}

export interface OutboundTagGroups {
  outbounds: string[];
  balancers: string[];
}

// Same data as useOutboundTags, but keeps outbound and balancer tags apart so a
// picker can render them in labeled groups (like the panel-outbound selector)
// instead of one flat list.
export function useOutboundTagGroups(opts?: { excludeBlackhole?: boolean }) {
  const excludeBlackhole = opts?.excludeBlackhole ?? false;
  return useQuery({
    queryKey: keys.xray.config(),
    queryFn: fetchXrayConfig,
    staleTime: Infinity,
    select: (data): OutboundTagGroups => {
      const lost = availabilityOf(data);
      const outbounds = new Set<string>();
      for (const o of data?.xraySetting?.outbounds ?? []) {
        const ob = o as { tag?: string; protocol?: string } | null;
        if (!ob?.tag || !isPinnableOutbound(ob.tag, lost)) continue;
        if (excludeBlackhole && isOutboundProtocol(ob, 'blackhole')) continue;
        outbounds.add(ob.tag);
      }
      for (const t of data?.subscriptionOutboundTags ?? []) {
        if (t && isPinnableOutbound(t, lost)) outbounds.add(t);
      }
      const balancers: string[] = [];
      const bal = (
        data?.xraySetting?.routing as { balancers?: Array<{ tag?: string }> } | undefined
      )?.balancers;
      for (const b of bal ?? []) {
        if (b?.tag && !outbounds.has(b.tag) && !lost.balancers.has(b.tag)) balancers.push(b.tag);
      }
      return { outbounds: [...outbounds], balancers };
    },
  });
}
