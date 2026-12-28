import type { MultiplexForm } from '@/schemas/forms/outbound-form';

type Raw = Record<string, unknown>;

export const MULTIPLEX_PROTOCOLS: ReadonlySet<string> = new Set(['vmess', 'vless']);

function count(value: unknown): number {
  return typeof value === 'number' && Number.isInteger(value) ? value : 0;
}

// Mirrors outboundcompat.Multiplex: xray-core 26.12.22 (#7364) ignores the outbound-level
// mux, which pasted JSON still carries. A negative count was "off", 0 ran as 8.
function multiplexFromLegacyMux(mux: Raw): Raw {
  if (mux.enabled !== true) return {};
  return {
    maxInnerConns: Math.max(count(mux.concurrency) || 8, 0),
    xudpMaxInnerConns: Math.max(count(mux.xudpConcurrency), 0),
    xudpProxyUDP443: mux.xudpProxyUDP443,
  };
}

export function multiplexFromWire(multiplex: unknown, legacyMux: unknown): MultiplexForm {
  const wire = (multiplex ?? multiplexFromLegacyMux((legacyMux ?? {}) as Raw)) as Raw;
  const maxInnerConns = count(wire.maxInnerConns);
  const xudpMaxInnerConns = count(wire.xudpMaxInnerConns);
  const enabled = maxInnerConns > 0 || xudpMaxInnerConns > 0;
  const udp443 = wire.xudpProxyUDP443;
  return {
    enabled,
    maxInnerConns: enabled ? maxInnerConns : 8,
    xudpMaxInnerConns: enabled ? xudpMaxInnerConns : 16,
    xudpProxyUDP443: udp443 === 'allow' || udp443 === 'skip' ? udp443 : 'reject',
    maxReuseTimes: count(wire.maxReuseTimes) || undefined,
    xudpMaxReuseTimes: count(wire.xudpMaxReuseTimes) || undefined,
  };
}

// undefined when both pools are off, which is how the core reads an absent multiplex.
export function multiplexToWire(form: MultiplexForm): Raw | undefined {
  if (!form.enabled || !(form.maxInnerConns || form.xudpMaxInnerConns)) return undefined;
  const wire: Raw = { xudpProxyUDP443: form.xudpProxyUDP443 };
  for (const key of [
    'maxInnerConns',
    'xudpMaxInnerConns',
    'maxReuseTimes',
    'xudpMaxReuseTimes',
  ] as const) {
    if (form[key]) wire[key] = form[key];
  }
  return wire;
}
