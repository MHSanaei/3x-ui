/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { genAllLinks, genWireguardPeerLinks, getInboundClients } from '@/lib/xray/inbound-link';
import { type DbInboundLike, inboundFromDb } from '@/lib/xray/inbound-from-db';
import { Base64 } from '@/utils';

interface ShareLinkGolden {
  inbound: DbInboundLike;
  email: string;
  address: string;
  links: unknown[];
}

// internal/sub/share_link_golden_test.go runs the same fixtures through the subscription
// generator, so the two cannot drift apart unnoticed.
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
  if (link.startsWith('vmess://')) {
    const obj = JSON.parse(Base64.decode(link.slice('vmess://'.length))) as Record<string, unknown>;
    delete obj.ps;
    for (const [key, value] of Object.entries(obj)) {
      if (typeof value === 'string') obj[key] = parseParam(key, value);
    }
    return { scheme: 'vmess', json: obj };
  }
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
  const host = { hostOverride: fixture.address, fallbackHostname: fixture.address };
  if (inbound.protocol === 'wireguard') {
    const peer = (inbound.settings.clients ?? []).findIndex((c) => c.email === fixture.email);
    return genWireguardPeerLinks({ inbound, ...host })[peer] ?? [];
  }
  const client = getInboundClients(inbound)?.find((c) => c.email === fixture.email);
  if (!client) return [];
  return genAllLinks({ inbound, client, ...host })
    .map((entry) => entry.link)
    .filter((link) => link !== '');
}

describe('share links agree with the subscription generator', () => {
  const entries = Object.entries(fixtures).sort(([a], [b]) => a.localeCompare(b));
  expect(
    entries.length,
    'expected at least one fixture under golden/fixtures/share-link',
  ).toBeGreaterThan(0);

  for (const [path, fixture] of entries) {
    it(fixtureName(path), () => {
      expect(panelLinks(fixture).map(canonicalShareLink)).toEqual(fixture.links);
    });
  }
});
