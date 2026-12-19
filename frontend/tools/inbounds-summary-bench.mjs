// Synthetic payload-shape probe only. Not an HTTP or production benchmark.
import { gzipSync } from 'node:zlib';
import { performance } from 'node:perf_hooks';
import { pathToFileURL } from 'node:url';

export function makeFixture(memberships, inboundCount = 20) {
  if (
    !Number.isSafeInteger(memberships) ||
    memberships < 0 ||
    !Number.isSafeInteger(inboundCount) ||
    inboundCount < 1
  ) {
    throw new RangeError('Invalid fixture size');
  }
  const attachments = Math.min(5, inboundCount);
  const legacy = Array.from({ length: inboundCount }, (_, i) => ({
    id: i + 1,
    remark: 'fixture-' + i,
    enable: true,
    protocol: 'vless',
    settings: { clients: [] },
    clientStats: [],
  }));
  for (let i = 0; i < memberships; i++) {
    const row = legacy[i % inboundCount];
    const email = 'fixture-' + Math.floor(i / attachments) + '@example.test';
    row.settings.clients.push({ email, enable: true, comment: '' });
    row.clientStats.push({
      email,
      enable: true,
      up: 12,
      down: 34,
      total: 1000,
      expiryTime: 0,
      lastOnline: 0,
    });
  }
  const summary = legacy.map((row) => ({
    id: row.id,
    remark: row.remark,
    enable: row.enable,
    protocol: row.protocol,
    counts: {
      total: row.settings.clients.length,
      active: row.settings.clients.length,
      disabled: 0,
      depleted: 0,
      expiring: 0,
    },
    online: null,
    onlineAttribution: 'pending',
  }));
  return { legacy: { success: true, obj: legacy }, summary: { success: true, obj: summary } };
}

function quantile(values, q) {
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.max(0, Math.ceil(q * sorted.length) - 1)];
}

export function measure(value, samples = 7) {
  if (!Number.isSafeInteger(samples) || samples < 1) throw new RangeError('Invalid sample count');
  const json = JSON.stringify(value);
  for (let i = 0; i < 2; i++) JSON.parse(json);
  const parse = [];
  const serialize = [];
  for (let i = 0; i < samples; i++) {
    let start = performance.now();
    JSON.parse(json);
    parse.push(performance.now() - start);
    start = performance.now();
    JSON.stringify(value);
    serialize.push(performance.now() - start);
  }
  return {
    decodedBytes: Buffer.byteLength(json),
    gzipBytes: gzipSync(json).length,
    samples,
    parseMs: { p50: quantile(parse, 0.5), p95: quantile(parse, 0.95), p99: quantile(parse, 0.99) },
    serializeMs: {
      p50: quantile(serialize, 0.5),
      p95: quantile(serialize, 0.95),
      p99: quantile(serialize, 0.99),
    },
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  for (const memberships of [1000, 10000, 54000, 108000]) {
    const fixture = makeFixture(memberships);
    console.log(
      JSON.stringify({
        synthetic: true,
        node: process.version,
        memberships,
        inboundCount: 20,
        legacy: measure(fixture.legacy),
        summary: measure(fixture.summary),
      }),
    );
  }
}
