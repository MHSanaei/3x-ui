import { useCallback, useSyncExternalStore } from 'react';

import { SizeFormatter } from '@/utils';

export type SpeedUnit = 'bytes' | 'bits';

const STORAGE_KEY = 'speedUnit';
const listeners = new Set<() => void>();
// The tab's own copy is the source of truth, so the switch works with storage blocked.
let currentUnit: SpeedUnit | undefined;

function loadUnit(): SpeedUnit {
  try {
    return localStorage.getItem(STORAGE_KEY) === 'bits' ? 'bits' : 'bytes';
  } catch {
    return 'bytes';
  }
}

function readUnit(): SpeedUnit {
  currentUnit ??= loadUnit();
  return currentUnit;
}

export function setSpeedUnit(unit: SpeedUnit) {
  currentUnit = unit;
  try {
    localStorage.setItem(STORAGE_KEY, unit);
  } catch {}
  listeners.forEach((fn) => fn());
}

function subscribe(fn: () => void) {
  listeners.add(fn);
  return () => {
    listeners.delete(fn);
  };
}

export function useSpeedUnit(): SpeedUnit {
  return useSyncExternalStore(subscribe, readUnit, () => 'bytes');
}

export function useSpeedFormatter(): (bytesPerSec: number | null | undefined) => string {
  const unit = useSpeedUnit();
  return useCallback(
    (bytesPerSec) =>
      unit === 'bits'
        ? SizeFormatter.bitSpeedFormat(bytesPerSec)
        : SizeFormatter.speedFormat(bytesPerSec),
    [unit],
  );
}
