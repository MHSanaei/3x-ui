/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { genWireguardPeerLinks } from '@/lib/xray/inbound-link';
import { type DbInboundLike, inboundFromDb } from '@/lib/xray/inbound-from-db';

interface ShareLinkGolden {
  inbound: DbInboundLike;
  email: string;
  address: string;
  links: unknown[];
}

// internal/sub/share_link_golden_test.go runs every fixture through the subscription
// generator; the panel still builds WireGuard peer links itself, so those must agree.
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

function panelLinks(fixture: ShareLinkGolden): string[] {
  const inbound = inboundFromDb(fixture.inbound);
  if (inbound.protocol !== 'wireguard') return [];
  const peer = (inbound.settings.clients ?? []).findIndex((c) => c.email === fixture.email);
  const host = { hostOverride: fixture.address, fallbackHostname: fixture.address };
  return genWireguardPeerLinks({ inbound, ...host })[peer] ?? [];
}

describe('WireGuard peer links agree with the subscription generator', () => {
  const entries = Object.entries(fixtures)
    .filter(([, fixture]) => fixture.inbound.protocol === 'wireguard')
    .sort(([a], [b]) => a.localeCompare(b));
  expect(
    entries.length,
    'expected a WireGuard fixture under golden/fixtures/share-link',
  ).toBeGreaterThan(0);

  for (const [path, fixture] of entries) {
    it(fixtureName(path), () => {
      expect(panelLinks(fixture).map(canonicalShareLink)).toEqual(fixture.links);
    });
  }
});
