import { useEffect, useState } from 'react';

// Relative expiry labels age on their own, so whoever draws them needs a render
// even when no data arrives. State-backed to keep render pure.
export function useMinuteClock(enabled: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!enabled) return;
    const id = window.setInterval(() => setNow(Date.now()), 60_000);
    return () => window.clearInterval(id);
  }, [enabled]);
  return now;
}
