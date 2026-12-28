import { useState, useSyncExternalStore } from 'react';

const idle = () => () => {};

function createMinuteClock() {
  let now = Date.now();
  return {
    now: () => now,
    subscribe(listener: () => void) {
      const refresh = () => {
        now = Date.now();
        listener();
      };
      // It stood still while disabled; a second of drift is not worth a render.
      if (Date.now() - now >= 1000) refresh();
      const id = window.setInterval(refresh, 60_000);
      return () => window.clearInterval(id);
    },
  };
}

// Relative expiry labels age on their own, so whoever draws them needs a render
// even when no data arrives. An external store keeps render pure.
export function useMinuteClock(enabled: boolean): number {
  const [clock] = useState(createMinuteClock);
  return useSyncExternalStore(enabled ? clock.subscribe : idle, clock.now);
}
