import { canonicalizeStreamSecurity } from '@/schemas/protocols/security/values';

import { canonicalizeHttpHeader } from './http-header';

const NETWORK_ALIASES: Record<string, string> = {
  raw: 'tcp',
  splithttp: 'xhttp',
  mkcp: 'kcp',
  websocket: 'ws',
};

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
  canonicalizeStreamSecurity(stream);
}
