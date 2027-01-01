import { describe, expect, it } from 'vitest';

import { subscriptionUrl } from '@/lib/clients/subscription-url';

describe('subscriptionUrl', () => {
  it.each([
    ['https://sub.test/s/', 'vip#1?a%2F', 'https://sub.test/s/vip%231%3Fa%252F'],
    ['https://sub.test/s', 'abc', 'https://sub.test/s/abc'],
    ['https://sub.test/?token=', 'a&b', 'https://sub.test/?token=a%26b'],
    ['', 'abc', ''],
    ['https://sub.test/s/', '', ''],
  ])('%s + %s', (base, subId, url) => {
    expect(subscriptionUrl(base, subId)).toBe(url);
  });
});
