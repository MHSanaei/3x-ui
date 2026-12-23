/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { BalancerObjectSchema } from '@/schemas/routing';

const fixtures = import.meta.glob<unknown>('./golden/fixtures/balancer/*.json', {
  eager: true,
  import: 'default',
});

function fixtureName(path: string): string {
  const file = path.split('/').pop() ?? path;
  return file.replace(/\.json$/, '');
}

// The core lower-cases the strategy, splits a comma separated selector and reads a missing cost
// value from the tag; one refused balancer left the whole template unnormalised.
describe('BalancerObjectSchema accepts what the core accepts', () => {
  it('reads the strategy in any letter case, a string selector and a cost without a value', () => {
    const parsed = BalancerObjectSchema.parse({
      tag: 'b',
      selector: 'de-,fr-',
      strategy: { type: 'LEASTLOAD', settings: { costs: [{ match: 'de-' }] } },
    });
    expect(parsed).toEqual({
      tag: 'b',
      selector: ['de-', 'fr-'],
      strategy: { type: 'leastLoad', settings: { costs: [{ regexp: false, match: 'de-' }] } },
    });
  });
});

describe('BalancerObjectSchema fixtures', () => {
  const entries = Object.entries(fixtures).sort(([a], [b]) => a.localeCompare(b));
  expect(
    entries.length,
    'expected at least one fixture under golden/fixtures/balancer',
  ).toBeGreaterThan(0);

  for (const [path, raw] of entries) {
    it(`parses ${fixtureName(path)} byte-stably`, () => {
      const parsed = BalancerObjectSchema.parse(raw);
      expect(parsed).toMatchSnapshot();
    });
  }
});
