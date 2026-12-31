import { describe, expect, it } from 'vitest';

import { splitMatcherCsv } from '@/lib/xray/csv';

describe('splitMatcherCsv', () => {
  it.each([
    ['regexp:^a[bc,d]x$, example.org', ['regexp:^a[bc,d]x$', 'example.org']],
    ['regexp:^foo(a,b)$, example.org', ['regexp:^foo(a,b)$', 'example.org']],
    ['regexp:^a[{},]x$, domain:example.org', ['regexp:^a[{},]x$', 'domain:example.org']],
    ['regexp:^a[[:alpha:],]x$, example.org', ['regexp:^a[[:alpha:],]x$', 'example.org']],
    ['regexp:^a[]x,]$, example.org', ['regexp:^a[]x,]$', 'example.org']],
    ['regexp:^a[^]x,]$, example.org', ['regexp:^a[^]x,]$', 'example.org']],
    [String.raw`regexp:^\Q[a,b]\E$, other.test`, [String.raw`regexp:^\Q[a,b]\E$`, 'other.test']],
    [String.raw`regexp:^a\(b\,c\)$, other.test`, [String.raw`regexp:^a\(b\,c\)$`, 'other.test']],
    [
      String.raw`regexp:^\Qads.example, geosite:cn`,
      [String.raw`regexp:^\Qads.example`, 'geosite:cn'],
    ],
    ['regexp:^a{1,3}$, b.example', ['regexp:^a{1,3}$', 'b.example']],
    ['geoip:private, [2001:db8::1], 192.0.2.1', ['geoip:private', '[2001:db8::1]', '192.0.2.1']],
  ])('preserves matcher boundaries for %s', (input, expected) => {
    expect(splitMatcherCsv(input)).toEqual(expected);
  });
});
