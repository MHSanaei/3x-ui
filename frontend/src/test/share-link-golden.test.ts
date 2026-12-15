/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { genAmneziaWGPeerLinks, genWireguardPeerLinks } from '@/lib/xray/inbound-link';
import { type DbInboundLike, inboundFromDb } from '@/lib/xray/inbound-from-db';

interface ShareLinkGolden {
  inbound: DbInboundLike;
  email: string;
  address: string;
  links: unknown[];
}

// internal/sub/share_link_golden_test.go runs every fixture through the subscription
// generator; the panel still builds WireGuard and AmneziaWG peer links itself, so those
// must agree.
const fixtures = import.meta.glob<ShareLinkGolden>('./golden/fixtures/share-link/*.json', {
  eager: true,
  import: 'default',
});

// Compared decoded because key order is not part of the link.
const JSON_PARAMS = new Set(['extra', 'fm']);

function fixtureName(path: string): string {
  const file = path.split('/').pop() ?? path;
  return file.replace(/\.json$/, '');
}

function parseParam(key: string, value: string): unknown {
  return JSON_PARAMS.has(key) ? JSON.parse(value) : value;
}

// The remark is left out: the subscription renders it from a template, the panel from
// the inbound remark. Mirrors canonicalShareLink in the Go test.
function canonicalShareLink(link: string): Record<string, unknown> {
  if (link.startsWith('vpn://')) return canonicalAmneziaWGLink(link.slice('vpn://'.length));
  const url = new URL(link);
  const params: Record<string, unknown> = {};
  for (const key of new Set(url.searchParams.keys())) {
    const values = url.searchParams.getAll(key);
    params[key] = values.length > 1 ? values : parseParam(key, values[0]);
  }
  const userinfo = url.password
    ? `${decodeURIComponent(url.username)}:${decodeURIComponent(url.password)}`
    : decodeURIComponent(url.username);
  return {
    scheme: url.protocol.replace(/:$/, ''),
    userinfo,
    host: url.hostname.replace(/^\[(.*)\]$/, '$1'),
    port: Number(url.port),
    params,
  };
}

// AmneziaWG carries the client .conf; blank lines and the "# remark" comment are dropped.
function canonicalAmneziaWGLink(body: string): Record<string, unknown> {
  const binary = atob(body.replace(/-/g, '+').replace(/_/g, '/'));
  const conf = new TextDecoder()
    .decode(Uint8Array.from(binary, (c) => c.charCodeAt(0)))
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '' && !line.startsWith('#'));
  return { scheme: 'vpn', conf };
}

const TUNNEL_PROTOCOLS = ['wireguard', 'amneziawg'];

function panelLinks(fixture: ShareLinkGolden): string[] {
  const inbound = inboundFromDb(fixture.inbound);
  const host = { hostOverride: fixture.address, fallbackHostname: fixture.address };
  const peerOf = (clients: { email: string }[] = []) =>
    clients.findIndex((c) => c.email === fixture.email);
  switch (inbound.protocol) {
    case 'wireguard':
      return genWireguardPeerLinks({ inbound, ...host })[peerOf(inbound.settings.clients)] ?? [];
    case 'amneziawg':
      return genAmneziaWGPeerLinks({ inbound, ...host })[peerOf(inbound.settings.clients)] ?? [];
    default:
      return [];
  }
}

describe('WireGuard and AmneziaWG peer links agree with the subscription generator', () => {
  const entries = Object.entries(fixtures)
    .filter(([, fixture]) => TUNNEL_PROTOCOLS.includes(fixture.inbound.protocol))
    .sort(([a], [b]) => a.localeCompare(b));
  for (const protocol of TUNNEL_PROTOCOLS) {
    expect(
      entries.some(([, fixture]) => fixture.inbound.protocol === protocol),
      `expected a ${protocol} fixture under golden/fixtures/share-link`,
    ).toBe(true);
  }

  for (const [path, fixture] of entries) {
    it(fixtureName(path), () => {
      expect(panelLinks(fixture).map(canonicalShareLink)).toEqual(fixture.links);
    });
  }
});
