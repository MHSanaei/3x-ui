import { afterEach, expect, it, vi } from 'vitest';
import { BlobReader, TextWriter, ZipReader } from '@zip.js/zip.js';

import { buildInboundPeerArchive } from '@/pages/inbounds/info/peerExport';

const inboundID = 19;
const serverKey = 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=';
const peerKey = 'AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=';

function exportPage(peerOffset: number, totalPeers = 2, protocol = 'wireguard') {
  return {
    inbound: {
      id: inboundID,
      protocol,
      port: 51820,
      listen: '',
      remark: 'edge',
      settings: {
        secretKey: serverKey,
        server: { publicKey: serverKey, h1: '10-20' },
        clients: [
          {
            email: `client-${peerOffset + 1}`,
            publicKey: serverKey,
            privateKey: peerKey,
            allowedIPs: [`10.8.0.${peerOffset + 2}/32`],
          },
        ],
      },
      streamSettings: {
        externalProxy: [
          { dest: 'edge-a.example.test', port: 4443, forceTls: 'same', remark: 'A' },
          { dest: 'edge-b.example.test', port: 5443, forceTls: 'same', remark: 'B' },
        ],
      },
    },
    totalPeers,
    peerOffset,
  };
}

function mockExport(pages: unknown[]) {
  const data = new TextEncoder().encode(pages.map((page) => JSON.stringify(page) + '\n').join(''));
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(data.subarray(0, 61));
      controller.enqueue(data.subarray(61));
      controller.close();
    },
  });
  const fetch = vi
    .fn()
    .mockResolvedValue(
      new Response(stream, { headers: { 'Content-Type': 'application/x-ndjson' } }),
    );
  vi.stubGlobal('fetch', fetch);
  vi.stubGlobal('window', { setTimeout, location: { hostname: 'panel.example.test' } });
  return fetch;
}

afterEach(() => vi.unstubAllGlobals());

it.each(['wireguard', 'amneziawg'])(
  'archives ordered %s peer configurations and links for every host',
  async (protocol) => {
    const fetch = mockExport([exportPage(0, 2, protocol), exportPage(1, 2, protocol)]);
    const archive = await buildInboundPeerArchive(inboundID, {}, new AbortController().signal);
    expect(fetch.mock.calls.map(([url]) => url)).toEqual([
      `/panel/api/inbounds/${inboundID}/peerExport`,
    ]);
    const zip = new ZipReader(new BlobReader(archive));
    try {
      const files = await zip.getEntries();
      expect(files.map((file) => file.filename)).toEqual([
        'peer-1-1.conf',
        'peer-1-2.conf',
        'peer-2-1.conf',
        'peer-2-2.conf',
        'links.txt',
      ]);
      const result = await Promise.all(
        files.map((file) => {
          if (file.directory) throw new Error('Unexpected directory');
          return file.getData(new TextWriter());
        }),
      );
      expect(result[0]).toContain('# edge-A-1');
      expect(result[0]).toContain('Endpoint = edge-a.example.test:4443');
      expect(result[3]).toContain('# edge-B-2');
      expect(result[3]).toContain('Address = 10.8.0.3/32');
      const links = result[4]!.split('\r\n');
      expect(links).toHaveLength(4);
      if (protocol === 'wireguard') {
        expect(new URL(links[3]!).hash).toBe('#edge-B-2');
      } else {
        const encoded = links[3]!.slice('vpn://'.length).replace(/-/g, '+').replace(/_/g, '/');
        expect(atob(encoded)).toBe(result[3]);
      }
    } finally {
      await zip.close();
    }
  },
);

it('does not publish an archive when a peer stream ends before its advertised total', async () => {
  mockExport([exportPage(0)]);
  await expect(
    buildInboundPeerArchive(inboundID, {}, new AbortController().signal),
  ).rejects.toThrow('Incomplete inbound peer export');
});

it('cancels the reader when the export is interrupted', async () => {
  const controller = new AbortController();
  const cancel = vi.fn();
  const stream = new ReadableStream<Uint8Array>({
    start(reader) {
      reader.enqueue(new TextEncoder().encode(JSON.stringify(exportPage(0)) + '\n'));
      controller.abort();
    },
    cancel,
  });
  vi.stubGlobal(
    'fetch',
    vi
      .fn()
      .mockResolvedValue(
        new Response(stream, { headers: { 'Content-Type': 'application/x-ndjson' } }),
      ),
  );
  vi.stubGlobal('window', { setTimeout, location: { hostname: 'panel.example.test' } });
  await expect(buildInboundPeerArchive(inboundID, {}, controller.signal)).rejects.toMatchObject({
    name: 'AbortError',
  });
  expect(cancel).toHaveBeenCalledOnce();
});
