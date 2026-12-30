import { canonicalizeStreamSecurity } from '@/schemas/protocols/security/values';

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
  if (stream.xhttpSettings == null && stream.splithttpSettings != null) {
    stream.xhttpSettings = stream.splithttpSettings;
  }
  delete stream.splithttpSettings;
  canonicalizeStreamSecurity(stream);
}
