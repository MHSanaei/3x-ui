import { describe, expect, it } from 'vitest';
import { TimeFormatter } from '@/utils';

describe('TimeFormatter.formatSecond', () => {
  it.each([
    [0, '0s'],
    [59.6, '59s'],
    [60, '1m'],
    [3580, '59m'],
    [3599, '59m'],
    [3600, '1h'],
    [5400, '1h'],
    [85800, '23h'],
    [86399, '23h'],
    [86400, '1d'],
    [89999, '1d'],
    [90000, '1d 1h'],
    [171900, '1d 23h'],
    [172799, '1d 23h'],
    [172800, '2d'],
    [175200, '2d'],
  ])('formats %s seconds as %s', (seconds, expected) => {
    expect(TimeFormatter.formatSecond(seconds)).toBe(expected);
  });
});
