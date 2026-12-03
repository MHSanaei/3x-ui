import { BlobReader, Uint8ArrayReader, ZipWriter } from '@zip.js/zip.js';

import {
  INBOUND_PEER_PAGE_SIZE,
  InboundInfoPageSchema,
  inboundPeerExportPath,
} from '@/api/inboundInfo';
import { inboundFromDb } from '@/lib/xray/inbound-from-db';
import type { GenWireguardFanoutInput } from '@/lib/xray/inbound-link';
import { DBInbound, coerceInboundJsonField, type DBInboundInit } from '@/models/dbinbound';

import { peerConfFileName } from './helpers';
import { infoLinkInput, tunnelInfoOutputs } from './peerLinks';
import type { InboundInfoModalProps } from './types';

type ExportOptions = Pick<InboundInfoModalProps, 'hosts' | 'nodeAddress' | 'subSettings'>;

export async function buildInboundPeerArchive(
  id: number,
  options: ExportOptions,
  signal: AbortSignal,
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
  // Pack small ZIP writes into buffers so a large export does not create hundreds
  // of thousands of separate browser Blob parts.
  const archiveChunks: BlobPart[] = [];
  const bufferSize = 1024 * 1024;
  let buffer = new Uint8Array(bufferSize);
  let written = 0;
  const writer = new WritableStream<Uint8Array>({
    write(chunk) {
      let offset = 0;
      while (offset < chunk.length) {
        const length = Math.min(chunk.length - offset, buffer.length - written);
        buffer.set(chunk.subarray(offset, offset + length), written);
        offset += length;
        written += length;
        if (written === buffer.length) {
          archiveChunks.push(buffer);
          buffer = new Uint8Array(bufferSize);
          written = 0;
        }
      }
    },
  });
  const zip = new ZipWriter(writer, { level: 0, useWebWorkers: false, zip64: true });
  const encoder = new TextEncoder();
  const linkChunks: BlobPart[] = [];
  let peerOffset = 0;
  let total: number | undefined;
  let pending = '';
  let configCount = 0;
  let exportInput: GenWireguardFanoutInput | undefined;
  let protocol: string | undefined;

  async function addPage(line: string) {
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
    if (peerOffset === 0) {
      protocol = inbound.protocol;
      // Resolve Host overrides once so a randomized CIDR stays consistent across the archive.
      exportInput = infoLinkInput(
        inbound,
        options.hosts ?? [],
        options.nodeAddress,
        options.subSettings?.publicHost,
      );
    }
    const output = tunnelInfoOutputs(
      exportInput && {
        ...exportInput,
        peerOffset,
        inbound: {
          ...exportInput.inbound,
          settings: inboundFromDb(inbound).settings,
        } as GenWireguardFanoutInput['inbound'],
      },
    );
    for (const [index, variants] of output.configs.entries()) {
      for (const [endpoint, config] of variants.entries()) {
        if (!config) continue;
        signal.throwIfAborted();
        await zip.add(
          peerConfFileName(peerOffset + index, endpoint, variants.length),
          new Uint8ArrayReader(encoder.encode(config)),
          { signal },
        );
        configCount++;
      }
    }
    const text = output.links.flat().filter(Boolean).join('\r\n');
    if (text) linkChunks.push((linkChunks.length ? '\r\n' : '') + text);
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
        await addPage(pending.slice(0, newline));
        pending = pending.slice(newline + 1);
        newline = pending.indexOf('\n');
      }
      // Yield between network chunks so a large download can be cancelled.
      await new Promise<void>((resolve) => window.setTimeout(resolve, 0));
    }
    if (pending !== '' || total !== peerOffset || (!configCount && !linkChunks.length)) {
      throw new Error('Incomplete inbound peer export');
    }
    if (linkChunks.length) {
      await zip.add('links.txt', new BlobReader(new Blob(linkChunks)), { signal });
    }
    signal.throwIfAborted();
    await zip.close();
    return new Blob([...archiveChunks, buffer.subarray(0, written)], { type: 'application/zip' });
  } finally {
    await reader.cancel().catch(() => undefined);
  }
}

export function saveInboundPeerArchive(blob: Blob, inboundID: number) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = `inbound-${inboundID}-peers.zip`;
  document.body.append(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 0);
}
