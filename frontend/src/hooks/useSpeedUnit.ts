import { useCallback, useSyncExternalStore } from 'react';

import { SizeFormatter } from '@/utils';

export type SpeedUnit = 'bytes' | 'bits';

const STORAGE_KEY = 'speedUnit';
const listeners = new Set<() => void>();

function readUnit(): SpeedUnit {
  try {
    return localStorage.getItem(STORAGE_KEY) === 'bits' ? 'bits' : 'bytes';
  } catch {
    return 'bytes';
  }
}

export function setSpeedUnit(unit: SpeedUnit) {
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
