import type { QueryClient, QueryKey } from '@tanstack/react-query';

import { keys } from './queryKeys';

export const PANEL_SESSION_END_EVENT = 'panel:session-end';

// WebSocket traffic uses the summary refresh scheduler. Badge pages keep
// their own refresh and revision checks.
export function isLegacyInboundQuery({ queryKey }: { queryKey: QueryKey }) {
  return queryKey[1] !== keys.inbounds.summary()[1] && queryKey[1] !== keys.inbounds.badges()[1];
}

export async function invalidateInboundQueries(queryClient: QueryClient) {
  const summary = { queryKey: keys.inbounds.summary(), exact: true };
  // A request started before this mutation may still be reading old rows.
  await queryClient.cancelQueries(summary);
  await Promise.all([
    queryClient.invalidateQueries(summary),
    queryClient.invalidateQueries({
      queryKey: keys.inbounds.root(),
      predicate: isLegacyInboundQuery,
    }),
  ]);
}

export function endPanelSession() {
  window.dispatchEvent(new Event(PANEL_SESSION_END_EVENT));
}
