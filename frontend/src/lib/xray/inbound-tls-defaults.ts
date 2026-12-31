import { isProxyInbound } from '@/lib/xray/protocol-capabilities';
import { TlsStreamSettingsSchema } from '@/schemas/protocols/security/tls';

function defaultCertificate(): Record<string, unknown> {
  return {
    useFile: true,
    certificateFile: '',
    keyFile: '',
    certificate: [],
    key: [],
    ocspStapling: 0,
    oneTimeLoading: false,
    usage: 'encipherment',
    buildChain: false,
  };
}

// WebSocket and the core's HTTP proxy speak HTTP/1.1 only: offering them h2 makes the server
// negotiate it (see issue #6782).
export function defaultTlsAlpn(network = '', protocol = ''): string[] {
  return network === 'ws' || isProxyInbound(protocol) ? ['http/1.1'] : ['h2', 'http/1.1'];
}

export function createTlsSettingsWithDefaultCert(
  network?: string,
  protocol = '',
): Record<string, unknown> {
  const tls = TlsStreamSettingsSchema.parse({}) as Record<string, unknown>;
  tls.certificates = [defaultCertificate()];
  const settings =
    tls.settings && typeof tls.settings === 'object' && !Array.isArray(tls.settings)
      ? { ...(tls.settings as Record<string, unknown>) }
      : {};
  settings.fingerprint = 'chrome';
  tls.settings = settings;
  tls.alpn = defaultTlsAlpn(network, protocol);
  return tls;
}

// MASQUE serves HTTP/3 over QUIC by default, so it takes Hysteria's QUIC-ready TLS.
export function createMasqueTlsSettingsWithDefaultCert(): Record<string, unknown> {
  return createHysteriaTlsSettingsWithDefaultCert();
}

export function createHysteriaTlsSettingsWithDefaultCert(): Record<string, unknown> {
  const tls = createTlsSettingsWithDefaultCert();
  tls.alpn = ['h3'];

  const settings =
    tls.settings && typeof tls.settings === 'object' && !Array.isArray(tls.settings)
      ? { ...(tls.settings as Record<string, unknown>) }
      : {};
  settings.fingerprint = '';
  tls.settings = settings;

  return tls;
}
