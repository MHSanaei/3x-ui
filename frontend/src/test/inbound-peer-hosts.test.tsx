import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { BlobReader, TextWriter, ZipReader } from '@zip.js/zip.js';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import PagedInboundInfoModal from '@/pages/inbounds/info/PagedInboundInfoModal';
import { buildInboundPeerArchive } from '@/pages/inbounds/info/peerExport';
import type { HostRecord } from '@/schemas/api/host';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/hooks/useWebSocket', () => ({ useWebSocket: () => {} }));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

beforeAll(async () => {
  await import('@/components/feedback/TextModal');
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const INBOUND_ID = 7;
const serverKey = 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=';
const peerKey = 'AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=';
const fm = '{"udp":[{"type":"salamander"}]}';

const host = (groupId: string, address: string): HostRecord => ({
  groupId,
  inboundIds: [INBOUND_ID],
  hosts: [address],
  remark: groupId,
});
const HOSTS = [host('own', 'own.example.test:443'), host('other', 'other.example.test:8443')];

// "ruled" may use one host only, "closed" none, and "free" and "constructor" have no rule.
const EMAILS = ['ruled@e', 'closed@e', 'free@e', 'constructor'];
const PEER_ENDPOINTS = {
  'ruled@e': [{ dest: 'own.example.test', port: 443, remark: 'own', finalMask: fm }],
  'closed@e': [],
};
const WANT = [
  ['# Edge-own-1', 'own.example.test:443'],
  ['# Edge-own-3', 'own.example.test:443'],
  ['# Edge-other-3', 'other.example.test:8443'],
  ['# Edge-own-4', 'own.example.test:443'],
  ['# Edge-other-4', 'other.example.test:8443'],
];

function inboundOf(protocol: string) {
  return {
    id: INBOUND_ID,
    protocol,
    remark: 'Edge',
    tag: 'edge',
    port: 51820,
    enable: true,
    listen: '',
    settings: {
      secretKey: serverKey,
      server: { publicKey: serverKey },
      clients: EMAILS.map((email, index) => ({
        email,
        enable: true,
        publicKey: serverKey,
        privateKey: peerKey,
        allowedIPs: [`10.8.0.${index + 2}/32`],
      })),
    },
    streamSettings: {},
  };
}

const infoPage = (protocol: string) => ({
  inbound: inboundOf(protocol),
  totalPeers: EMAILS.length,
  peerOffset: 0,
  peerEndpoints: PEER_ENDPOINTS,
});

function peersIn(text: string) {
  const names = text.match(/^# .*$/gm) ?? [];
  const endpoints = [...text.matchAll(/^Endpoint = (.*)$/gm)].map((match) => match[1]);
  return names.map((name, index) => [name.trim(), endpoints[index]?.trim()]);
}

describe.each(['wireguard', 'amneziawg'])('the %s peers of the Inbounds page', (protocol) => {
  beforeEach(() => {
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response(JSON.stringify(infoPage(protocol)) + '\n', {
            headers: { 'Content-Type': 'application/x-ndjson' },
          }),
      ),
    );
    vi.mocked(HttpUtil.get).mockImplementation(async (url) => {
      if (url === `/panel/api/inbounds/${INBOUND_ID}/info`)
        return new Msg(true, '', infoPage(protocol));
      if (url === `/panel/api/inbounds/get/${INBOUND_ID}`)
        return new Msg(true, '', inboundOf(protocol));
      return new Msg(true, '', {});
    });
  });

  it('go only to the hosts of their client in the info dialog', async () => {
    renderWithProviders(
      <PagedInboundInfoModal
        inboundID={INBOUND_ID}
        open
        onClose={() => {}}
        hosts={HOSTS}
        projectInbound={(inbound) => inbound}
      />,
    );
    await screen.findAllByText(/Endpoint = own\.example\.test:443/);
    const shown = document.body.textContent ?? '';
    expect(shown.match(/Endpoint = own\.example\.test:443/g)).toHaveLength(3);
    expect(shown.match(/Endpoint = other\.example\.test:8443/g)).toHaveLength(2);
  });

  it('go only to the hosts of their client in the archive', async () => {
    const archive = await buildInboundPeerArchive(
      INBOUND_ID,
      { hosts: HOSTS },
      new AbortController().signal,
    );
    const zip = new ZipReader(new BlobReader(archive));
    const files = new Map<string, string>();
    for (const file of await zip.getEntries()) {
      if (!file.directory) files.set(file.filename, await file.getData(new TextWriter()));
    }
    await zip.close();
    const links = (files.get('links.txt') ?? '').split('\r\n');
    files.delete('links.txt');
    expect(peersIn([...files.values()].join('\n'))).toEqual(WANT);
    expect(links).toHaveLength(WANT.length);
    if (protocol === 'wireguard') expect(new URL(links[0]!).searchParams.get('fm')).toBe(fm);
  });

  it('go only to the hosts of their client in the export of the inbound', async () => {
    const queryClient = makeTestQueryClient();
    queryClient.setDefaultOptions({ queries: { retry: false, staleTime: Infinity } });
    queryClient.setQueryData(keys.inbounds.slim(), [inboundOf(protocol)]);
    queryClient.setQueryData(keys.settings.defaults(), {});
    queryClient.setQueryData(keys.hosts.list(), HOSTS);
    queryClient.setQueryData(keys.nodes.list(), []);
    queryClient.setQueryData(keys.clients.onlines(), []);
    queryClient.setQueryData(keys.clients.onlinesByGuid(), {});
    queryClient.setQueryData(keys.clients.activeInbounds(), {});
    queryClient.setQueryData(keys.clients.lastOnline(), {});
    const user = userEvent.setup();
    renderWithProviders(
      <MemoryRouter>
        <InboundsPage />
      </MemoryRouter>,
      { queryClient },
    );
    const row = await screen.findByRole('row', { name: /Edge/ });
    await user.click(within(row).getByRole('button', { name: /^more$/i }));
    await user.click(await screen.findByRole('menuitem', { name: 'Export All URLs' }));
    const dialog = within(await screen.findByRole('dialog', { name: 'Export inbound links' }));
    const text = () => dialog.getAllByRole<HTMLTextAreaElement>('textbox')[0]!.value;
    await waitFor(() => expect(peersIn(text())).toEqual(WANT));
  });
});
