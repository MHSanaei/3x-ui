/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { TlsStreamSettingsSchema } from '@/schemas/protocols/security/tls';
import {
  createTlsSettingsWithDefaultCert,
  createHysteriaTlsSettingsWithDefaultCert,
} from '@/lib/xray/inbound-tls-defaults';

// uTLS None ('') must survive a schema parse; the old default flipped it to
// chrome on every save.
describe('TlsClientSettingsSchema fingerprint default', () => {
  it('parses an omitted fingerprint as None, not chrome', () => {
    const parsed = TlsStreamSettingsSchema.parse({});
    expect(parsed.settings.fingerprint).toBe('');
  });

  it('keeps an explicit empty-string fingerprint through parse', () => {
    const parsed = TlsStreamSettingsSchema.parse({
      settings: {
        fingerprint: '',
        echConfigList: '',
        pinnedPeerCertSha256: [],
        verifyPeerCertByName: '',
      },
    });
    expect(parsed.settings.fingerprint).toBe('');
  });

  it('initializes generic TLS inbounds with chrome fingerprint default', () => {
    const tls = createTlsSettingsWithDefaultCert();
    expect((tls.settings as Record<string, unknown>)?.fingerprint).toBe('chrome');
  });

  it('initializes hysteria TLS inbounds with empty fingerprint default', () => {
    const tls = createHysteriaTlsSettingsWithDefaultCert();
    expect((tls.settings as Record<string, unknown>)?.fingerprint).toBe('');
  });
});
