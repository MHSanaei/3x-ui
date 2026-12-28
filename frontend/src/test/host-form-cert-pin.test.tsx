import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import type { HostRecord } from '@/api/queries/useHostsQuery';
import { ThemeProvider } from '@/hooks/useTheme';
import type { InboundOption } from '@/schemas/client';
import HostFormModal from '@/pages/hosts/HostFormModal';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

const PINNED_HEX = '2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881';
const FETCHED_HEX = 'a'.repeat(64);
const FETCH_BUTTON = 'Fetch the hash by pinging the SNI (xray tls ping)';
const UNAVAILABLE_HINT = /Automatic fetch requires a single unambiguous TCP\/TLS target/;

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

function tlsInbound(overrides: Partial<InboundOption> = {}): InboundOption {
  return {
    id: 1,
    remark: 'in',
    tag: 'in',
    protocol: 'vless',
    network: 'tcp',
    security: 'tls',
    port: 2096,
    ...overrides,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe('Host form pinned certificate fetch', () => {
  beforeEach(() => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  // Valid single explicit and inherited TCP/TLS endpoints resolve address, port and SNI deterministically.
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
      'a single address as SNI when the host overrides it',
      {
        hosts: ['edge.example.com'],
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
    [
      'same security inheriting TLS from a known TCP/TLS inbound',
      { hosts: ['edge.example.com'], port: 0, snis: [], security: 'same' },
      { tlsServerName: 'real.example', network: 'ws', security: 'tls' },
      { server: 'edge.example.com:2096', sni: 'real.example' },
    ],
    [
      'an HTTP/2 MASQUE inbound',
      { hosts: ['edge.example.com'], port: 443, alpn: ['h2'], security: 'tls' },
      { protocol: 'masque', network: 'masque', security: 'tls', tlsServerName: 'masque.example' },
      { server: 'edge.example.com:443', sni: 'masque.example' },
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
        inboundOptions={[tlsInbound(inbound)]}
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

  // Ambiguous, CIDR, QUIC, REALITY, unknown-transport, and invalid-port hosts must never auto-probe.
  it.each([
    [
      'multiple addresses',
      { hosts: ['a.example.com', 'b.example.com'], port: 443 },
      [tlsInbound()],
    ],
    [
      'mixed CIDR and address',
      { hosts: ['10.0.0.0/8', 'edge.example.com'], port: 443 },
      [tlsInbound()],
    ],
    ['single CIDR', { hosts: ['10.0.0.0/8'], port: 443 }, [tlsInbound()]],
    [
      'multiple inbounds',
      { inboundIds: [1, 2], hosts: ['edge.example.com'], port: 443 },
      [tlsInbound({ id: 1 }), tlsInbound({ id: 2, tag: 'in2' })],
    ],
    [
      'no selected inbound',
      { inboundIds: [], hosts: ['edge.example.com'], port: 443 },
      [tlsInbound()],
    ],
    [
      'unknown inbound id',
      { inboundIds: [99], hosts: ['edge.example.com'], port: 443 },
      [tlsInbound()],
    ],
    [
      'multiple SNIs',
      { hosts: ['edge.example.com'], port: 443, snis: ['a.example', 'b.example'] },
      [tlsInbound()],
    ],
    [
      'hysteria QUIC inbound',
      { hosts: ['edge.example.com'], port: 443 },
      [tlsInbound({ protocol: 'hysteria', network: 'udp' })],
    ],
    [
      'masque QUIC inbound',
      { hosts: ['edge.example.com'], port: 443, alpn: ['h3'] },
      [tlsInbound({ protocol: 'masque', network: 'masque' })],
    ],
    [
      'masque inbound without h2 ALPN',
      { hosts: ['edge.example.com'], port: 443, alpn: [] },
      [tlsInbound({ protocol: 'masque', network: 'masque' })],
    ],
    [
      'masque inbound with h2 and h3 ALPN',
      { hosts: ['edge.example.com'], port: 443, alpn: ['h2', 'h3'] },
      [tlsInbound({ protocol: 'masque', network: 'masque' })],
    ],
    [
      'XHTTP inbound (ordinary TCP)',
      { hosts: ['edge.example.com'], port: 443, alpn: [] },
      [tlsInbound({ network: 'xhttp' })],
    ],
    [
      'XHTTP inbound (HTTP/3 ALPN)',
      { hosts: ['edge.example.com'], port: 443, alpn: ['h3'] },
      [tlsInbound({ network: 'xhttp' })],
    ],
    [
      'XDRIVE inbound',
      { hosts: ['edge.example.com'], port: 443 },
      [tlsInbound({ network: 'xdrive' })],
    ],
    [
      'REALITY inbound with same security',
      { hosts: ['edge.example.com'], port: 443, security: 'same' },
      [tlsInbound({ security: 'reality' })],
    ],
    [
      'non-TLS inbound with same security',
      { hosts: ['edge.example.com'], port: 443, security: 'same' },
      [tlsInbound({ security: 'none' })],
    ],
    [
      'unknown transport metadata',
      { hosts: ['edge.example.com'], port: 443 },
      [tlsInbound({ network: undefined })],
    ],
    [
      'unsupported mKCP transport',
      { hosts: ['edge.example.com'], port: 443 },
      [tlsInbound({ network: 'kcp' })],
    ],
    ['missing effective port', { hosts: ['edge.example.com'], port: 0 }, [tlsInbound({ port: 0 })]],
    [
      'out-of-range explicit port',
      { hosts: ['edge.example.com:70000'], port: 0 },
      [tlsInbound({ port: 443 })],
    ],
  ])('disables automatic fetch for %s without probing', async (_name, fields, inbounds) => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', [FETCHED_HEX]));
    const host = hostWith(fields);
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={inbounds}
        existingHosts={[host]}
        save={vi.fn().mockResolvedValue({ success: true })}
        onOpenChange={() => {}}
      />,
    );

    fireEvent.click(await screen.findByRole('tab', { name: /Security/ }));
    const button = screen.getByRole('button', { name: FETCH_BUTTON }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    expect(screen.getByText(UNAVAILABLE_HINT)).toBeTruthy();

    fireEvent.click(button);
    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      expect.anything(),
      expect.anything(),
    );
  });

  it.each([
    ['XHTTP', 'xhttp'],
    ['XDRIVE', 'xdrive'],
  ])('keeps manual pin entry and saving functional on %s inbounds', async (_name, network) => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', [FETCHED_HEX]));
    const save = vi.fn().mockResolvedValue({ success: true });
    const host = hostWith({
      hosts: ['edge.example.com'],
      port: 443,
      pinnedPeerCertSha256: [],
    });
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={[tlsInbound({ network })]}
        existingHosts={[host]}
        save={save}
        onOpenChange={() => {}}
      />,
    );

    fireEvent.click(await screen.findByRole('tab', { name: /Security/ }));
    const button = screen.getByRole('button', { name: FETCH_BUTTON }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    fireEvent.click(button);

    const pinsInput = screen.getByLabelText('Pinned cert SHA-256');
    fireEvent.change(pinsInput, { target: { value: PINNED_HEX } });
    fireEvent.keyDown(pinsInput, { key: 'Enter', code: 'Enter', keyCode: 13 });

    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));

    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      expect.anything(),
      expect.anything(),
    );
    expect(save.mock.calls[0][0].pinnedPeerCertSha256).toEqual([PINNED_HEX]);
  });

  it('aborts without substituting browser hostname when default-settings retrieval fails', async () => {
    const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/setting/defaultSettings') {
        return new Msg(false, 'defaults unavailable');
      }
      return new Msg(true, '', [FETCHED_HEX]);
    });
    const save = vi.fn().mockResolvedValue({ success: true });
    const host = hostWith({ hosts: [], port: 443, snis: ['dash.example.com'] });
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={[tlsInbound()]}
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

    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      expect.anything(),
      expect.anything(),
    );
    expect(save.mock.calls[0][0].pinnedPeerCertSha256).toEqual([PINNED_HEX]);
  });

  it('aborts without browser-hostname fallback when default settings have no public host, keeps manual edit/save working, and refreshes after invalidation', async () => {
    let defaultsPayload: Record<string, unknown> = {};
    const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/setting/defaultSettings') {
        return new Msg(true, '', defaultsPayload);
      }
      return new Msg(true, '', [FETCHED_HEX]);
    });
    const save = vi.fn().mockResolvedValue({ success: true });
    const host = hostWith({
      hosts: [],
      port: 443,
      snis: ['dash.example.com'],
      pinnedPeerCertSha256: [PINNED_HEX],
    });
    const queryClient = makeTestQueryClient();
    render(
      <QueryClientProvider client={queryClient}>
        <ThemeProvider>
          <HostFormModal
            open
            mode="edit"
            host={host}
            inboundOptions={[tlsInbound()]}
            existingHosts={[host]}
            save={save}
            onOpenChange={() => {}}
          />
        </ThemeProvider>
      </QueryClientProvider>,
    );

    fireEvent.click(await screen.findByRole('tab', { name: /Security/ }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });

    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      expect.anything(),
      expect.anything(),
    );
    expect(await screen.findByText(UNAVAILABLE_HINT)).toBeTruthy();

    // Manual pin entry and saving remain functional while inherited defaults are empty.
    const manualPin = 'c'.repeat(64);
    const pinsInput = screen.getByLabelText('Pinned cert SHA-256');
    fireEvent.change(pinsInput, { target: { value: manualPin } });
    fireEvent.keyDown(pinsInput, { key: 'Enter', code: 'Enter', keyCode: 13 });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].pinnedPeerCertSha256).toEqual([PINNED_HEX, manualPin]);

    // After settings invalidation populates a public host, automatic fetch refreshes and probes it.
    defaultsPayload = { subDomain: 'updated.example.com' };
    await queryClient.invalidateQueries({ queryKey: keys.settings.defaults() });
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });

    expect(post).toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      { server: 'updated.example.com:443', sni: 'dash.example.com', allowPrivate: false },
      { silent: true },
    );
  });

  it('commits a pending inline address edit before resolving and aborts when invalid', async () => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', [FETCHED_HEX]));
    const host = hostWith({ hosts: ['old.example.com'], port: 443, snis: ['dash.example.com'] });
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={[tlsInbound()]}
        existingHosts={[host]}
        save={vi.fn().mockResolvedValue({ success: true })}
        onOpenChange={() => {}}
      />,
    );

    const editBtn = await screen.findByRole('button', { name: /Edit old\.example\.com/i });
    fireEvent.click(editBtn);
    const editor = document.querySelector('.host-address-tag-editor') as HTMLInputElement;
    fireEvent.change(editor, { target: { value: 'invalid address with spaces' } });

    fireEvent.click(screen.getByRole('tab', { name: /Security/ }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      expect.anything(),
      expect.anything(),
    );

    fireEvent.click(screen.getByRole('tab', { name: /Basic/ }));
    const editor2 = document.querySelector('.host-address-tag-editor') as HTMLInputElement;
    fireEvent.change(editor2, { target: { value: 'new.example.com:8443' } });

    fireEvent.click(screen.getByRole('tab', { name: /Security/ }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    expect(post).toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      { server: 'new.example.com:8443', sni: 'dash.example.com', allowPrivate: false },
      { silent: true },
    );
  });

  it('discards inherited-default resolution and cert responses when editor closes or reopens', async () => {
    const defaultsGate = deferred<Msg>();
    const post = vi.spyOn(HttpUtil, 'post').mockImplementation((url) => {
      if (url === '/panel/api/setting/defaultSettings') return defaultsGate.promise;
      return Promise.resolve(new Msg(true, '', [FETCHED_HEX]));
    });
    const host = hostWith({ hosts: [], port: 443, snis: ['dash.example.com'] });
    const save = vi.fn().mockResolvedValue({ success: true });
    const queryClient = makeTestQueryClient();
    const renderModal = (open: boolean) => (
      <QueryClientProvider client={queryClient}>
        <ThemeProvider>
          <HostFormModal
            open={open}
            mode="edit"
            host={host}
            inboundOptions={[tlsInbound()]}
            existingHosts={[host]}
            save={save}
            onOpenChange={() => {}}
          />
        </ThemeProvider>
      </QueryClientProvider>
    );
    const { rerender } = render(renderModal(true));

    fireEvent.click(await screen.findByRole('tab', { name: /Security/ }));
    fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));

    // Close and reopen while defaultSettings is still in flight.
    rerender(renderModal(false));
    rerender(renderModal(true));
    await act(async () => {
      defaultsGate.resolve(new Msg(true, '', { subDomain: 'sub.example.com' }));
      await Promise.resolve();
    });

    expect(post).not.toHaveBeenCalledWith(
      '/panel/api/server/getRemoteCertHash',
      expect.anything(),
      expect.anything(),
    );
  });

  it('does not retry an obsolete private confirmation after Host target changes', async () => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValueOnce(new Msg(false, 'blocked', { privateTarget: true }))
      .mockResolvedValueOnce(new Msg(true, '', [FETCHED_HEX]));
    const host = hostWith({ hosts: ['192.168.1.20'], port: 443, snis: ['dash.example.com'] });
    renderWithProviders(
      <HostFormModal
        open
        mode="edit"
        host={host}
        inboundOptions={[tlsInbound()]}
        existingHosts={[host]}
        save={vi.fn().mockResolvedValue({ success: true })}
        onOpenChange={() => {}}
      />,
    );

    fireEvent.click(await screen.findByRole('tab', { name: /Security/ }));
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    const title = await screen.findByText('Target on a local network', {
      selector: '.ant-modal-confirm-title',
    });
    const confirm = title.closest('.ant-modal-confirm') as HTMLElement;

    // Change effective port while confirmation dialog is open, making it obsolete.
    fireEvent.click(screen.getByRole('tab', { name: /Basic/ }));
    const portInput = screen.getByLabelText('Port') as HTMLInputElement;
    fireEvent.change(portInput, { target: { value: '8443' } });

    await act(async () => {
      fireEvent.click(within(confirm).getByRole('button', { name: 'Confirm' }));
    });
    expect(post).toHaveBeenCalledTimes(1);
  });
});
