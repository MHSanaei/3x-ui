import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { HostRecord } from '@/api/queries/useHostsQuery';
import HostFormModal from '@/pages/hosts/HostFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const PINNED_HEX = '2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881';
const FETCHED_HEX = 'a'.repeat(64);
const FETCH_BUTTON = 'Fetch the hash by pinging the SNI (xray tls ping)';

function hostWith(fields: Partial<HostRecord>): HostRecord {
  return {
    groupId: 'g1',
    remark: 'DE TLS',
    inboundIds: [1],
    security: 'tls',
    pinnedPeerCertSha256: [PINNED_HEX],
    ...fields,
  } as HostRecord;
}

describe('Host form pinned certificate fetch', () => {
  beforeEach(() => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  // A client dials the host's first address (the inbound's share address when blank) at the
  // address's own port, else the host port, else the inbound's. Its SNI is the host's, else the
  // inbound serverName the link starts from (internal/sub/host_sub.go, applyShareTLSParams).
  it.each([
    [
      'an address with its own port and the host SNI',
      { hosts: ['cdn.example.com:8443'], port: 8443, snis: ['dash.example.com'] },
      { tlsServerName: 'real.example' },
      { server: 'cdn.example.com:8443', sni: 'dash.example.com' },
    ],
    [
      "a bare address on the inbound's port and serverName",
      { hosts: ['203.0.113.7'], port: 0, snis: [] },
      { tlsServerName: 'real.example' },
      { server: '203.0.113.7:2096', sni: 'real.example' },
    ],
    [
      'the address as SNI when the host overrides it',
      {
        hosts: ['10.0.0.0/8', 'edge.example.com'],
        port: 443,
        snis: ['dash.example.com'],
        overrideSniFromAddress: true,
      },
      { tlsServerName: 'real.example' },
      { server: 'edge.example.com:443', sni: 'edge.example.com' },
    ],
    [
      "an address that keeps the inbound's SNI",
      { hosts: ['203.0.113.7:8443'], port: 8443, snis: ['dash.example.com'], keepSniBlank: true },
      { tlsServerName: 'real.example' },
      { server: '203.0.113.7:8443', sni: 'real.example' },
    ],
    [
      'an address with no SNI anywhere',
      { hosts: ['203.0.113.7:8443'], port: 8443, snis: ['dash.example.com'], keepSniBlank: true },
      {},
      { server: '203.0.113.7:8443' },
    ],
    [
      "a blank address on the inbound's custom share address",
      { hosts: [], port: 0, snis: [] },
      {
        tlsServerName: 'real.example',
        shareAddrStrategy: 'custom',
        shareAddr: 'share.example.com',
      },
      { server: 'share.example.com:2096', sni: 'real.example' },
    ],
    [
      "a blank address on the panel's public host, overriding the SNI",
      { hosts: [], port: 443, snis: [], overrideSniFromAddress: true },
      { tlsServerName: 'real.example' },
      { server: 'sub.example.com:443', sni: 'sub.example.com' },
    ],
  ])('pins the certificate of %s', async (_name, fields, inbound, request) => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockImplementation(async (url) =>
        url === '/panel/api/setting/defaultSettings'
          ? new Msg(true, '', { subDomain: 'sub.example.com', webDomain: 'panel.example.com' })
          : new Msg(true, '', [FETCHED_HEX]),
      );
    const save = vi.fn().mockResolvedValue({ success: true });
    const host = hostWith(fields);
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={[
          { id: 1, remark: 'in', tag: 'in', protocol: 'vless', port: 2096, ...inbound },
        ]}
        existingHosts={[host]}
        save={save}
        onOpenChange={() => {}}
      />,
    );

    fireEvent.click(await screen.findByRole('tab', { name: /Security/ }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));

    expect(post).toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      { ...request, allowPrivate: false },
      { silent: true },
    );
    expect(save.mock.calls[0][0].pinnedPeerCertSha256).toEqual([PINNED_HEX, FETCHED_HEX]);
  });
});
