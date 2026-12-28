import { useEffect, useState, useSyncExternalStore } from 'react';

export interface UpDown {
  up: number;
  down: number;
}

export interface LiveCounterStore<K extends string | number> {
  subscribe: (listener: () => void) => () => void;
  get: (key: K) => UpDown | undefined;
}

export function sameCounters<K extends string | number>(
  a: Record<K, UpDown>,
  b: Record<K, UpDown>,
): boolean {
  const aKeys = Object.keys(a) as K[];
  if (aKeys.length !== Object.keys(b).length) return false;
  for (const key of aKeys) {
    const left = a[key];
    const right = b[key];
    if (!right || left.up !== right.up || left.down !== right.down) return false;
  }
  return true;
}

function createLiveCounterStore<K extends string | number>(initial: Record<K, UpDown>) {
  let current = initial;
  const listeners = new Set<() => void>();
  return {
    publish(next: Record<K, UpDown>) {
      if (next === current) return;
      current = next;
      for (const listener of listeners) listener();
    },
    subscribe(listener: () => void) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    get: (key: K): UpDown | undefined => current[key],
  };
}

// The store never changes identity, so a table can pass it to its cells and stay
// memoised while a WebSocket tick re-renders only the cells reading a moved value.
export function useLiveCounterStore<K extends string | number>(
  counters: Record<K, UpDown>,
): LiveCounterStore<K> {
  const [store] = useState(() => createLiveCounterStore(counters));
  useEffect(() => store.publish(counters), [store, counters]);
  return store;
}

// Two primitive snapshots: an equal value in a fresh object must not re-render the cell.
export function useLiveCounter<K extends string | number>(
  store: LiveCounterStore<K>,
  key: K,
): UpDown {
  const up = useSyncExternalStore(store.subscribe, () => store.get(key)?.up ?? 0);
  const down = useSyncExternalStore(store.subscribe, () => store.get(key)?.down ?? 0);
  return { up, down };
}
