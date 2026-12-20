import { useCallback, useMemo, useState, useSyncExternalStore } from 'react';
import type { NodeTelemetry } from '@/generated/types';

const FRESHNESS_MS = 30_000;

function expires(sample: NodeTelemetry, receivedAt?: number) {
  return receivedAt && sample.sampleAgeMillis != null
    ? receivedAt + FRESHNESS_MS - sample.sampleAgeMillis
    : sample.sampledAt + FRESHNESS_MS;
}

function freshTelemetry(
  sample: NodeTelemetry | null | undefined,
  now: number,
  receivedAt?: number,
) {
  if (!sample) return undefined;
  const remaining = expires(sample, receivedAt) - now;
  return remaining > 0 && remaining <= FRESHNESS_MS ? sample : undefined;
}

// A node's sample counts only while the node is enabled, online and the sample is fresh.
export function liveTelemetry(
  node: { enable?: boolean; status?: string; telemetry?: NodeTelemetry | null },
  now: number,
  receivedAt?: number,
) {
  return node.enable && node.status === 'online'
    ? freshTelemetry(node.telemetry, now, receivedAt)
    : undefined;
}

export function useTelemetryClock(
  samples: readonly (NodeTelemetry | null | undefined)[],
  receivedAt?: number,
) {
  const [mountedAt] = useState(Date.now);
  const deadlines = useMemo(
    () =>
      samples
        .flatMap((sample) => (sample ? [expires(sample, receivedAt)] : []))
        .sort((a, b) => a - b),
    [samples, receivedAt],
  );
  const subscribe = useCallback(
    (refresh: () => void) => {
      let timer: number | undefined;
      const schedule = () => {
        const now = Date.now();
        const deadline = deadlines.find((time) => time > now && time <= now + FRESHNESS_MS);
        if (deadline !== undefined) {
          timer = window.setTimeout(() => {
            refresh();
            schedule();
          }, deadline - now);
        }
      };
      schedule();
      return () => window.clearTimeout(timer);
    },
    [deadlines],
  );
  const snapshot = () => {
    const now = Date.now();
    const latestExpiry = deadlines.reduce((last, time) => (time <= now ? time : last), 0);
    return Math.max(mountedAt, receivedAt ?? 0, latestExpiry);
  };
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}
