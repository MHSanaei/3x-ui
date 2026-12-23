import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { useMinuteClock } from '@/hooks/useMinuteClock';

describe('useMinuteClock', () => {
  beforeEach(() => {
    vi.useFakeTimers({ now: 1_000_000 });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('shows the current time as soon as it is enabled, then ticks every minute', () => {
    const { result, rerender } = renderHook(({ enabled }) => useMinuteClock(enabled), {
      initialProps: { enabled: false },
    });
    act(() => vi.advanceTimersByTime(150_000));
    expect(result.current).toBe(1_000_000);

    rerender({ enabled: true });
    expect(result.current).toBe(1_150_000);

    act(() => vi.advanceTimersByTime(60_000));
    expect(result.current).toBe(1_210_000);
  });

  it('does not render twice when it starts enabled', () => {
    let renders = 0;
    renderHook(() => {
      renders += 1;
      return useMinuteClock(true);
    });
    expect(renders).toBe(1);
  });
});
