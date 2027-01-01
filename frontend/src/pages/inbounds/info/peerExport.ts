import { BlobReader, Uint8ArrayReader, ZipWriter } from '@zip.js/zip.js';

import { inboundFromDb } from '@/lib/xray/inbound-from-db';
import type { GenTunnelFanoutInput } from '@/lib/xray/inbound-link';

import { peerConfFileName } from './helpers';
import { infoLinkInput, tunnelInfoOutputs } from './peerLinks';
import { walkInboundPeerPages } from './peerPages';
import type { InboundInfoModalProps } from './types';

type ExportOptions = Pick<InboundInfoModalProps, 'hosts' | 'nodeAddress' | 'subSettings'>;

export async function buildInboundPeerArchive(
  id: number,
  options: ExportOptions,
  signal: AbortSignal,
) {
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
  let configCount = 0;
  let exportInput: GenTunnelFanoutInput | undefined;

  await walkInboundPeerPages(id, signal, async ({ inbound, peerOffset, peerEndpoints }) => {
    if (peerOffset === 0) {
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
        peerEndpoints,
        inbound: {
          ...exportInput.inbound,
          settings: inboundFromDb(inbound).settings,
        } as GenTunnelFanoutInput['inbound'],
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
  });
  if (!configCount && !linkChunks.length) throw new Error('Incomplete inbound peer export');
  if (linkChunks.length) {
    await zip.add('links.txt', new BlobReader(new Blob(linkChunks)), { signal });
  }
  signal.throwIfAborted();
  await zip.close();
  return new Blob([...archiveChunks, buffer.subarray(0, written)], { type: 'application/zip' });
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
