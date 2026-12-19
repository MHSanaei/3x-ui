import type { NodeRecord } from '@/schemas/node';

export type RoutingSyncState = 'none' | 'synced' | 'pending' | 'removing' | 'failed';

type RoutingFields = Pick<NodeRecord, 'sharedRouting' | 'routingHash' | 'routingError'>;

// policyHash is the hash of the enabled shared rules; empty when there are none.
export function routingSyncState(node: RoutingFields, policyHash: string): RoutingSyncState {
  const held = node.routingHash || '';
  if (node.routingError) return 'failed';
  if (!node.sharedRouting) return held ? 'removing' : 'none';
  return held === policyHash ? 'synced' : 'pending';
}

// A node's refusal is either one of the panel's own codes or the node's own words.
export function routingRefusalText(error: string, t: (key: string) => string): string {
  if (error === 'unsupported') return t('pages.nodes.routing.unsupported');
  if (error === 'forbidden') return t('pages.nodes.routing.forbidden');
  return error;
}
