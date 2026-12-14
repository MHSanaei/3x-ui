import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';

import { ThemeProvider } from '@/hooks/useTheme';
import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient } from './test-utils';

// SHA-256 of "x" in the encodings an operator may paste.
const PIN_HEX = '2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881';
const PIN_OPENSSL = PIN_HEX.toUpperCase().match(/../g)!.join(':');
const PIN_BASE64 = 'LXEWQrcmsEQBYnyp+6wy9chTD7GQPMTbAiWHF5IaSIE=';
const FETCHED_HEX = 'a'.repeat(64);
const FETCHED_HEX_2 = 'b'.repeat(64);
const FETCH_BUTTON = 'Fetch the hash by pinging the SNI (xray tls ping)';

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function tlsOutbound(tlsSettings: Record<string, unknown>, address = '203.0.113.10') {
  return {
    protocol: 'vless',
    tag: 'pinned-out',
    settings: {
      vnext: [
        {
          address,
          port: 8443,
          users: [{ id: 'c9f0c2d0-0000-4000-8000-000000000000', encryption: 'none' }],
        },
      ],
    },
    streamSettings: { network: 'tcp', security: 'tls', tlsSettings },
  };
}

async function flush() {
  await act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });
}

async function openModal(outbound: Record<string, unknown>) {
  const onConfirm = vi.fn();
  const queryClient = makeTestQueryClient();
  const tree = (open: boolean) => (
    <QueryClientProvider client={queryClient}>
      <ThemeProvider>
        <OutboundFormModal
          open={open}
          outbound={outbound}
          existingTags={[]}
          onClose={() => {}}
          onConfirm={onConfirm}
        />
      </ThemeProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(tree(false));
  rerender(tree(true));
  await flush();
  return onConfirm;
}

async function save() {
  const ok = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
  await act(async () => {
    fireEvent.click(ok);
  });
  await flush();
}

describe('Outbound TLS pinned certificate format', () => {
  // xray-core hex-decodes each comma-separated pcs entry and refuses the whole config on
  // anything else, so a base64 pin accepted here fails the Xray settings save instead.
  it.each([
    ['base64', PIN_BASE64],
    ['31-byte hex', PIN_HEX.slice(0, 62)],
  ])('refuses a %s pin that xray-core cannot decode', async (_name, pin) => {
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'example.com', pinnedPeerCertSha256: pin }),
    );

    await save();

    expect(onConfirm).not.toHaveBeenCalled();
    expect(screen.getByText(/64-character hex SHA-256/)).toBeTruthy();
  });

  it('saves hex pins in the OpenSSL colon form and as a list', async () => {
    const pins = `${PIN_OPENSSL}, ${PIN_HEX},`;
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'example.com', pinnedPeerCertSha256: pins }),
    );

    await save();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const payload = onConfirm.mock.calls[0][0] as {
      streamSettings: { tlsSettings: { pinnedPeerCertSha256?: string } };
    };
    expect(payload.streamSettings.tlsSettings.pinnedPeerCertSha256).toBe(pins);
  });
});

function savedPin(onConfirm: ReturnType<typeof vi.fn>): string | undefined {
  const payload = onConfirm.mock.calls[0][0] as {
    streamSettings: { tlsSettings: { pinnedPeerCertSha256?: string } };
  };
  return payload.streamSettings.tlsSettings.pinnedPeerCertSha256;
}

