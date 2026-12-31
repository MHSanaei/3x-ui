import { canonicalizeStreamSecurity } from '@/schemas/protocols/security/values';

import { canonicalizeHttpHeader } from './http-header';

const NETWORK_ALIASES: Record<string, string> = {
  raw: 'tcp',
  splithttp: 'xhttp',
  mkcp: 'kcp',
  websocket: 'ws',
};

// The core knows the default page as "404" too, takes any letter case and reads a timeout of 0 as unset.
function canonicalHysteriaValues(settings: unknown): unknown {
  if (!settings || typeof settings !== 'object') return settings;
  const out: Record<string, unknown> = { ...settings };
  if (out.udpIdleTimeout === 0) delete out.udpIdleTimeout;
  const masquerade = out.masquerade as { type?: unknown } | null | undefined;
  if (typeof masquerade?.type === 'string') {
    const type = masquerade.type.toLowerCase();
    out.masquerade = { ...masquerade, type: type === '404' ? '' : type };
  }
  return out;
}

/** Rewrites, in place, the other names xray-core reads for a transport to the panel's own. */
export function canonicalizeStreamNames(stream: Record<string, unknown>): void {
  if (typeof stream.method === 'string' && stream.method !== '') stream.network = stream.method;
  delete stream.method;
  if (typeof stream.network === 'string') {
    const network = stream.network.toLowerCase();
    stream.network = NETWORK_ALIASES[network] ?? network;
  }
  // The core lets rawSettings replace tcpSettings, and xhttpSettings replace splithttpSettings.
  if (stream.rawSettings != null) stream.tcpSettings = stream.rawSettings;
  delete stream.rawSettings;
  // Without a name the core runs RAW, and these are the settings it reads for it.
  if (stream.network == null && stream.tcpSettings != null) stream.network = 'tcp';
  const raw = stream.tcpSettings;
  if (raw && typeof raw === 'object' && 'header' in raw) {
    stream.tcpSettings = { ...raw, header: canonicalizeHttpHeader(raw.header) };
  }
  if (stream.xhttpSettings == null && stream.splithttpSettings != null) {
    stream.xhttpSettings = stream.splithttpSettings;
  }
  delete stream.splithttpSettings;
  stream.hysteriaSettings = canonicalHysteriaValues(stream.hysteriaSettings);
  if (stream.hysteriaSettings === undefined) delete stream.hysteriaSettings;
  canonicalizeStreamSecurity(stream);
}
