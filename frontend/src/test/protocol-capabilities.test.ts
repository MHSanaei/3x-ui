/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import {
  canEnableTls,
  canEnableReality,
  canEnableTlsFlow,
  canEnableStream,
  canEnableVisionSeed,
  isSS2022,
  supportsTcpTlsCertProbe,
} from '@/lib/xray/protocol-capabilities';

// Pure-function tests for the capability predicates. Each fixture × stream
// case is locked via snapshot — these were captured at the close of the
// legacy class migration and verified byte-equal to the legacy Inbound
// class instance methods. Drift past this baseline is a regression.

const fixtures = import.meta.glob<unknown>('./golden/fixtures/inbound/*.json', {
  eager: true,
  import: 'default',
});

interface FixtureShape {
  protocol: string;
  settings: Record<string, unknown>;
}

const STREAM_CASES: { network: string; security: string }[] = [
  { network: 'tcp', security: 'none' },
  { network: 'tcp', security: 'tls' },
  { network: 'tcp', security: 'reality' },
  { network: 'ws', security: 'none' },
  { network: 'ws', security: 'tls' },
  { network: 'grpc', security: 'none' },
  { network: 'grpc', security: 'tls' },
  { network: 'grpc', security: 'reality' },
  { network: 'kcp', security: 'none' },
  { network: 'httpupgrade', security: 'none' },
  { network: 'httpupgrade', security: 'tls' },
  { network: 'xhttp', security: 'none' },
  { network: 'xhttp', security: 'tls' },
  { network: 'xhttp', security: 'reality' },
];

function fixtureName(path: string): string {
  return (path.split('/').pop() ?? path).replace(/\.json$/, '');
}

describe('protocol capability predicates', () => {
  const entries = Object.entries(fixtures).sort(([a], [b]) => a.localeCompare(b));
  for (const [path, raw] of entries) {
    const name = fixtureName(path);
    const fix = raw as FixtureShape;

    for (const stream of STREAM_CASES) {
      it(`${name} :: ${stream.network}/${stream.security}`, () => {
        const values = {
          protocol: fix.protocol,
          streamSettings: { network: stream.network, security: stream.security },
          settings: fix.settings,
        };
        const result = {
          canEnableTls: canEnableTls(values),
          canEnableReality: canEnableReality(values),
          canEnableTlsFlow: canEnableTlsFlow(values),
          canEnableStream: canEnableStream(values),
          canEnableVisionSeed: canEnableVisionSeed(values),
          isSS2022: isSS2022(values),
        };
        expect(result).toMatchSnapshot();
      });
    }
  }
});

describe('Shadowsocks REALITY capability', () => {
  const reality = (network: string | undefined, ssNetwork: string | undefined) =>
    canEnableReality({
      protocol: 'shadowsocks',
      settings: { network: ssNetwork },
      streamSettings: { network, security: 'none' },
    });

  it('requires both the RAW transport and a TCP-only Shadowsocks listener', () => {
    expect(reality('tcp', 'tcp')).toBe(true);
    expect(reality('tcp', 'tcp,udp')).toBe(false);
    expect(reality('tcp', 'udp')).toBe(false);
    expect(reality('tcp', undefined)).toBe(false);
    expect(reality('ws', 'tcp')).toBe(false);
    expect(reality('grpc', 'tcp')).toBe(false);
  });

  it('does not change plain or TLS Shadowsocks', () => {
    expect(canEnableTls({ protocol: 'shadowsocks', streamSettings: { network: 'tcp' } })).toBe(
      true,
    );
    expect(canEnableReality({ protocol: 'shadowsocks', settings: { network: 'tcp,udp' } })).toBe(
      false,
    );
  });
});

describe('supportsTcpTlsCertProbe', () => {
  it('allows single-endpoint TCP/TLS transports and HTTP/2-only MASQUE', () => {
    for (const network of ['tcp', 'ws', 'http', 'grpc', 'httpupgrade']) {
      expect(supportsTcpTlsCertProbe('vless', network)).toBe(true);
    }
    expect(supportsTcpTlsCertProbe('vmess', 'tcp')).toBe(true);
    expect(supportsTcpTlsCertProbe('trojan', 'grpc')).toBe(true);
    expect(supportsTcpTlsCertProbe('shadowsocks', 'ws')).toBe(true);
    expect(supportsTcpTlsCertProbe('masque', 'masque', ['h2'])).toBe(true);
    expect(supportsTcpTlsCertProbe('masque', 'masque', ['h2', 'http/1.1'])).toBe(true);
  });

  it('excludes XHTTP, XDRIVE, QUIC, and unknown transport metadata', () => {
    expect(supportsTcpTlsCertProbe('vless', 'xhttp')).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', 'xhttp', ['h2'])).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', 'xhttp', ['h3'])).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', 'xdrive')).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', 'xdrive', ['h2'])).toBe(false);
    expect(supportsTcpTlsCertProbe('hysteria', 'hysteria', ['h3'])).toBe(false);
    expect(supportsTcpTlsCertProbe('hysteria', 'udp', ['h2'])).toBe(false);
    expect(supportsTcpTlsCertProbe('masque', 'masque', [])).toBe(false);
    expect(supportsTcpTlsCertProbe('masque', 'masque', ['h3'])).toBe(false);
    expect(supportsTcpTlsCertProbe('masque', 'masque', ['h2', 'h3'])).toBe(false);
    expect(supportsTcpTlsCertProbe('masque', 'tcp', ['h2'])).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', 'kcp')).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', undefined)).toBe(false);
    expect(supportsTcpTlsCertProbe(undefined, 'tcp')).toBe(false);
    expect(supportsTcpTlsCertProbe('vless', 'unknown')).toBe(false);
  });
});

describe('canEnableTlsFlow RAW/TCP parity', () => {
  const vless = (network: string | undefined, security: string | undefined, encryption = 'none') =>
    canEnableTlsFlow({
      protocol: 'vless',
      settings: { encryption, decryption: 'none' },
      streamSettings: { network, security },
    });
  const enc = 'mlkem768x25519plus.native.0rtt.key';

  it.each([
    ['VLESS TCP + TLS', vless('tcp', 'tls'), true],
    ['VLESS TCP + REALITY', vless('tcp', 'reality'), true],
    ['VLESS RAW + TLS', vless('raw', 'tls'), true],
    ['VLESS RAW + REALITY', vless('raw', 'reality'), true],
    ['VLESS RAW without security or encryption', vless('raw', 'none'), false],
    ['VLESS uppercase RAW + TLS', vless('RAW', 'tls'), true],
    ['VLESS uppercase TCP + TLS', vless('TCP', 'tls'), true],
    ['VLESS XHTTP + VLESS encryption', vless('xhttp', 'none', enc), true],
    ['VLESS XDRIVE + VLESS encryption', vless('xdrive', 'none', enc), false],
    ['VLESS WS + TLS without encryption', vless('ws', 'tls'), false],
    [
      'non-VLESS protocol',
      canEnableTlsFlow({
        protocol: 'trojan',
        streamSettings: { network: 'raw', security: 'tls' },
      }),
      false,
    ],
  ])('%s', (_name, actual, expected) => {
    expect(actual).toBe(expected);
  });
});
