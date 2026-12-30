import type { TFunction } from 'i18next';

import { flatServerSettings } from '@/lib/xray/flat-server';
import { isOutboundProtocol, OutboundProtocols as Protocols } from '@/schemas/primitives';
import { isUdpOutbound } from '@/hooks/useXraySetting';
import { isOutboundDisabled, type OutboundName } from '@/lib/xray/outbound-availability';
import type {
  OutboundTestMode,
  OutboundTestState,
  OutboundTrafficRow,
} from '@/hooks/useXraySetting';

import { isBalancerLoopbackTag } from '../balancers/balancer-loopback';
import type { OutboundRow } from './outbounds-tab-types';

/**
 * Translate a table row's positional index into that outbound's index in the
 * full, unfiltered outbounds array. The table hides balancer-loopback outbounds
 * but keeps each visible row's original index in `key`, so any handler that
 * mutates the outbounds array (or probes an outbound by index) must map the
 * positional index back through `key` or it operates on the wrong outbound once
 * a hidden loopback precedes it.
 */
export function originalOutboundIndex(rows: OutboundRow[], positionalIndex: number): number {
  const row = rows[positionalIndex];
  return row ? row.key : positionalIndex;
}

export function outboundAddresses(o: OutboundRow): string[] {
  const settings = o.settings as Record<string, unknown> | undefined;
  switch (true) {
    case isOutboundProtocol(o, Protocols.VMess):
    case isOutboundProtocol(o, Protocols.VLESS):
    case isOutboundProtocol(o, Protocols.HTTP):
    case isOutboundProtocol(o, Protocols.Socks):
    case isOutboundProtocol(o, Protocols.Shadowsocks):
    case isOutboundProtocol(o, Protocols.Trojan):
    case isOutboundProtocol(o, Protocols.Hysteria):
    case isOutboundProtocol(o, Protocols.Masque): {
      const { address, port } = flatServerSettings(settings ?? {});
      return address || port ? [`${address || ''}:${port || ''}`] : [];
    }
    case isOutboundProtocol(o, Protocols.DNS): {
      const addr = (settings?.rewriteAddress as string) || (settings?.address as string) || '';
      const port =
        (settings?.rewritePort as string | number) || (settings?.port as string | number) || '';
      return addr || port ? [`${addr}:${port}`] : [];
    }
    case isOutboundProtocol(o, Protocols.Wireguard):
    case isOutboundProtocol(o, Protocols.AmneziaWG):
      return ((settings?.peers as Array<{ endpoint?: string }>) || [])
        .map((p) => p.endpoint || '')
        .filter(Boolean);
    default:
      return [];
  }
}

type RawOutbound = Record<string, unknown>;

/** The outbounds of a pasted list or config, or null when it is neither. */
export function outboundsToImport(parsed: unknown): RawOutbound[] | null {
  const holder = parsed as { outbounds?: unknown } | null;
  const entries = Array.isArray(parsed) ? parsed : holder?.outbounds;
  if (!Array.isArray(entries)) return null;
  if (entries.some((o) => !o || typeof o !== 'object' || Array.isArray(o))) return null;
  // The panel makes a balancer's loopback itself, so one from an exported list would be a second.
  return (entries as RawOutbound[]).filter((o) => !isBalancerLoopbackTag(String(o.tag ?? '')));
}

/** A tag that two enabled outbounds share, which keeps the core from starting. */
export function sharedOutboundTag(outbounds: readonly unknown[]): string {
  const tags = outbounds
    .filter((o) => !isOutboundDisabled(o))
    .map((o) => String((o as RawOutbound | null)?.tag ?? ''));
  return tags.find((tag, index) => tag !== '' && tags.indexOf(tag) !== index) ?? '';
}

export function isUntestable(o: OutboundRow): boolean {
  if (!o || o.lostVia !== undefined) return true;
  if (
    isOutboundProtocol(o, Protocols.Blackhole) ||
    isOutboundProtocol(o, Protocols.Loopback) ||
    o.tag === 'blocked'
  )
    return true;
  // freedom ("direct") and dns aren't proxies — a TCP dial has no endpoint and
  // an HTTP probe would only measure the host's own direct reachability, so
  // they're untestable in every mode.
  if (isOutboundProtocol(o, Protocols.Freedom) || isOutboundProtocol(o, Protocols.DNS)) return true;
  return false;
}

export function showSecurity(security?: string): boolean {
  return security === 'tls' || security === 'reality';
}

const TRANSPORT_TAG_PROTOCOLS = [
  Protocols.VMess,
  Protocols.VLESS,
  Protocols.Trojan,
  Protocols.Shadowsocks,
];

export function showTransport(o: OutboundRow): boolean {
  return TRANSPORT_TAG_PROTOCOLS.some((id) => isOutboundProtocol(o, id));
}

export function effectiveTestMode(o: unknown, mode: OutboundTestMode): OutboundTestMode {
  return mode === 'tcp' && isUdpOutbound(o) ? 'http' : mode;
}

export function defaultChangeLine({ tag, protocol }: OutboundName, t: TFunction): string {
  return tag
    ? t('pages.xray.outbound.disableDefault', { tag })
    : t('pages.xray.outbound.disableDefaultUntagged', { protocol });
}

export function testModeLabel(mode: string, t: TFunction): string {
  return mode === 'real' ? t('pages.xray.outbound.modeRealDelay') : mode.toUpperCase();
}

export function trafficFor(
  outboundsTraffic: OutboundTrafficRow[],
  o: OutboundRow,
): { up: number; down: number } {
  const tr = outboundsTraffic.find((x) => x.tag === o.tag);
  return { up: tr?.up || 0, down: tr?.down || 0 };
}

export function countryFlag(country?: string): string {
  const code = (country || '').trim().toUpperCase();
  if (!/^[A-Z]{2}$/.test(code)) return '';
  return String.fromCodePoint(...[...code].map((ch) => 0x1f1e6 + ch.charCodeAt(0) - 65));
}

export function countryName(country?: string, locale?: string): string {
  const code = (country || '').trim().toUpperCase();
  if (!/^[A-Z]{2}$/.test(code)) return '';
  try {
    return (
      new Intl.DisplayNames(locale ? [locale] : undefined, { type: 'region' }).of(code) || code
    );
  } catch {
    return code;
  }
}

export function isTesting(states: Record<string, OutboundTestState>, testKey: string): boolean {
  return !!states?.[testKey]?.testing;
}

export function testResult(states: Record<string, OutboundTestState>, testKey: string) {
  return states?.[testKey]?.result || null;
}
