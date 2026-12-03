import { useCallback, useMemo, useState, useSyncExternalStore } from 'react';
import type { NodeTelemetry } from '@/generated/types';

const FRESHNESS_MS = 30_000;

function expires(sample: NodeTelemetry, receivedAt?: number) {
  return receivedAt && sample.sampleAgeMillis != null
    ? receivedAt + FRESHNESS_MS - sample.sampleAgeMillis
    : sample.sampledAt + FRESHNESS_MS;
}

export function freshTelemetry(
  sample: NodeTelemetry | null | undefined,
  now: number,
  receivedAt?: number,
) {
  if (!sample) return undefined;
  const remaining = expires(sample, receivedAt) - now;
  return remaining > 0 && remaining <= FRESHNESS_MS ? sample : undefined;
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

export function aggregateTelemetry(samples: NodeTelemetry[]) {
  const cpu = samples.filter((host) => host.cpuPct != null);
  const memory = samples.filter(
    (host) =>
      host.memTotalBytes != null &&
      host.memTotalBytes > 0 &&
      host.memUsedBytes != null &&
      host.memUsedBytes <= host.memTotalBytes,
  );
  function sum(key: keyof NodeTelemetry, hosts = samples) {
    let total: number | undefined;
    for (const sample of hosts) {
      const value = sample[key];
      if (typeof value === 'number') total = (total ?? 0) + value;
    }
    return total;
  }
  const telemetry: NodeTelemetry = {
    sampledAt: 0,
    cpuPct: cpu.length ? (sum('cpuPct', cpu) ?? 0) / cpu.length : undefined,
    logicalCores: cpu.every((host) => host.logicalCores != null)
      ? sum('logicalCores', cpu)
      : undefined,
    memUsedBytes: sum('memUsedBytes', memory),
    memTotalBytes: sum('memTotalBytes', memory),
    memAvailableBytes: memory.every((host) => host.memAvailableBytes != null)
      ? sum('memAvailableBytes', memory)
      : undefined,
    netUp: sum('netUp'),
    netDown: sum('netDown'),
    tcpCount: sum('tcpCount'),
    udpCount: sum('udpCount'),
    load1: sum('load1'),
    load5: sum('load5'),
    load15: sum('load15'),
  };
  return { telemetry, cpuHosts: cpu.length, memoryHosts: memory.length };
}

export function reportingSample(sample: NodeTelemetry | null | undefined): sample is NodeTelemetry {
  if (!sample) return false;
  const { sampledAt: _time, sampleAgeMillis: _age, resourceScope: _scope, ...metrics } = sample;
  return Object.values(metrics).some((metric) => typeof metric === 'number');
}