describe('Outbound TLS pinned certificate fetch', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  // xray-core dials the outbound address and sends serverName as SNI (the address when
  // blank), so the pin must come from that handshake, not from the SNI's own DNS target.
  it.each([
    ['an IPv4 address with a separate SNI', '203.0.113.10', 'fake.example', '203.0.113.10:8443'],
    ['an IPv6 address without an SNI', '2001:db8::1', '', '[2001:db8::1]:8443'],
  ])('pins the certificate %s serves', async (_name, address, serverName, server) => {
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', [FETCHED_HEX]));
    const onConfirm = await openModal(
      tlsOutbound({ serverName, pinnedPeerCertSha256: PIN_HEX }, address),
    );

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    await save();

    const body = serverName
      ? { server, sni: serverName, allowPrivate: false }
      : { server, allowPrivate: false };
    expect(post).toHaveBeenCalledWith('/panel/api/server/getRemoteCertHash', body, {
      silent: true,
    });
    expect(savedPin(onConfirm)).toBe(`${PIN_HEX},${FETCHED_HEX}`);
  });

  it('asks before pinning an endpoint on a private address', async () => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValueOnce(new Msg(false, 'blocked', { privateTarget: true }))
      .mockResolvedValueOnce(new Msg(true, '', [FETCHED_HEX]));
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'fake.example', pinnedPeerCertSha256: '' }, '192.168.1.20'),
    );

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    const title = await screen.findByText('Target on a local network', {
      selector: '.ant-modal-confirm-title',
    });
    const confirm = title.closest('.ant-modal-confirm') as HTMLElement;
    await act(async () => {
      fireEvent.click(within(confirm).getByRole('button', { name: 'Confirm' }));
    });
    await flush();
    await save();

    expect(post).toHaveBeenLastCalledWith(
      '/panel/api/server/getRemoteCertHash',
      { server: '192.168.1.20:8443', sni: 'fake.example', allowPrivate: true },
      { silent: true },
    );
    expect(savedPin(onConfirm)).toBe(FETCHED_HEX);
  });

  // The fetch handshakes over TCP. xray-core dials hysteria over QUIC, and masque too unless
  // its ALPN offers h2 without h3 (transport/internet/masque/dialer.go usesHTTP2).
  it.each([
    ['hysteria', 'hysteria', ['h3'], false],
    ['masque over HTTP/3', 'masque', [], false],
    ['masque over HTTP/2', 'masque', ['h2'], true],
  ])('offers the fetch on %s only when xray dials TCP', async (_name, protocol, alpn, offered) => {
    await openModal({
      protocol,
      tag: 'quic-out',
      settings: {
        address: '203.0.113.10',
        port: 443,
        ...(protocol === 'hysteria' ? { version: 2 } : {}),
      },
      streamSettings: {
        network: protocol,
        security: 'tls',
        tlsSettings: { serverName: 'quic.example', alpn },
        ...(protocol === 'hysteria'
          ? { hysteriaSettings: { version: 2, auth: 'a' } }
          : { masqueSettings: { user: 'u', pass: 'p' } }),
      },
    });

    expect(screen.getByPlaceholderText('hex hash(es), comma-separated')).toBeTruthy();
    expect(screen.queryByRole('button', { name: FETCH_BUTTON }) !== null).toBe(offered);
  });

  it('discards an obsolete response when target SNI changes in flight', async () => {
    const first = deferred<Msg>();
    vi.spyOn(HttpUtil, 'post').mockReturnValueOnce(first.promise);
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'old.example', pinnedPeerCertSha256: PIN_HEX }),
    );

    fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    const sniInput = screen.getByLabelText('SNI') as HTMLInputElement;
    fireEvent.change(sniInput, { target: { value: 'new.example' } });

    await act(async () => {
      first.resolve(new Msg(true, '', [FETCHED_HEX]));
      await Promise.resolve();
    });
    await flush();
    await save();

    expect(savedPin(onConfirm)).toBe(PIN_HEX);
  });

  it('discards an obsolete response across close, reopen, and reset to another outbound', async () => {
    const first = deferred<Msg>();
    vi.spyOn(HttpUtil, 'post').mockReturnValueOnce(first.promise);
    const onConfirm = vi.fn();
    const queryClient = makeTestQueryClient();
    const renderTree = (open: boolean, outbound: Record<string, unknown>) => (
      <QueryClientProvider client={queryClient}>
        <ThemeProvider>
          <OutboundFormModal
            open={open}
            outbound={outbound}
            existingTags={[]}
            onClose={() => {}}
            onConfirm={onConfirm}
          />
        </ThemeProvider>
      </QueryClientProvider>
    );
    const initial = tlsOutbound({ serverName: 'same.example', pinnedPeerCertSha256: '' });
    const { rerender } = render(renderTree(false, initial));
    rerender(renderTree(true, initial));
    await flush();

    fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    // Close and reopen the same outbound (resetting the editor session).
    rerender(renderTree(false, initial));
    await flush();
    rerender(renderTree(true, initial));
    await flush();

    await act(async () => {
      first.resolve(new Msg(true, '', [FETCHED_HEX]));
      await Promise.resolve();
    });
    await flush();
    await save();

    expect(savedPin(onConfirm) ?? '').toBe('');
  });

  it('prevents a superseded response from modifying the current draft or loading state', async () => {
    const first = deferred<Msg>();
    const second = deferred<Msg>();
    vi.spyOn(HttpUtil, 'post')
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise);
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'first.example', pinnedPeerCertSha256: '' }),
    );

    const button = screen.getByRole('button', { name: FETCH_BUTTON });
    fireEvent.click(button);
    fireEvent.change(screen.getByLabelText('SNI'), { target: { value: 'second.example' } });
    fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));

    // Older request finishes while newer request is still active.
    await act(async () => {
      first.resolve(new Msg(true, '', [FETCHED_HEX]));
      await Promise.resolve();
    });
    await flush();
    expect(
      screen.getByRole('button', { name: FETCH_BUTTON }).className.includes('ant-btn-loading'),
    ).toBe(true);

    // Newer request completes and applies only its own pin.
    await act(async () => {
      second.resolve(new Msg(true, '', [FETCHED_HEX_2]));
      await Promise.resolve();
    });
    await flush();
    expect(
      screen.getByRole('button', { name: FETCH_BUTTON }).className.includes('ant-btn-loading'),
    ).toBe(false);
    await save();

    expect(savedPin(onConfirm)).toBe(FETCHED_HEX_2);
  });

  it('does not initiate a retry for an obsolete private confirmation', async () => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValueOnce(new Msg(false, 'blocked', { privateTarget: true }))
      .mockResolvedValueOnce(new Msg(true, '', [FETCHED_HEX]));
    const onConfirm = await openModal(
      tlsOutbound({ serverName: 'fake.example', pinnedPeerCertSha256: '' }, '192.168.1.20'),
    );

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: FETCH_BUTTON }));
    });
    const title = await screen.findByText('Target on a local network', {
      selector: '.ant-modal-confirm-title',
    });
    const confirm = title.closest('.ant-modal-confirm') as HTMLElement;

    // Change SNI before clicking Confirm; the confirmation is now obsolete.
    fireEvent.change(screen.getByLabelText('SNI'), { target: { value: 'changed.example' } });
    await act(async () => {
      fireEvent.click(within(confirm).getByRole('button', { name: 'Confirm' }));
    });
    await flush();
    await save();

    expect(post).toHaveBeenCalledTimes(1);
    expect(savedPin(onConfirm) ?? '').toBe('');
  });
});
