import { describe, expect, it } from 'vitest';
import { TimeFormatter } from '@/utils';

const MINUTE = 60;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;

describe('TimeFormatter.formatSecond', () => {
  it.each([
    [59 * MINUTE + 40, '59m'],
    [23 * HOUR + 50 * MINUTE, '23h'],
    [DAY + 23 * HOUR + 45 * MINUTE, '1d 23h'],
    [2 * DAY + 40 * MINUTE, '2d'],
  ])('rounds %i seconds down to %s', (seconds, shown) => {
    expect(TimeFormatter.formatSecond(seconds)).toBe(shown);
  });
});
