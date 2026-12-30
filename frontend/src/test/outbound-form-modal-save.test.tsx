import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, screen } from '@testing-library/react';

import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { PROTOCOL_OPTIONS } from '@/pages/xray/outbounds/outbound-form-constants';
import { fieldLabels, renderWithProviders } from './test-utils';

type Raw = Record<string, unknown>;

const UUID = 'c9f0c2d0-0000-4000-8000-000000000000';
const vlessServer = { address: 's.example', port: 443, id: UUID, flow: '', encryption: 'none' };
const proxyServer = { address: 'p.example', port: 8443, user: 'u', pass: 'p' };

async function settle() {
  await act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });
}

async function openModal(outbound: Raw | null) {
  const onConfirm = vi.fn();
  renderWithProviders(
    <OutboundFormModal
      open
      outbound={outbound}
      existingTags={[]}
      onClose={() => {}}
      onConfirm={onConfirm}
    />,
  );
  await settle();
  return async (): Promise<Raw> => {
    await act(async () => {
      fireEvent.click(document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement);
    });
    await settle();
    expect(onConfirm).toHaveBeenCalledTimes(1);
    return JSON.parse(JSON.stringify(onConfirm.mock.calls[0][0])) as Raw;
  };
}

// The option list is virtual and renders only its top, so an option is reached with the keyboard.
async function switchProtocol(from: string, to: string) {
  const offered: string[] = PROTOCOL_OPTIONS.map(({ value }) => value).filter(
    (id) => id !== 'openvpn',
  );
  const steps = offered.indexOf(to) - offered.indexOf(from);
  const input = document.getElementById('protocol') as HTMLElement;
  fireEvent.mouseDown(input);
  for (let i = 0; i < Math.abs(steps); i++) {
    fireEvent.keyDown(
      input,
      steps > 0 ? { key: 'ArrowDown', keyCode: 40 } : { key: 'ArrowUp', keyCode: 38 },
    );
  }
  fireEvent.keyDown(input, { key: 'Enter', keyCode: 13 });
  await settle();
  expect(document.querySelector('#protocol')?.closest('.ant-select')?.textContent).toContain(to);
}

