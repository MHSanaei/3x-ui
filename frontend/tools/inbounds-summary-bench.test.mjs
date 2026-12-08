import assert from 'node:assert/strict';
import { test } from 'node:test';
import { makeFixture, measure } from './inbounds-summary-bench.mjs';

test('fixed inbound count does not introduce membership arrays in summary', () => {
  for (const size of [1000, 10000, 54000, 108000]) {
    const { legacy, summary } = makeFixture(size);
    assert.equal(summary.obj.length, 20);
    assert.equal(
      summary.obj.reduce((sum, row) => sum + row.counts.total, 0),
      size,
    );
    assert.equal(
      legacy.obj.reduce((sum, row) => sum + row.clientStats.length, 0),
      size,
    );
    assert.ok(
      legacy.obj.every(
        (row) => new Set(row.clientStats.map((c) => c.email)).size === row.clientStats.length,
      ),
    );
    assert.ok(summary.obj.every((row) => !('settings' in row) && !('clientStats' in row)));
    assert.ok(Buffer.byteLength(JSON.stringify(summary)) < 10000);
  }
});

test('measurement returns bytes and sample metadata', () => {
  const result = measure(makeFixture(100).summary, 3);
  assert.equal(result.samples, 3);
  assert.ok(result.decodedBytes > 0 && result.gzipBytes > 0);
  assert.ok(result.parseMs.p99 >= result.parseMs.p50);
});
