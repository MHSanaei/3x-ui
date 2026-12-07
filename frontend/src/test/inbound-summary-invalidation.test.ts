import { afterEach, expect, it, vi } from 'vitest';

import { scheduleSummaryRefresh } from '@/pages/inbounds/summaryInvalidation';

afterEach(() => vi.useRealTimers());

it('retains failed work and applies backoff even if invalidations continue', async () => {
  vi.useFakeTimers();
  const request = vi
    .fn<() => Promise<void>>()
    .mockRejectedValueOnce(new Error('temporary'))
    .mockRejectedValueOnce(new Error('temporary again'))
    .mockResolvedValue(undefined);
  const refresh = scheduleSummaryRefresh(request, () => true);

  refresh.invalidate();
  await vi.advanceTimersByTimeAsync(250);
  expect(request).toHaveBeenCalledTimes(1);
  refresh.invalidate();
  await vi.advanceTimersByTimeAsync(15_000);
  expect(request).toHaveBeenCalledTimes(2);
  refresh.invalidate();
  await vi.advanceTimersByTimeAsync(29_999);
  expect(request).toHaveBeenCalledTimes(2);
  await vi.advanceTimersByTimeAsync(1);
  expect(request).toHaveBeenCalledTimes(3);
  refresh.stop();
  await vi.advanceTimersByTimeAsync(60_000);
  expect(request).toHaveBeenCalledTimes(3);
});
