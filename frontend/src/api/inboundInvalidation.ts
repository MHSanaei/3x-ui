import type { QueryClient, QueryKey } from '@tanstack/react-query';

import { keys } from './queryKeys';

export const INBOUND_MUTATION_EVENT = 'panel:inbound-mutation';
export const PANEL_SESSION_END_EVENT = 'panel:session-end';

// Summary refreshes are coordinated in the mounted Inbounds page. Open badge
// pages retain their own foreground refresh and revision checks.
export function isLegacyInboundQuery({ queryKey }: { queryKey: QueryKey }) {
  return queryKey[1] !== keys.inbounds.summary()[1] && queryKey[1] !== keys.inbounds.badges()[1];
}

export function invalidateInboundQueries(queryClient: QueryClient) {
  window.dispatchEvent(new Event(INBOUND_MUTATION_EVENT));
  return queryClient.invalidateQueries({
    queryKey: keys.inbounds.root(),
    predicate: isLegacyInboundQuery,
  });
}

export function endPanelSession() {
  window.dispatchEvent(new Event(PANEL_SESSION_END_EVENT));
}
