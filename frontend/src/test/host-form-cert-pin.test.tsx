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

  // A client dials the host's first address at the address's own port, else the host port,
  // else the inbound's, and sends the SNI the subscription gives it (none when kept blank).
  it.each([
    [
      'an address with its own port and the host SNI',
      { hosts: ['cdn.example.com:8443'], port: 8443, snis: ['dash.example.com'] },
      { server: 'cdn.example.com:8443', sni: 'dash.example.com' },
    ],
    [
      "a bare address on the inbound's port",
      { hosts: ['203.0.113.7'], port: 0, snis: [] },
      { server: '203.0.113.7:2096' },
    ],
    [
      'the address as SNI when the host overrides it',
      {
        hosts: ['10.0.0.0/8', 'edge.example.com'],
        port: 443,
        snis: ['dash.example.com'],
        overrideSniFromAddress: true,
      },
      { server: 'edge.example.com:443', sni: 'edge.example.com' },
    ],
    [
      'an address whose SNI is kept blank',
      { hosts: ['203.0.113.7:8443'], port: 8443, snis: ['dash.example.com'], keepSniBlank: true },
      { server: '203.0.113.7:8443' },
    ],
  ])('pins the certificate of %s', async (_name, fields, request) => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', [FETCHED_HEX]));
    const save = vi.fn().mockResolvedValue({ success: true });
    const host = hostWith(fields);
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={[{ id: 1, remark: 'in', tag: 'in', protocol: 'vless', port: 2096 }]}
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
