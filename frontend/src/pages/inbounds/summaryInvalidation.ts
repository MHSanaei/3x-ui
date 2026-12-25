export const SUMMARY_REFRESH_INTERVAL_MS = 30_000;
export const SUMMARY_MIN_REFRESH_INTERVAL_MS = 15_000;
const coalesceMs = 250;
const maxRetryMs = 60_000;

// The endpoint returns all rows, so one dirty bit retains every kind of change.
// On a healthy foreground connection, dirty work waits at most one interval
// (or the duration of an outstanding request) before the next refresh starts.
export function scheduleSummaryRefresh(
  refresh: () => Promise<void>,
  canRefresh: () => boolean,
  lastFetchAt = -Infinity,
) {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let earliest = lastFetchAt + SUMMARY_MIN_REFRESH_INTERVAL_MS;
  let retryAt = 0;
  let retryMs = SUMMARY_MIN_REFRESH_INTERVAL_MS;
  let pending = false;
  let running = false;
  let epoch = 0;
  let stopped = false;

  function schedule() {
    if (stopped || running || timer !== undefined || !pending || !canRefresh()) return;
    const now = Date.now();
    timer = setTimeout(() => void flush(), Math.max(coalesceMs, earliest - now, retryAt - now));
  }

  async function flush() {
    timer = undefined;
    if (!canRefresh() || !pending || stopped) return;
    const requestEpoch = epoch;
    const startedAt = Date.now();
    pending = false;
    running = true;
    earliest = startedAt + SUMMARY_MIN_REFRESH_INTERVAL_MS;
    try {
      await refresh();
      if (epoch === requestEpoch) {
        const durationMs = Math.max(0, Date.now() - startedAt);
        const cooldown = Math.min(
          maxRetryMs,
          Math.max(SUMMARY_MIN_REFRESH_INTERVAL_MS, durationMs * 4),
        );
        earliest = Math.max(earliest, startedAt + cooldown);
        retryAt = 0;
        retryMs = SUMMARY_MIN_REFRESH_INTERVAL_MS;
      }
    } catch {
      if (epoch === requestEpoch) {
        pending = true;
        retryAt = Date.now() + retryMs;
        retryMs = Math.min(maxRetryMs, retryMs * 2);
      }
    } finally {
      running = false;
      schedule();
    }
  }

  function reset() {
    epoch++;
    clearTimeout(timer);
    timer = undefined;
    pending = false;
    retryAt = 0;
    retryMs = SUMMARY_MIN_REFRESH_INTERVAL_MS;
  }

  return {
    invalidate() {
      pending = true;
      schedule();
    },
    noteFetch() {
      earliest = Date.now() + SUMMARY_MIN_REFRESH_INTERVAL_MS;
      clearTimeout(timer);
      timer = undefined;
      schedule();
    },
    reset,
    stop() {
      stopped = true;
      reset();
    },
  };
}