function setInput(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

afterEach(cleanup);

describe('OutboundFormModal: a stored stream', () => {
  // The transport block seeds RAW when none is stored, and used to replace the whole stream with it.
  it.each([
    ['vless', vlessServer],
    ['http', { ...proxyServer }],
  ])('%s keeps sockopt and masks when it names no transport', async (protocol, settings) => {
    const streamSettings = {
      sockopt: { mark: 255, dialerProxy: 'warp' },
      finalmask: { tcp: [{ type: 'proxy-protocol', settings: { version: 1 } }] },
    };
    const save = await openModal({ protocol, tag: 't', settings, streamSettings });
    expect((await save()).streamSettings).toMatchObject(streamSettings);
  });

  it('wireguard keeps sockopt and masks beside a transport it never dials', async () => {
    const kept = {
      sockopt: { mark: 255 },
      finalmask: { udp: [{ type: 'salamander', settings: { password: 'pw' } }] },
    };
    const save = await openModal({
      protocol: 'wireguard',
      tag: 't',
      settings: { address: ['10.0.0.2/32'], peers: [] },
      streamSettings: { network: 'raw', ...kept },
    });
    expect((await save()).streamSettings).toMatchObject(kept);
  });

  it.each(['http', 'socks'])('a plain %s outbound gains no stream', async (protocol) => {
    const outbound = { protocol, tag: 't', settings: proxyServer };
    const save = await openModal(outbound);
    expect(await save()).toEqual(outbound);
  });

  it('an HTTPS proxy without ALPN is saved without one', async () => {
    const outbound = {
      protocol: 'http',
      tag: 't',
      settings: proxyServer,
      streamSettings: {
        network: 'tcp',
        security: 'tls',
        tlsSettings: { serverName: 'p.example' },
      },
    };
    const save = await openModal(outbound);
    expect(fieldLabels()).toContain('SNI');
    expect(await save()).toEqual(outbound);
  });
});

describe('OutboundFormModal: TLS on an HTTP proxy', () => {
  // With an empty ALPN the client offers h2, and a proxy that picks it gets a CONNECT it may not serve.
  it('starts on http/1.1', async () => {
    const save = await openModal({ protocol: 'http', tag: 't', settings: proxyServer });
    fireEvent.click(screen.getByRole('radio', { name: 'TLS' }));
    await settle();
    expect((await save()).streamSettings).toMatchObject({
      network: 'tcp',
      security: 'tls',
      tlsSettings: { alpn: ['http/1.1'] },
    });
  });

  it('starts on http/1.1 when the TLS came with the previous protocol', async () => {
    const save = await openModal({
      protocol: 'vless',
      tag: 't',
      settings: vlessServer,
      streamSettings: { network: 'tcp', security: 'tls', tlsSettings: { alpn: [] } },
    });
    await switchProtocol('vless', 'http');
    setInput('Address', 'p.example');
    expect((await save()).streamSettings).toMatchObject({
      security: 'tls',
      tlsSettings: { alpn: ['http/1.1'] },
    });
  });

  // A gRPC server refuses a client that offers only http/1.1, so the seed must not outlive RAW.
  it('takes its own http/1.1 back when the transport changes, but no other ALPN', async () => {
    const pickGrpc = async () => {
      const input = screen.getByLabelText('Transmission');
      fireEvent.mouseDown(input);
      fireEvent.click(await screen.findByTitle('gRPC'));
      await settle();
    };
    const saveSeeded = await openModal({ protocol: 'http', tag: 't', settings: proxyServer });
    fireEvent.click(screen.getByRole('radio', { name: 'TLS' }));
    await settle();
    await pickGrpc();
    const seeded = (await saveSeeded()).streamSettings as Raw;
    expect(seeded).toMatchObject({ network: 'grpc', security: 'tls' });
    expect((seeded.tlsSettings as Raw).alpn ?? []).toEqual([]);
    cleanup();

    const saveStored = await openModal({
      protocol: 'http',
      tag: 't',
      settings: proxyServer,
      streamSettings: { network: 'tcp', security: 'tls', tlsSettings: { alpn: ['h2'] } },
    });
    await pickGrpc();
    expect((await saveStored()).streamSettings).toMatchObject({
      network: 'grpc',
      tlsSettings: { alpn: ['h2'] },
    });
  });
});

describe('OutboundFormModal: switching the protocol', () => {
  const masked = {
    network: 'tcp',
    tcpSettings: { header: { type: 'none' } },
    security: 'reality',
    realitySettings: { publicKey: 'k', serverName: 's.example', fingerprint: 'chrome' },
    sockopt: { mark: 255 },
    finalmask: { tcp: [{ type: 'proxy-protocol', settings: { version: 1 } }] },
  };
  const stored = {
    protocol: 'vless',
    tag: 't',
    settings: { ...vlessServer, level: 1, email: 'r@x' },
    streamSettings: masked,
  };

  it.each(['http', 'socks'])('saves the masks the %s form still shows', async (protocol) => {
    const save = await openModal(stored);
    await switchProtocol('vless', protocol);
    setInput('Address', 'p.example');
    expect(fieldLabels()).toContain('TCP Masks');
    expect((await save()).streamSettings).toEqual(masked);
  });

  it.each([
    ['freedom', { sockopt: masked.sockopt, finalmask: masked.finalmask }],
    ['dns', { sockopt: masked.sockopt }],
    ['blackhole', { sockopt: masked.sockopt }],
  ])('leaves the transport behind for %s', async (protocol, streamSettings) => {
    const save = await openModal(stored);
    await switchProtocol('vless', protocol);
    expect((await save()).streamSettings).toEqual(streamSettings);
  });

  it('leaves behind the settings only the previous protocol had', async () => {
    const save = await openModal(stored);
    await switchProtocol('vless', 'socks');
    setInput('Address', 'p.example');
    expect((await save()).settings).toEqual({ address: 'p.example', port: 1080 });
  });

  it('moves an XDRIVE stream to RAW, since only VLESS runs over it', async () => {
    const save = await openModal({
      ...stored,
      streamSettings: {
        network: 'xdrive',
        security: 'none',
        xdriveSettings: { service: 'local', remoteFolder: '/srv/drive' },
      },
    });
    await switchProtocol('vless', 'vmess');
    setInput('Address', 's.example');
    expect((await save()).streamSettings).toMatchObject({ network: 'tcp', security: 'none' });
  });
});

describe('OutboundFormModal: DNS', () => {
  it('starts a new outbound on port 53 but leaves a stored one without a port alone', async () => {
    const saveStored = await openModal({ protocol: 'dns', tag: 't', settings: {} });
    expect((await saveStored()).settings).toEqual({});
    cleanup();

    const saveNew = await openModal(null);
    await switchProtocol('vless', 'dns');
    setInput('Tag', 'dns-out');
    expect((await saveNew()).settings).toEqual({ rewritePort: 53 });
  });

  it('splits typed domains but not the quantifier of a regexp', async () => {
    const save = await openModal({
      protocol: 'dns',
      tag: 't',
      settings: { rules: [{ action: 'drop' }] },
    });
    const input = screen.getByLabelText('Domain Name');
    fireEvent.change(input, { target: { value: 'regexp:^a{1,3}$,b.example' } });
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 13 });
    await settle();
    expect((await save()).settings).toEqual({
      rules: [{ action: 'drop', domain: ['regexp:^a{1,3}$', 'b.example'] }],
    });
  });
});

describe('OutboundFormModal: multiplex', () => {
  it('offers only the UDP pool under a Vision flow', async () => {
    const save = await openModal({
      protocol: 'vless',
      tag: 't',
      settings: { ...vlessServer, flow: 'xtls-rprx-vision' },
      streamSettings: { network: 'tcp', security: 'tls', tlsSettings: {} },
    });
    fireEvent.click(screen.getByRole('switch', { name: 'Multiplex' }));
    await settle();
    expect(fieldLabels()).toEqual(
      expect.arrayContaining(['XUDP max inner connections', 'XUDP max reuse times']),
    );
    expect(fieldLabels()).not.toContain('Max inner connections');
    expect(fieldLabels()).not.toContain('Max reuse times');
    expect(((await save()).settings as Raw).multiplex).toEqual({
      xudpMaxInnerConns: 16,
      xudpProxyUDP443: 'reject',
    });
  });
});
