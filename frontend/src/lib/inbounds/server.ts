interface Placed {
  nodeId?: number | null;
  originNodeGuid?: string;
}

/**
 * Names the server an inbound runs on, only to compare it with others. A node also lists the inbounds of
 * its own nodes, under its id and their origin.
 */
export function inboundServer(inbound: Placed, nodes: { id: number; guid?: string }[]): string {
  if (typeof inbound.nodeId !== 'number') return 'panel';
  const own = `node:${inbound.nodeId}`;
  const guid = nodes.find((node) => node.id === inbound.nodeId)?.guid;
  const origin = inbound.originNodeGuid;
  return !guid || !origin || origin === guid || origin === own ? own : `${own}/${origin}`;
}
