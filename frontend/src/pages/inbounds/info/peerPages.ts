import type { z } from 'zod';

import {
  INBOUND_PEER_PAGE_SIZE,
  InboundInfoPageSchema,
  inboundPeerExportPath,
} from '@/api/inboundInfo';
import { DBInbound, coerceInboundJsonField, type DBInboundInit } from '@/models/dbinbound';
import type { TunnelEndpoint } from '@/schemas/client';

interface InboundPeerPage {
  inbound: DBInbound;
  peerOffset: number;
  peerEndpoints: z.infer<typeof InboundInfoPageSchema>['peerEndpoints'];
}

// Hands over every peer of a tunnel inbound in order, page by page, and fails when the stream ends
// before the total it announced.
export async function walkInboundPeerPages(
  id: number,
  signal: AbortSignal,
  visit: (page: InboundPeerPage) => Promise<void> | void,
) {
  const response = await fetch(inboundPeerExportPath(id), {
    credentials: 'same-origin',
    headers: { 'X-Requested-With': 'XMLHttpRequest' },
    signal,
  });
  if (
    !response.ok ||
    !response.body ||
    !response.headers.get('Content-Type')?.startsWith('application/x-ndjson')
  ) {
    throw new Error('Unable to load inbound peers');
  }
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let peerOffset = 0;
  let total: number | undefined;
  let pending = '';
  let protocol: string | undefined;

  async function readPage(line: string) {
    const page = InboundInfoPageSchema.parse(JSON.parse(line));
    const inbound = new DBInbound(page.inbound as DBInboundInit);
    const settings = coerceInboundJsonField(inbound.settings);
    const peers =
      Array.isArray(settings.clients) && settings.clients.length
        ? settings.clients
        : Array.isArray(settings.peers)
          ? settings.peers
          : [];
    if (
      inbound.id !== id ||
      (!inbound.isWireguard && !inbound.isAmneziawg) ||
      !peers.length ||
      peers.length > INBOUND_PEER_PAGE_SIZE ||
      (protocol !== undefined && protocol !== inbound.protocol) ||
      page.peerOffset !== peerOffset ||
      (total !== undefined && total !== page.totalPeers) ||
      page.peerOffset + peers.length > page.totalPeers
    ) {
      throw new Error('Incomplete inbound peer export');
    }
    protocol = inbound.protocol;
    await visit({ inbound, peerOffset, peerEndpoints: page.peerEndpoints });
    peerOffset += peers.length;
    total = page.totalPeers;
  }

  try {
    for (;;) {
      const next = await reader.read();
      if (next.done) break;
      pending += next.value;
      let newline = pending.indexOf('\n');
      while (newline >= 0) {
        signal.throwIfAborted();
        await readPage(pending.slice(0, newline));
        pending = pending.slice(newline + 1);
        newline = pending.indexOf('\n');
      }
      // Yield between network chunks so a large download can be cancelled.
      await new Promise<void>((resolve) => window.setTimeout(resolve, 0));
    }
    if (pending !== '' || total !== peerOffset) throw new Error('Incomplete inbound peer export');
  } finally {
    await reader.cancel().catch(() => undefined);
  }
}

// The hosts that the rules of each peer choose, for an export that has the whole inbound already.
export async function fetchInboundPeerEndpoints(id: number) {
  const endpoints: Record<string, TunnelEndpoint[]> = {};
  await walkInboundPeerPages(id, new AbortController().signal, (page) => {
    Object.assign(endpoints, page.peerEndpoints);
  });
  return endpoints;
}
