import { describe, it, expect, onTestFinished, vi } from 'vitest';
import { screen, act, render, cleanup, fireEvent, waitFor, within } from '@testing-library/react';

import InboundFormModal from '@/pages/inbounds/form/InboundFormModal';
import { DBInbound } from '@/models/dbinbound';
import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { HttpUtil, Wireguard } from '@/utils';
import {
  AWG_CLIENT_VERSIONS,
  type AwgClientVersion,
  awgClientVersion,
  generateAwgObfuscation,
} from '@/lib/xray/amneziawg-obfuscation';
import { genAmneziaWGConfig } from '@/lib/xray/inbound-link';
import type { AmneziawgInboundSettings } from '@/schemas/protocols/inbound/amneziawg';

import {
  renderWithProviders,
  fieldLabels,
  listSelectOptions,
  chooseSelectOption,
} from './test-utils';

const { messageError } = vi.hoisted(() => ({ messageError: vi.fn() }));

vi.mock('antd', async (importOriginal) => {
  const actual = await importOriginal<typeof import('antd')>();
  return {
    ...actual,
    message: {
      ...actual.message,
      useMessage: () => [{ error: messageError, success: vi.fn() }, null],
    },
  };
});

function renderModal() {
  return renderWithProviders(
    <InboundFormModal
      open
      mode="add"
      dbInbound={null}
      dbInbounds={[]}
      availableNodes={[]}
      onClose={() => {}}
      onSaved={() => {}}
    />,
  );
}

const settle = () => act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)));

function chooseProtocol(optionText: string) {
  chooseSelectOption('protocol', optionText);
}

function primaryButton(): HTMLElement {
  const button = document.querySelector('.ant-modal-footer .ant-btn-primary');
  if (!button) throw new Error('Primary modal button not found');
  return button as HTMLElement;
}

function cloneLikeVlessInbound(target: string) {
  return new DBInbound({
    id: 42,
    port: 41234,
    listen: '',
    protocol: 'vless',
    remark: 'source clone',
    enable: false,
    settings: {
      clients: [],
      decryption: 'none',
      encryption: 'none',
      fallbacks: [],
    },
    streamSettings: {
      network: 'tcp',
      security: 'reality',
      tcpSettings: { header: { type: 'none' } },
      realitySettings: {
        target,
        serverNames: ['example.com'],
        privateKey: 'test-private-key',
        shortIds: ['abcd'],
        settings: {
          publicKey: 'test-public-key',
          fingerprint: 'chrome',
          spiderX: '/',
        },
      },
    },
    sniffing: { enabled: false },
    nodeId: null,
    shareAddrStrategy: 'listen',
    shareAddr: '',
  });
}

async function renderCloneLikeEdit(dbInbound: DBInbound) {
  renderWithProviders(
    <InboundFormModal
      open
      mode="edit"
      dbInbound={dbInbound}
      dbInbounds={[dbInbound]}
      availableNodes={[]}
      onClose={() => {}}
      onSaved={() => {}}
    />,
  );
  await act(async () => {});
}

describe('InboundFormModal', () => {
  it.each([
    { where: 'here, managed by another panel', nodeId: null, shown: 1 },
    { where: 'on a node of this panel', nodeId: 3, shown: 0 },
  ])('names the time zone of a reset schedule that runs $where', async ({ nodeId, shown }) => {
    const row = cloneLikeVlessInbound('203.0.113.9:8443');
    row.trafficReset = 'daily';
    row.trafficResetZone = 'Asia/Tehran';
    row.nodeId = nodeId;
    await renderCloneLikeEdit(row);
    expect(screen.queryAllByText(/time zone Asia\/Tehran of the panel/)).toHaveLength(shown);
  });

  // The core reads a PROXY header from TCP connections alone.
  it.each([
    ['wireguard', {}, 1],
    ['hysteria', { network: 'hysteria', security: 'tls', tlsSettings: { alpn: ['h3'] } }, 1],
    ['masque', { network: 'masque', security: 'tls', tlsSettings: { alpn: ['h3'] } }, 1],
    ['masque', { network: 'masque', security: 'tls', tlsSettings: { alpn: ['h3', 'h2'] } }, 0],
    ['vless', { network: 'xhttp', security: 'tls', tlsSettings: { alpn: ['h3'] } }, 1],
    ['vless', { network: 'xhttp', security: 'tls', tlsSettings: { alpn: ['h2', 'h3'] } }, 0],
    ['vless', { network: 'kcp', security: 'none' }, 1],
    ['vless', { network: 'tcp', security: 'none' }, 0],
  ])('warns that PROXY protocol does nothing on %s with %o', async (protocol, stream, shown) => {
    await renderCloneLikeEdit(
      new DBInbound({
        id: 1,
        port: 23456,
        protocol,
        enable: true,
        settings: {},
        streamSettings: JSON.stringify({ ...stream, sockopt: { acceptProxyProtocol: true } }),
        sniffing: { enabled: false },
        shareAddrStrategy: 'listen',
      }),
    );
    expect(screen.queryAllByText(/PROXY protocol is not supported/)).toHaveLength(shown);
  });

  it('field structure differs per protocol (not a vacuous snapshot loop)', async () => {
    renderModal();
    const protocols = listSelectOptions('protocol');
    expect(protocols.length).toBeGreaterThan(3);

    const labelsByProto: Record<string, string[]> = {};
    for (const proto of protocols) {
      chooseSelectOption('protocol', proto);
      // Flush antd Form.useWatch('protocol') before reading — without it every iteration
      // sees the same pre-update DOM and the loop asserts nothing (the original bug here).
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
      labelsByProto[proto] = fieldLabels();
    }

    // The loop must actually exercise protocol-specific rendering: distinct protocols
    // must yield distinct field sets (a vacuous loop makes them all identical).
    const distinctShapes = new Set(Object.values(labelsByProto).map((l) => l.join('|')));
    expect(distinctShapes.size).toBeGreaterThan(1);

    // Spot-check a protocol-distinguishing field that must appear after the switch.
    expect(labelsByProto.shadowsocks).toContain('Encryption method');
    expect(labelsByProto.vless).not.toContain('Encryption method');
  }, 30000); // iterates every protocol, re-rendering a heavy modal each time — slow on CI runners

  it('preserves custom share address strategy when editing a local inbound', async () => {
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={
          new DBInbound({
            id: 1,
            port: 12345,
            listen: '',
            protocol: 'shadowsocks',
            remark: 'edge',
            enable: true,
            settings: {
              method: '2022-blake3-aes-128-gcm',
              password: 'server-password',
              network: 'tcp,udp',
              clients: [],
            },
            streamSettings: { network: 'tcp', security: 'none', tcpSettings: {} },
            sniffing: { enabled: false },
            nodeId: null,
            shareAddrStrategy: 'custom',
            shareAddr: 'edge.example.test',
          })
        }
        dbInbounds={[]}
        availableNodes={[]}
        onClose={() => {}}
        onSaved={() => {}}
      />,
    );

    const shareAddrInput = await screen.findByDisplayValue('edge.example.test');
    expect((shareAddrInput as HTMLInputElement).value).toBe('edge.example.test');
  });

  it('uses Hosts instead of showing the custom share address fields for MTProto', async () => {
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={
          new DBInbound({
            id: 2,
            port: 4060,
            listen: '',
            protocol: 'mtproto',
            remark: 'proxy',
            enable: true,
            settings: { clients: [] },
            streamSettings: {},
            sniffing: { enabled: false },
            nodeId: null,
            shareAddrStrategy: 'custom',
            shareAddr: 'proxy.example.test',
          })
        }
        dbInbounds={[]}
        availableNodes={[]}
        onClose={() => {}}
        onSaved={() => {}}
      />,
    );

    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(fieldLabels()).not.toContain('Share address strategy');
    expect(screen.queryByDisplayValue('proxy.example.test')).toBeNull();
  });

  it('keeps the persisted node share strategy through the nodes-loading race (#5375)', async () => {
    const node = { id: 1, name: 'arm2', enable: true, status: 'online' } as never;
    const buildInbound = () =>
      new DBInbound({
        id: 1,
        port: 23456,
        listen: '',
        protocol: 'vless',
        remark: 'noded',
        enable: true,
        settings: { clients: [] },
        streamSettings: { network: 'tcp', security: 'none', tcpSettings: {} },
        sniffing: { enabled: false },
        nodeId: 1,
        shareAddrStrategy: 'node',
      });
    const flush = async () => {
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
    };
    const selectedStrategy = () =>
      within(screen.getByRole('combobox', { name: 'Share address strategy' })).getByRole('option', {
        selected: true,
      }).textContent;
    const modal = (nodes: never[], fetched: boolean) => (
      <AntdRootConfig>
        <ThemeProvider>
          <InboundFormModal
            open
            mode="edit"
            dbInbound={buildInbound()}
            dbInbounds={[]}
            availableNodes={nodes}
            availableNodesFetched={fetched}
            onClose={() => {}}
            onSaved={() => {}}
          />
        </ThemeProvider>
      </AntdRootConfig>
    );

    // Baseline: nodes already loaded, so the node option is offered and selected.
    render(modal([node], true));
    await flush();
    expect(selectedStrategy()).toBe('Node address');
    cleanup();

    // Race: the modal mounts before /nodes/list resolves (empty placeholder),
    // then nodes arrive. The persisted 'node' strategy must survive the gap and
    // stay selected once the option reappears — not silently revert to listen.
    const { rerender } = render(modal([], false));
    await flush();
    rerender(modal([node], true));
    await flush();
    expect(selectedStrategy()).toBe('Node address');
    cleanup();

    // A node that is only switched off still hosts its inbound.
    render(modal([{ id: 1, name: 'arm2', enable: false, status: 'offline' } as never], true));
    await flush();
    expect(selectedStrategy()).toBe('Node address');
    expect(screen.getByText('arm2 (offline)')).toBeTruthy();
  });

  it('surfaces a Reality validation error and switches to its tab', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    messageError.mockClear();
    await renderCloneLikeEdit(cloneLikeVlessInbound('example.com'));

    fireEvent.click(primaryButton());

    await waitFor(() => {
      const securityTab = screen.getByRole('tab', { name: 'Security' });
      expect(securityTab.getAttribute('aria-selected')).toBe('true');
    });
    expect(messageError).toHaveBeenCalledWith(
      expect.stringContaining('REALITY target must include a port'),
    );
    expect(post).not.toHaveBeenCalled();
  });

  it('blocks adding TLS without a certificate and directs the user to Security', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    messageError.mockClear();
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
    onTestFinished(() => consoleError.mockRestore());
    renderModal();

    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    fireEvent.click(screen.getByRole('radio', { name: 'TLS' }));
    fireEvent.click(screen.getByRole('tab', { name: 'Basics' }));
    fireEvent.click(primaryButton());

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: 'Security' }).getAttribute('aria-selected')).toBe(
        'true',
      );
      expect(messageError).toHaveBeenCalledWith(
        expect.stringContaining('TLS certificate 1: Import a TLS certificate'),
      );
    });
    expect(consoleError).toHaveBeenCalledWith('[InboundFormModal] schema validation failed:', [
      'TLS certificate 1: Import a TLS certificate or enter its file path before saving',
      'TLS certificate 1: Import the TLS private key or enter its file path before saving',
    ]);
    expect(post).not.toHaveBeenCalled();
  });

  it('submits a valid clone-like Reality inbound', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    await renderCloneLikeEdit(cloneLikeVlessInbound('example.com:443'));

    fireEvent.click(primaryButton());

    await waitFor(() => {
      expect(post).toHaveBeenCalledWith(
        '/panel/api/inbounds/update/42',
        expect.objectContaining({ enable: false, port: 41234, protocol: 'vless' }),
      );
    });
  });

  // The core reads an XDRIVE inbound's TLS/REALITY as the storage API's client TLS, so
  // switching a REALITY inbound to XDRIVE must store security none with its secrets.
  it('switches a REALITY inbound to an XDRIVE stream with security none', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    await renderCloneLikeEdit(cloneLikeVlessInbound('example.com:443'));

    fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
    const transport = screen.getByRole('combobox', { name: 'Transmission' });
    const option = within(transport).getByRole('option', { name: 'XDRIVE' }) as HTMLOptionElement;
    fireEvent.change(transport, { target: { value: option.value } });
    for (const [label, value] of [
      ['Remote folder', 'xray-tunnel'],
      ['Client ID', 'id.apps.googleusercontent.com'],
      ['Client secret', 'client-secret'],
      ['Refresh token', 'refresh-token'],
    ]) {
      fireEvent.change(await screen.findByLabelText(label), { target: { value } });
    }
    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    const stream = JSON.parse(payload.streamSettings) as Record<string, unknown>;
    expect(stream).toMatchObject({
      network: 'xdrive',
      security: 'none',
      xdriveSettings: {
        service: 'google-drive',
        remoteFolder: 'xray-tunnel',
        secrets: ['id.apps.googleusercontent.com', 'client-secret', 'refresh-token'],
      },
    });
    expect(stream.realitySettings).toBeUndefined();
  });

  // The security radio offers no way back from a security the new transport cannot carry, and
  // the core refuses REALITY outside RAW, XHTTP and gRPC.
  it.each([
    ['REALITY', 'mKCP', 'kcp'],
    ['REALITY', 'WebSocket', 'ws'],
    ['TLS', 'mKCP', 'kcp'],
  ])('drops %s when the inbound switches to %s', async (security, label, network) => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const inbound = cloneLikeVlessInbound('example.com:443');
    if (security === 'TLS') {
      const certificates = [{ certificateFile: '/c.pem', keyFile: '/k.pem' }];
      inbound.streamSettings = {
        network: 'tcp',
        security: 'tls',
        tcpSettings: { header: { type: 'none' } },
        tlsSettings: { serverName: 'example.com', certificates },
      };
    }
    await renderCloneLikeEdit(inbound);

    fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
    const transport = screen.getByRole('combobox', { name: 'Transmission' });
    const option = within(transport).getByRole('option', { name: label }) as HTMLOptionElement;
    fireEvent.change(transport, { target: { value: option.value } });
    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    const stream = JSON.parse(payload.streamSettings) as Record<string, unknown>;
    expect(stream).toMatchObject({ network, security: 'none' });
    expect(stream).not.toHaveProperty('tlsSettings');
    expect(stream).not.toHaveProperty('realitySettings');
  });

  // WebSocket pins http/1.1. Left behind on gRPC, that list makes the server refuse h2 to clients
  // that insist on it, while a list the operator chose must survive the switch.
  it.each([
    { stored: 'tcp', alpn: ['h2', 'http/1.1'], via: ['WebSocket'], want: ['http/1.1'] },
    {
      stored: 'tcp',
      alpn: ['h2', 'http/1.1'],
      via: ['WebSocket', 'gRPC'],
      want: ['h2', 'http/1.1'],
    },
    { stored: 'ws', alpn: ['http/1.1'], via: ['XHTTP'], want: ['h2', 'http/1.1'] },
    { stored: 'tcp', alpn: ['h3', 'h2'], via: ['XHTTP'], want: ['h3', 'h2'] },
  ])('takes ALPN $alpn on $stored through $via to $want', async ({ stored, alpn, via, want }) => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const inbound = cloneLikeVlessInbound('example.com:443');
    const certificates = [{ certificateFile: '/c.pem', keyFile: '/k.pem' }];
    inbound.streamSettings = {
      network: stored,
      security: 'tls',
      [`${stored}Settings`]: {},
      tlsSettings: { serverName: 'example.com', certificates, alpn },
    };
    await renderCloneLikeEdit(inbound);

    fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
    for (const label of via) {
      const transport = screen.getByRole('combobox', { name: 'Transmission' });
      const option = within(transport).getByRole('option', { name: label }) as HTMLOptionElement;
      fireEvent.change(transport, { target: { value: option.value } });
      await act(async () => {});
    }
    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    expect(JSON.parse(payload.streamSettings).tlsSettings.alpn).toEqual(want);
  });

  // xray-core runs MASQUE only on its own transport behind TLS, and leases tunnel
  // addresses from settings.address; picking the protocol must seed all three.
  it('adds a MASQUE inbound on its own transport with TLS and an address pool', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    renderModal();

    chooseProtocol('masque');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    expect(screen.queryByRole('radio', { name: 'None' })).toBeNull();
    fireEvent.change(await screen.findByLabelText('Public Key'), {
      target: { value: '/etc/ssl/certs/m.crt' },
    });
    fireEvent.change(screen.getByLabelText('Private Key'), {
      target: { value: '/etc/ssl/private/m.key' },
    });
    fireEvent.click(primaryButton());

    const isAdd = ([url]: unknown[]) => url === '/panel/api/inbounds/add';
    await waitFor(() => expect(post.mock.calls.some(isAdd)).toBe(true));
    const payload = post.mock.calls.find(isAdd)![1] as {
      protocol: string;
      settings: string;
      streamSettings: string;
    };
    expect(payload.protocol).toBe('masque');
    expect(JSON.parse(payload.settings)).toMatchObject({ address: ['10.14.0.1/24', 'fd14::1/64'] });
    expect(JSON.parse(payload.streamSettings)).toMatchObject({
      network: 'masque',
      security: 'tls',
      masqueSettings: { path: '/.well-known/masque/ip/*/*/' },
      tlsSettings: { alpn: ['h3'] },
    });
  });

  // The core's HTTP and Mixed servers speak HTTP/1.1 only, so a client that negotiates h2 with the
  // default ALPN gets no proxy.
  it.each(['http', 'mixed'])('puts a new or stored %s inbound behind TLS', async (protocol) => {
    const post = vi.mocked(HttpUtil.post);
    for (const mode of ['add', 'edit']) {
      post.mockClear();
      if (mode === 'add') {
        renderModal();
        chooseProtocol(protocol);
      } else {
        await renderCloneLikeEdit(
          new DBInbound({
            id: 43,
            port: 41235,
            protocol,
            settings: { auth: 'password', accounts: [{ user: 'u', pass: 'p' }] },
            streamSettings: '',
          }),
        );
      }
      fireEvent.click(await screen.findByRole('tab', { name: 'Stream' }));
      expect(screen.queryByRole('combobox', { name: 'Transmission' })).toBeNull();
      fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
      expect(screen.queryByRole('radio', { name: 'Reality' })).toBeNull();
      fireEvent.click(screen.getByRole('radio', { name: 'TLS' }));
      fireEvent.change(await screen.findByLabelText('Public Key'), {
        target: { value: '/etc/ssl/certs/p.crt' },
      });
      fireEvent.change(screen.getByLabelText('Private Key'), {
        target: { value: '/etc/ssl/private/p.key' },
      });
      fireEvent.click(primaryButton());

      const isSave = ([url]: unknown[]) => /inbounds\/(add|update)/.test(String(url));
      await waitFor(() => expect(post.mock.calls.some(isSave)).toBe(true));
      const payload = post.mock.calls.find(isSave)![1] as { streamSettings: string };
      expect(JSON.parse(payload.streamSettings)).toMatchObject({
        network: 'tcp',
        security: 'tls',
        tlsSettings: {
          alpn: ['http/1.1'],
          certificates: [{ certificateFile: '/etc/ssl/certs/p.crt' }],
        },
      });
      cleanup();
    }
  });

  // xray-core refuses a udphop mask on a listener ("client only"), so an inbound keeps its
  // advertised hop range in quicParams.udpHop: the client-side lift must not run here.
  it('keeps an inbound hop range in quicParams.udpHop on save', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const hysteria = new DBInbound({
      id: 43,
      port: 443,
      listen: '',
      protocol: 'hysteria',
      remark: 'hy',
      enable: true,
      settings: { version: 2, clients: [] },
      streamSettings: {
        network: 'hysteria',
        security: 'tls',
        hysteriaSettings: { version: 2, auth: '', udpIdleTimeout: 60 },
        tlsSettings: {
          serverName: 'hy.example.com',
          alpn: ['h3'],
          certificates: [
            { certificateFile: '/etc/ssl/certs/hy.crt', keyFile: '/etc/ssl/private/hy.key' },
          ],
        },
        finalmask: { quicParams: { udpHop: { ports: '20000-30000', interval: '5-10' } } },
      },
      sniffing: { enabled: false },
      nodeId: null,
      shareAddrStrategy: 'listen',
      shareAddr: '',
    });
    await renderCloneLikeEdit(hysteria);
    // Form watches flush in a macrotask; save only once the hop fields have emitted.
    await screen.findByDisplayValue('20000-30000');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/43';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    const finalmask = JSON.parse(payload.streamSettings).finalmask as Record<string, unknown>;
    expect(finalmask.quicParams).toMatchObject({
      udpHop: { ports: '20000-30000', interval: '5-10' },
    });
    expect(JSON.stringify(finalmask.udp ?? [])).not.toContain('udphop');
  });

  // xray-core 26.10.21 (#7206) screens a listener's source IPs with the "filter" mask.
  it('saves an inbound filter mask with both source lists', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const filter = {
      type: 'filter',
      settings: { allowedSourceIPs: ['10.0.0.0/8'], blockedSourceIPs: ['geoip:cn'] },
    };
    const hysteria = new DBInbound({
      id: 45,
      port: 443,
      listen: '',
      protocol: 'hysteria',
      remark: 'hy',
      enable: true,
      settings: { version: 2, clients: [] },
      streamSettings: {
        network: 'hysteria',
        security: 'tls',
        hysteriaSettings: { version: 2, auth: '', udpIdleTimeout: 60 },
        tlsSettings: {
          serverName: 'hy.example.com',
          alpn: ['h3'],
          certificates: [
            { certificateFile: '/etc/ssl/certs/hy.crt', keyFile: '/etc/ssl/private/hy.key' },
          ],
        },
        finalmask: { udp: [filter] },
      },
      sniffing: { enabled: false },
      nodeId: null,
      shareAddrStrategy: 'listen',
      shareAddr: '',
    });
    await renderCloneLikeEdit(hysteria);
    await screen.findByText('geoip:cn');
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/45';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    expect(JSON.parse(payload.streamSettings).finalmask.udp).toEqual([filter]);
  });

  async function savedStream(streamSettings: Record<string, unknown>, edit = () => {}) {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const inbound = cloneLikeVlessInbound('');
    await renderCloneLikeEdit(new DBInbound({ ...inbound, streamSettings }));
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    edit();
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    fireEvent.click(primaryButton());
    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    return JSON.parse(payload.streamSettings);
  }

  // Only a client reads it, so the inbound form has no control for it; the value is the operator's.
  it('keeps a stored ECH sockopt', async () => {
    const echSockopt = { dialerProxy: 'warp' };
    const stream = await savedStream({
      network: 'tcp',
      security: 'tls',
      tcpSettings: { header: { type: 'none' } },
      tlsSettings: {
        certificates: [{ certificateFile: '/a.crt', keyFile: '/a.key' }],
        echSockopt,
      },
    });
    expect(stream.tlsSettings.echSockopt).toMatchObject(echSockopt);
  });

  // DNS answers do not fit the default 1350: a transfer over the pinned core stalled there.
  it('lowers the mKCP MTU when the xDNS mask is picked', async () => {
    const stream = await savedStream(
      {
        network: 'kcp',
        security: 'none',
        kcpSettings: { mtu: 1350 },
        finalmask: { udp: [{ type: 'sudoku', settings: { password: 'p' } }] },
      },
      () => chooseSelectOption('finalmask_udp_0_type', 'xDNS'),
    );
    expect(stream.kcpSettings.mtu).toBe(900);
  });

  // xray-core 26.12.22 (#6769, #7416, #7456, #7593) extended xmc; an unregistered key is lost on save.
  it('saves every xmc key across an edit', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const settings = {
      hostname: 'mc.test',
      yggdrasil: {
        api: 'https://skin.test/api/yggdrasil',
        username: 'u',
        password: 'p',
        player: 'Notch',
        allow: [{ uuid: '069a79f4-44e9-4726-a5be-fca90e38aaf5', name: 'Notch' }],
      },
      paddings: [
        { direction: 'c2s', length: '44' },
        { direction: 's2c', length: '64-128', delay: '50-150' },
      ],
      dataChannel: 'acme:a',
      paddingChannel: 'acme:b',
      protocolVersion: 775,
    };
    const vless = new DBInbound({
      id: 46,
      port: 443,
      listen: '',
      protocol: 'vless',
      remark: 'mc',
      enable: true,
      settings: { clients: [], decryption: 'none', fallbacks: [] },
      streamSettings: {
        network: 'tcp',
        security: 'none',
        tcpSettings: { header: { type: 'none' } },
        finalmask: { tcp: [{ type: 'xmc', settings }] },
      },
      sniffing: { enabled: false },
      nodeId: null,
      shareAddrStrategy: 'listen',
      shareAddr: '',
    });
    await renderCloneLikeEdit(vless);
    fireEvent.change(await screen.findByLabelText('Hostname'), { target: { value: 'mc2.test' } });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/46';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { streamSettings: string };
    expect(JSON.parse(payload.streamSettings).finalmask.tcp).toEqual([
      { type: 'xmc', settings: { ...settings, hostname: 'mc2.test' } },
    ]);
  });

  // xray-core 26.9: the Wintun adapter type (desc) and the TUN auto-system leak guards.
  it('saves the TUN adapter type and auto-system options set in the form', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const tun = new DBInbound({
      id: 44,
      port: 0,
      listen: '',
      protocol: 'tun',
      remark: 'tun',
      enable: true,
      settings: {
        name: 'xray0',
        mtu: 1500,
        gateway: ['10.0.0.1/16'],
        dns: ['1.1.1.1'],
        userLevel: 0,
        autoSystemRoutingTable: ['0.0.0.0/0'],
        autoOutboundsInterface: 'auto',
      },
      streamSettings: {},
      sniffing: { enabled: false },
      nodeId: null,
      shareAddrStrategy: 'listen',
      shareAddr: '',
    });
    await renderCloneLikeEdit(tun);

    fireEvent.change(document.getElementById('tun-desc')!, { target: { value: 'MyTun' } });
    const guid = '01020304-0506-0708-090a-0b0c0d0e0f10';
    fireEvent.change(document.getElementById('tun-guid')!, { target: { value: guid } });
    fireEvent.click(document.getElementById('tun-auto-dns-gateway')!);
    chooseSelectOption('tun-wfp-block-leak', 'dns');
    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/44';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { settings: string };
    expect(JSON.parse(payload.settings)).toMatchObject({
      desc: 'MyTun',
      guid,
      autoSystemDnsToGateway: true,
      autoSystemWfpBlockLeak: ['dns'],
    });
  });

  it.each([
    ['the blank row itself', 1, 1, ['1.1.1.1', '9.9.9.9']],
    ['a row after a blank one', 0, 2, ['8.8.8.8']],
  ])('removes the TUN address row that was clicked: %s', async (_, blank, removed, saved) => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const seed = cloneLikeVlessInbound('203.0.113.9:8443');
    const settings = { name: 'xray0', mtu: 1500, dns: ['1.1.1.1', '8.8.8.8', '9.9.9.9'] };
    await renderCloneLikeEdit(
      new DBInbound({ ...seed, protocol: 'tun', settings, streamSettings: {} }),
    );
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    const rows = screen.getAllByLabelText('DNS');
    fireEvent.change(rows[blank], { target: { value: '' } });
    const list = rows[0].closest<HTMLElement>('.ant-form-item')!;
    fireEvent.click(within(list).getAllByRole('button', { name: 'Remove' })[removed]);
    fireEvent.click(primaryButton());

    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { settings: string };
    expect(JSON.parse(payload.settings).dns).toEqual(saved);
  });

  // Clients and enable change through their own endpoints; the server keeps the
  // stored ones, so the edit form must neither send nor validate its stale copy.
  // The editor saves the whole form, so a form left on the old target undid the switch.
  it('saves the target a REALITY watch switch moved to, not the one it opened with', async () => {
    const post = vi.mocked(HttpUtil.post);
    const get = vi.mocked(HttpUtil.get);
    const realPost = post.getMockImplementation();
    const realGet = get.getMockImplementation();
    onTestFinished(() => {
      post.mockImplementation(realPost!);
      get.mockImplementation(realGet!);
    });
    const status = (target: string, serverNames: string[], spares: string[]) => ({
      success: true,
      msg: '',
      obj: {
        inboundId: 42,
        target,
        serverNames,
        spares,
        auto: false,
        checkedAt: 0,
        ok: false,
        fails: 0,
        reason: '',
        latencyMs: 0,
        events: [],
      },
    });
    get.mockImplementation(async (url: string) =>
      url.startsWith('/panel/api/realityWatch/status/')
        ? status('example.com:443', ['example.com'], ['spare.example:443'])
        : realGet!(url),
    );
    post.mockImplementation(async (url: string) =>
      url.startsWith('/panel/api/realityWatch/switch/')
        ? status('spare.example:443', ['spare.example'], ['example.com:443'])
        : { success: true, msg: '', obj: {} },
    );
    post.mockClear();
    await renderCloneLikeEdit(cloneLikeVlessInbound('example.com:443'));

    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    fireEvent.click(screen.getByRole('button', { name: /Keep REALITY working/ }));
    fireEvent.click(await screen.findByRole('button', { name: 'Switch to this now' }));
    expect(await screen.findByDisplayValue('spare.example:443')).toBeTruthy();
    fireEvent.click(primaryButton());

    await waitFor(() =>
      expect(post.mock.calls.some(([url]) => String(url).includes('/inbounds/update/'))).toBe(true),
    );
    const update = post.mock.calls.find(([url]) => String(url).includes('/inbounds/update/'))!;
    const stream = JSON.parse((update[1] as { streamSettings: string }).streamSettings);
    expect(stream.realitySettings.target).toBe('spare.example:443');
    expect(stream.realitySettings.serverNames).toEqual(['spare.example']);
  }, 20_000);

  it('edit save neither sends nor validates the clients it loaded', async () => {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const dbInbound = cloneLikeVlessInbound('example.com:443');
    const legacy = new DBInbound({
      ...dbInbound,
      settings: {
        ...(dbInbound.settings as Record<string, unknown>),
        clients: [{ email: 'legacy', id: '' }],
      },
    });
    await renderCloneLikeEdit(legacy);

    fireEvent.click(primaryButton());

    await waitFor(() => expect(post).toHaveBeenCalled());
    const payload = post.mock.calls[0][1] as { settings: string };
    expect(JSON.parse(payload.settings)).not.toHaveProperty('clients');
  });

  it('offers the enable switch when adding an inbound but not when editing one', async () => {
    renderModal();
    expect(document.getElementById('inbound-enable')).not.toBeNull();
    cleanup();
    await renderCloneLikeEdit(cloneLikeVlessInbound('example.com:443'));
    expect(document.getElementById('inbound-enable')).toBeNull();
  });
});

describe('switching the protocol of a new inbound', () => {
  async function pickTransport(label: string) {
    fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
    const transport = screen.getByRole('combobox', { name: 'Transmission' });
    const option = within(transport).getByRole('option', { name: label }) as HTMLOptionElement;
    fireEvent.change(transport, { target: { value: option.value } });
    await settle();
  }

  async function pickSecurity(name: string) {
    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    fireEvent.click(screen.getByRole('radio', { name }));
    await settle();
  }

  async function savedPayload() {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    fireEvent.click(primaryButton());
    const isAdd = ([url]: unknown[]) => url === '/panel/api/inbounds/add';
    await waitFor(() => expect(post.mock.calls.some(isAdd)).toBe(true));
    return post.mock.calls.find(isAdd)![1] as { streamSettings: string; tag: string };
  }

  // These run outside Xray or without a transport and show no Security tab to fix a refusal on.
  it.each(['mtproto', 'amneziawg', 'tuic', 'tun'])(
    'leaves no unfinished TLS block behind on %s',
    async (protocol) => {
      renderModal();
      await pickSecurity('TLS');
      chooseProtocol(protocol);
      await settle();

      expect((await savedPayload()).streamSettings).toBe('');
    },
  );

  it('tags an MTProto inbound as TCP after mKCP was picked', async () => {
    renderModal();
    await pickTransport('mKCP');
    chooseProtocol('mtproto');
    await settle();

    expect((await savedPayload()).tag).toMatch(/^in-\d+-tcp$/);
  });

  // The server refuses XDRIVE outside VLESS, and the transport list does not offer it there.
  it.each(['vmess', 'trojan', 'shadowsocks'])('moves %s off an XDRIVE stream', async (protocol) => {
    renderModal();
    await pickTransport('XDRIVE');
    chooseProtocol(protocol);
    await settle();

    const stream = JSON.parse((await savedPayload()).streamSettings) as Record<string, unknown>;
    expect(stream).toMatchObject({ network: 'tcp', security: 'none' });
    expect(stream).not.toHaveProperty('xdriveSettings');
  });

  it('keeps the transport of a protocol that offers it too', async () => {
    renderModal();
    await pickTransport('gRPC');
    fireEvent.change(await screen.findByLabelText('Service Name'), { target: { value: 'svc' } });
    chooseProtocol('trojan');
    await settle();

    expect(JSON.parse((await savedPayload()).streamSettings)).toMatchObject({
      network: 'grpc',
      grpcSettings: { serviceName: 'svc' },
    });
  });

  it('offers h2 again on leaving a proxy inbound, which speaks HTTP/1.1 only', async () => {
    renderModal();
    chooseProtocol('http');
    await settle();
    await pickSecurity('TLS');
    chooseProtocol('trojan');
    await settle();
    fireEvent.change(await screen.findByLabelText('Public Key'), { target: { value: '/c.pem' } });
    fireEvent.change(screen.getByLabelText('Private Key'), { target: { value: '/k.pem' } });

    const stream = JSON.parse((await savedPayload()).streamSettings);
    expect(stream.tlsSettings.alpn).toEqual(['h2', 'http/1.1']);
  });

  it('drops REALITY where the new protocol does not offer it', async () => {
    renderModal();
    await pickSecurity('Reality');
    chooseProtocol('shadowsocks');
    await settle();

    const stream = JSON.parse((await savedPayload()).streamSettings) as Record<string, unknown>;
    expect(stream).toMatchObject({ network: 'tcp', security: 'none' });
    expect(stream).not.toHaveProperty('realitySettings');
  });
});

// The master's file of the same name is another certificate: its pin locks every client out.
it.each([
  [null, { certificateFile: '/c.pem', keyFile: '/k.pem' }, '/panel/api/server/getCertHash'],
  [3, { certificateFile: '/c.pem', keyFile: '/k.pem' }, '/panel/api/nodes/certHash/3'],
  [3, { certificate: ['PEM'], key: ['KEY'] }, '/panel/api/server/getCertHash'],
])('pins the certificate of an inbound on node %s from the host that has it', async (...args) => {
  const [nodeId, certificate, url] = args;
  const row = cloneLikeVlessInbound('203.0.113.9:8443');
  row.nodeId = nodeId;
  const tlsSettings = { serverName: 'a.test', certificates: [certificate] };
  row.streamSettings = { network: 'tcp', security: 'tls', tcpSettings: {}, tlsSettings };
  await renderCloneLikeEdit(row);
  fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
  const post = vi.mocked(HttpUtil.post);
  post.mockClear();
  post.mockResolvedValueOnce({ success: true, msg: '', obj: ['ab'.repeat(32)] });
  fireEvent.click(await screen.findByRole('button', { name: /Fill from this inbound's/ }));
  await waitFor(() => expect(screen.getByText('ab'.repeat(32))).toBeTruthy());
  expect(post.mock.calls.map(([called]) => called)).toEqual([url]);
});

it('tags an XHTTP inbound by the UDP socket that h3 alone gives it', async () => {
  const row = cloneLikeVlessInbound('203.0.113.9:8443');
  const tlsSettings = {
    alpn: ['h3', 'h2'],
    certificates: [{ certificateFile: '/c', keyFile: '/k' }],
  };
  const streamSettings = { network: 'xhttp', security: 'tls', xhttpSettings: {}, tlsSettings };
  await renderCloneLikeEdit(new DBInbound({ ...row, tag: `in-${row.port}-tcp`, streamSettings }));
  fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
  const h2 = document.querySelector('.ant-select-selection-item[title="h2"]')!;
  fireEvent.click(h2.querySelector('.ant-select-selection-item-remove, .ant-tag-close-icon')!);
  await settle();
  const post = vi.mocked(HttpUtil.post);
  post.mockClear();
  fireEvent.click(primaryButton());
  const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
  await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
  expect(post.mock.calls.find(isUpdate)![1]).toMatchObject({ tag: `in-${row.port}-udp` });
});

// Up to v3.13.5 the panel tagged this row "tcp"; renaming it over a remark would break routing by tag.
it.each([
  ['Remark', 'renamed', 'in-41234-tcp'],
  ['Port', '8443', 'in-8443-udp'],
])('keeps the former automatic tag until the inbound moves: %s', async (field, value, tag) => {
  const row = cloneLikeVlessInbound('203.0.113.9:8443');
  const tlsSettings = { alpn: ['h3'], certificates: [{ certificateFile: '/c', keyFile: '/k' }] };
  const streamSettings = { network: 'xhttp', security: 'tls', xhttpSettings: {}, tlsSettings };
  await renderCloneLikeEdit(new DBInbound({ ...row, tag: 'in-41234-tcp', streamSettings }));
  fireEvent.change(screen.getByLabelText(field), { target: { value } });
  await settle();
  const post = vi.mocked(HttpUtil.post);
  post.mockClear();
  fireEvent.click(primaryButton());
  const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
  await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
  expect(post.mock.calls.find(isUpdate)![1]).toMatchObject({ tag });
});

// The pin travels in every link, so it has to be the certificate the saved inbound presents.
describe('pinning the certificate the inbound presents', () => {
  const ownFile = { certificateFile: '/own.pem', keyFile: '/own.key' };

  async function openSecurity(certificates: Record<string, unknown>[]) {
    const row = cloneLikeVlessInbound('203.0.113.9:8443');
    const tlsSettings = { serverName: 'a.test', certificates };
    row.streamSettings = { network: 'tcp', security: 'tls', tcpSettings: {}, tlsSettings };
    await renderCloneLikeEdit(row);
    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
  }

  async function hashedCertificate() {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    fireEvent.click(await screen.findByRole('button', { name: /Fill from this inbound's/ }));
    await settle();
    return post.mock.calls[0][1];
  }

  it('hashes the pasted certificate, not the path it replaced', async () => {
    await openSecurity([ownFile]);
    fireEvent.click(await screen.findByText('File Content'));
    await settle();
    fireEvent.change(screen.getByLabelText('Public Key'), { target: { value: 'NEWPEM' } });
    await settle();
    expect(await hashedCertificate()).toEqual({ certFile: '', certContent: 'NEWPEM' });
  });

  it('skips a certificate that only verifies clients', async () => {
    await openSecurity([{ certificateFile: '/ca.pem', keyFile: '', usage: 'verify' }, ownFile]);
    expect(await hashedCertificate()).toEqual({ certFile: '/own.pem', certContent: '' });
  });
});

describe('clearing an optional number', () => {
  const quic = { congestion: 'bbr', maxIdleTimeout: 30, maxIncomingStreams: 1024 };
  const tls = { serverName: 'a.test', certificates: [{ certificateFile: '/c', keyFile: '/k' }] };

  async function savedAfterClearing(row: Record<string, unknown>, fields: string[]) {
    const seed = cloneLikeVlessInbound('203.0.113.9:8443');
    await renderCloneLikeEdit(new DBInbound({ ...seed, ...row }));
    for (const tab of ['Protocol', 'Stream', 'Security']) {
      const button = screen.queryByRole('tab', { name: tab });
      if (button) fireEvent.click(button);
    }
    for (const name of fields) {
      fireEvent.change(await screen.findByLabelText(name), { target: { value: '' } });
      await settle();
    }
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    fireEvent.click(primaryButton());
    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/42';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const body = post.mock.calls.find(isUpdate)![1] as Record<string, string>;
    return {
      subSortIndex: body.subSortIndex,
      settings: JSON.parse(body.settings),
      stream: body.streamSettings ? JSON.parse(body.streamSettings) : undefined,
    };
  }

  it('saves the default of each field a REALITY inbound leaves empty', async () => {
    const saved = await savedAfterClearing({ subSortIndex: 7 }, [
      'Subscription sort order',
      'Vision testseed 2',
      'Xver',
    ]);
    expect(saved.subSortIndex).toBe(1);
    expect(saved.settings.testseed).toEqual([900, 500, 900, 256]);
    expect(saved.stream.realitySettings.xver).toBe(0);
  });

  it('leaves out the QUIC limits a Hysteria inbound no longer sets', async () => {
    const streamSettings = {
      network: 'hysteria',
      security: 'tls',
      hysteriaSettings: { version: 2, udpIdleTimeout: 90 },
      tlsSettings: tls,
      finalmask: { quicParams: quic },
    };
    const saved = await savedAfterClearing(
      { protocol: 'hysteria', settings: { version: 2, clients: [] }, streamSettings },
      ['UDP idle timeout (s)', 'Max Idle Timeout (s)', 'Max Incoming Streams'],
    );
    expect(saved.stream.hysteriaSettings.udpIdleTimeout).toBe(60);
    expect(saved.stream.finalmask.quicParams).toEqual({ congestion: 'bbr' });
  });
});

describe('VLESS fallback safety', () => {
  it('disables adding fallbacks with server decryption and keeps removal available', async () => {
    vi.mocked(HttpUtil.get).mockResolvedValueOnce({
      success: true,
      msg: '',
      obj: [{ dest: '8080' }],
    });
    const inbound = cloneLikeVlessInbound('example.com:443');
    inbound.settings = {
      clients: [],
      decryption: 'mlkem768x25519plus.native.600s.key',
      encryption: 'none',
    };
    await renderCloneLikeEdit(inbound);
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    await waitFor(() => expect(screen.getByDisplayValue('8080')).toBeTruthy());
    expect(
      (screen.getByRole('button', { name: /Add fallback$/i }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
    expect(
      screen.getByText(/Remove and save fallback rules before enabling VLESS decryption/),
    ).toBeTruthy();
  });
  // The core runs Vision inside VLESS encryption on any transport, and the seed with it.
  it.each([
    ['mlkem768x25519plus.native.600s.key', true],
    ['none', false],
  ])('offers the Vision seed over WebSocket with decryption %s: %s', async (decryption, shown) => {
    const inbound = cloneLikeVlessInbound('example.com:443');
    inbound.settings = { clients: [], decryption, encryption: 'none' };
    inbound.streamSettings = { network: 'ws', security: 'none', wsSettings: { path: '/' } };
    await renderCloneLikeEdit(inbound);
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    await screen.findByLabelText('Decryption');
    expect(screen.queryAllByRole('spinbutton', { name: /testseed/i })).toHaveLength(shown ? 4 : 0);
  });

  it('uses server decryption rather than outbound encryption for eligibility', async () => {
    const inbound = cloneLikeVlessInbound('example.com:443');
    inbound.settings = { clients: [], decryption: 'none', encryption: 'link-only-key' };
    await renderCloneLikeEdit(inbound);
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    await waitFor(() =>
      expect(
        (screen.getByRole('button', { name: /Add fallback$/i }) as HTMLButtonElement).disabled,
      ).toBe(false),
    );
  });

  it('retains unsaved fallback rows when decryption becomes incompatible', async () => {
    messageError.mockClear();
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    await renderCloneLikeEdit(cloneLikeVlessInbound('example.com:443'));
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    fireEvent.click(screen.getByRole('button', { name: /Add fallback$/i }));
    fireEvent.change(screen.getByLabelText('Dest'), { target: { value: '8080' } });
    fireEvent.change(screen.getByLabelText('Decryption'), {
      target: { value: 'mlkem768x25519plus.native.600s.key' },
    });
    fireEvent.click(primaryButton());
    await waitFor(() =>
      expect(messageError).toHaveBeenCalledWith(
        expect.stringContaining('Remove and save fallback rules'),
      ),
    );
    expect(screen.getByDisplayValue('8080')).toBeTruthy();
    expect(post).not.toHaveBeenCalled();
  });

  it('requests legacy fallback removal in the same save as active decryption', async () => {
    vi.mocked(HttpUtil.get).mockResolvedValueOnce({
      success: true,
      msg: '',
      obj: [{ dest: '8080' }],
    });
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const inbound = cloneLikeVlessInbound('example.com:443');
    inbound.settings = {
      clients: [],
      decryption: 'mlkem768x25519plus.native.600s.key',
      encryption: 'none',
    };
    await renderCloneLikeEdit(inbound);
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    await waitFor(() => expect(screen.getByDisplayValue('8080')).toBeTruthy());
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    fireEvent.click(primaryButton());
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    expect(post).toHaveBeenCalledWith(
      '/panel/api/inbounds/update/42',
      expect.objectContaining({ protocol: 'vless' }),
      { params: { clearFallbacks: true } },
    );
    const payload = post.mock.calls[0][1] as { settings: string };
    expect(JSON.parse(payload.settings).decryption).toBe('mlkem768x25519plus.native.600s.key');
  });

  it('keeps a TLS to None draft when the atomic update is rejected', async () => {
    vi.mocked(HttpUtil.get).mockResolvedValueOnce({
      success: true,
      msg: '',
      obj: [{ dest: '8080' }],
    });
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    post.mockResolvedValueOnce({ success: false, msg: 'port conflict', obj: null });
    const onClose = vi.fn();
    const onSaved = vi.fn();
    const inbound = cloneLikeVlessInbound('example.com:443');
    inbound.settings = { clients: [], decryption: 'none', encryption: 'none', fallbacks: [] };
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={onClose}
        onSaved={onSaved}
      />,
    );
    await act(async () => {});
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    await waitFor(() => expect(screen.getByDisplayValue('8080')).toBeTruthy());
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    fireEvent.click(screen.getByRole('radio', { name: 'None' }));

    fireEvent.click(primaryButton());
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1));
    expect(post).toHaveBeenCalledWith(
      '/panel/api/inbounds/update/42',
      expect.objectContaining({ protocol: 'vless' }),
      { params: { clearFallbacks: true } },
    );
    const payload = post.mock.calls[0][1] as { streamSettings: string };
    expect(JSON.parse(payload.streamSettings).security).toBe('none');
    expect(post.mock.calls.map(([url]) => url)).toEqual(['/panel/api/inbounds/update/42']);
    expect(onSaved).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();

    await waitFor(() => expect(primaryButton().className).not.toContain('ant-btn-loading'));
    fireEvent.click(primaryButton());
    await waitFor(() => expect(post).toHaveBeenCalledTimes(2));
    expect(post.mock.calls[1][2]).toEqual({ params: { clearFallbacks: true } });
  });

  it('keeps the draft open when saving fallback rules fails', async () => {
    messageError.mockClear();
    const post = vi.mocked(HttpUtil.post);
    post
      .mockResolvedValueOnce({ success: true, msg: '', obj: { id: 42 } })
      .mockResolvedValueOnce({ success: false, msg: 'save failed', obj: null });
    const onClose = vi.fn();
    const onSaved = vi.fn();
    const inbound = cloneLikeVlessInbound('example.com:443');
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={onClose}
        onSaved={onSaved}
      />,
    );
    await act(async () => {});
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    fireEvent.click(screen.getByRole('button', { name: /Add fallback$/i }));
    fireEvent.change(screen.getByLabelText('Dest'), { target: { value: '8080' } });
    fireEvent.click(primaryButton());
    await waitFor(() =>
      expect(messageError).toHaveBeenCalledWith(
        expect.stringContaining('Could not load or save fallback rules'),
      ),
    );
    expect(onClose).not.toHaveBeenCalled();
    expect(onSaved).not.toHaveBeenCalled();
    expect(screen.getByDisplayValue('8080')).toBeTruthy();
  });
});

function shadowsocksRealityInbound(network: string) {
  return new DBInbound({
    id: 43,
    port: 8388,
    listen: '',
    protocol: 'shadowsocks',
    remark: 'ss reality',
    enable: true,
    settings: { method: 'aes-256-gcm', password: 'pass', network, clients: [] },
    streamSettings: {
      network: 'tcp',
      security: 'reality',
      realitySettings: {
        show: false,
        target: 'example.com:443',
        dest: 'example.com:443',
        xver: 0,
        serverNames: ['example.com'],
        privateKey: 'private',
        shortIds: ['abcd1234'],
        settings: { publicKey: 'public', fingerprint: 'chrome', spiderX: '/' },
      },
    },
    sniffing: { enabled: false },
    nodeId: null,
    shareAddrStrategy: 'listen',
    shareAddr: '',
  });
}

describe('Shadowsocks REALITY form', () => {
  function renderReality(network: string) {
    const inbound = shadowsocksRealityInbound(network);
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={() => {}}
        onSaved={() => {}}
      />,
    );
  }

  it('explains that distribution is JSON-only for a TCP listener', async () => {
    await act(async () => {});
    renderReality('tcp');
    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    expect(screen.getByText(/distributed through the Xray JSON subscription only/)).toBeTruthy();
  });

  it('rejects an unsafe non-TCP listener before saving', async () => {
    messageError.mockClear();
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    await act(async () => {});
    renderReality('tcp,udp');
    fireEvent.click(screen.getByRole('tab', { name: 'Security' }));
    expect(screen.getByText(/requires the Shadowsocks network to be TCP only/)).toBeTruthy();
    fireEvent.click(primaryButton());
    await waitFor(() =>
      expect(messageError).toHaveBeenCalledWith(
        expect.stringContaining('Shadowsocks REALITY requires'),
      ),
    );
    expect(post).not.toHaveBeenCalled();
  });
});

it('lets a second HTTP path be typed after a comma', async () => {
  const post = vi.mocked(HttpUtil.post);
  post.mockClear();
  const header = { type: 'http', request: { path: ['/a'], headers: {} } };
  const inbound = new DBInbound({
    id: 9,
    port: 8443,
    protocol: 'vless',
    settings: { clients: [], decryption: 'none' },
    streamSettings: { network: 'tcp', security: 'none', tcpSettings: { header } },
  });
  renderWithProviders(
    <InboundFormModal
      open
      mode="edit"
      dbInbound={inbound}
      dbInbounds={[inbound]}
      availableNodes={[]}
      onClose={() => {}}
      onSaved={() => {}}
    />,
  );
  await settle();
  fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
  const path = screen.getByLabelText<HTMLInputElement>('Request path');
  for (const typed of [',', '/', 'b', ',']) {
    fireEvent.change(path, { target: { value: path.value + typed } });
  }
  expect(path.value).toBe('/a,/b,');
  fireEvent.click(primaryButton());
  await waitFor(() => expect(post).toHaveBeenCalled());
  const saved = JSON.parse((post.mock.calls[0][1] as { streamSettings: string }).streamSettings);
  expect(saved.tcpSettings.header.request.path).toEqual(['/a', '/b']);
});

// Both would open the port's UDP socket, and the core then loses a share of the connections.
describe('Shadowsocks over a transport that runs on UDP', () => {
  const kcp = { network: 'kcp', security: 'none', kcpSettings: {} };
  const h3 = {
    network: 'xhttp',
    security: 'tls',
    tlsSettings: { alpn: ['h3'], certificates: [{ certificateFile: '/c.pem', keyFile: '/k.pem' }] },
    xhttpSettings: { path: '/' },
  };

  async function openStored(streamSettings: Record<string, unknown>, network: string) {
    messageError.mockClear();
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    const inbound = new DBInbound({
      id: 9,
      port: 8443,
      protocol: 'shadowsocks',
      settings: { method: 'aes-256-gcm', password: 'p', network, clients: [] },
      streamSettings,
    });
    renderWithProviders(
      <InboundFormModal
        open
        mode="edit"
        dbInbound={inbound}
        dbInbounds={[inbound]}
        availableNodes={[]}
        onClose={() => {}}
        onSaved={() => {}}
      />,
    );
    await settle();
    return post;
  }

  const alertText = /already use this port for UDP/;

  it.each([
    ['mKCP', kcp],
    ['XHTTP over HTTP/3', h3],
  ])('refuses an edit that adds UDP over %s', async (_name, streamSettings) => {
    const post = await openStored(streamSettings, 'tcp');
    fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
    expect(screen.queryByText(alertText)).toBeNull();
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    const select = screen.getByRole('combobox', { name: 'Network' });
    const both = within(select).getByRole('option', { name: 'TCP, UDP' }) as HTMLOptionElement;
    fireEvent.change(select, { target: { value: both.value } });
    await settle();
    fireEvent.click(primaryButton());
    await waitFor(() =>
      expect(messageError).toHaveBeenCalledWith(expect.stringMatching(alertText)),
    );
    expect(post).not.toHaveBeenCalled();
  });

  // Refusing these would keep an operator from renaming or switching off a stored inbound.
  it.each([
    ['mKCP', kcp],
    ['XHTTP over HTTP/3', h3],
  ])('warns about one stored over %s and still saves it', async (_name, streamSettings) => {
    const post = await openStored(streamSettings, 'tcp,udp');
    fireEvent.click(screen.getByRole('tab', { name: 'Stream' }));
    const alert = screen.getByText(alertText).closest('.ant-alert');
    expect(alert?.className).toContain('ant-alert-warning');
    fireEvent.click(primaryButton());
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/inbounds/update/9', expect.anything()),
    );
    expect(messageError).not.toHaveBeenCalled();
  });
});

describe('AmneziaWG version preset on a saved inbound', () => {
  const keys = Wireguard.generateKeypair();
  const tunnel = {
    privateKey: keys.privateKey,
    publicKey: keys.publicKey,
    subnetIp: '10.66.0.0',
    subnetCidr: 22,
    mtu: 1380,
    primaryDns: '9.9.9.9',
    secondaryDns: '149.112.112.112',
    clientAllowedIPs: '10.66.0.0/22',
    externalInterface: 'eth1',
    ipv6Enabled: false,
    ipv6Subnet: '',
    ipv6ExternalInterface: '',
    kernelMode: false,
  };

  function awgInbound(server: Record<string, unknown>) {
    return new DBInbound({
      id: 45,
      port: 51820,
      listen: '',
      protocol: 'amneziawg',
      remark: 'awg',
      enable: true,
      settings: { server, clients: [{ email: 'peer-1', allowedIPs: ['10.66.0.2/32'] }] },
      streamSettings: {},
      sniffing: { enabled: false },
      nodeId: null,
      shareAddrStrategy: 'listen',
      shareAddr: '',
    });
  }

  async function saveServer(): Promise<Record<string, unknown>> {
    const post = vi.mocked(HttpUtil.post);
    post.mockClear();
    fireEvent.click(primaryButton());
    const isUpdate = ([url]: unknown[]) => url === '/panel/api/inbounds/update/45';
    await waitFor(() => expect(post.mock.calls.some(isUpdate)).toBe(true));
    const payload = post.mock.calls.find(isUpdate)![1] as { settings: string };
    return (JSON.parse(payload.settings) as { server: Record<string, unknown> }).server;
  }

  async function openEditor(server: Record<string, unknown>) {
    await renderCloneLikeEdit(awgInbound(server));
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
  }

  const versionRadio = (version: AwgClientVersion) =>
    screen.getByRole('radio', { name: version }) as HTMLInputElement;

  const previous: Record<AwgClientVersion, AwgClientVersion> = {
    '1.0': '3.1',
    '2.0': '3.1',
    '3.1': '1.0',
  };

  const KEYS_NEWER_THAN_2_0 = [
    'HeaderProtectionKey',
    'ContentPaddingAddition',
    'RekeyAfterTime',
    'RekeyTimeout',
    'RejectAfterTime',
    'KeepaliveTimeout',
    'MaxHandshakeAttempts',
    'RandomTrailers',
    'DisableCookies',
  ];
  const CONF_KEYS_NEWER_THAN: Record<AwgClientVersion, string[]> = {
    '1.0': ['S3', 'S4', 'I1', 'I2', 'I3', 'I4', 'I5', ...KEYS_NEWER_THAN_2_0],
    '2.0': KEYS_NEWER_THAN_2_0,
    '3.1': [],
  };

  it.each(AWG_CLIENT_VERSIONS)(
    'saves a switch to %s and reopens on it with the rest of the tunnel unchanged',
    async (version) => {
      await openEditor({ ...tunnel, ...generateAwgObfuscation(previous[version]) });

      fireEvent.click(versionRadio(version));
      const title = await screen.findByText('Generate new obfuscation parameters?', {
        selector: '.ant-modal-confirm-title',
      });
      await act(async () => {
        const dialog = title.closest('.ant-modal-confirm') as HTMLElement;
        fireEvent.click(within(dialog).getByRole('button', { name: 'Regenerate' }));
      });
      const saved = await saveServer();

      expect(saved).toMatchObject(tunnel);
      expect(awgClientVersion(saved)).toBe(version);
      const conf = genAmneziaWGConfig({
        settings: {
          server: saved,
          clients: [{ email: 'peer-1', privateKey: 'k', allowedIPs: ['10.66.0.2/32'] }],
        } as unknown as AmneziawgInboundSettings,
        address: 'awg.example.test',
        port: 51820,
        peerIndex: 0,
      });
      const confKeys = conf.split('\n').map((line) => line.split(' = ')[0]);
      for (const key of CONF_KEYS_NEWER_THAN[version]) expect(confKeys).not.toContain(key);

      // Opening the saved inbound and saving it untouched must not regenerate anything.
      cleanup();
      await openEditor(saved);
      expect(versionRadio(version).checked).toBe(true);
      expect(await saveServer()).toEqual(saved);
    },
  );
});

describe('VLESS encryption client RTT mode', () => {
  const key = 'kO9pIKKPtoUCzo3ZWfWfp0lQoWCyJC1TqL8oz1hpsFM';
  const decryption = `mlkem768x25519plus.native.600s.${key}`;
  const encryption = (rtt: string) => `mlkem768x25519plus.native.${rtt}.${key}`;
  const generated = {
    success: true,
    msg: '',
    obj: { auths: [{ id: 'x25519', decryption, encryption: encryption('0rtt') }] },
  };

  async function openProtocolTab(settings: Record<string, unknown>) {
    const inbound = cloneLikeVlessInbound('example.com:443');
    inbound.settings = { clients: [], ...settings };
    await renderCloneLikeEdit(inbound);
    fireEvent.click(screen.getByRole('tab', { name: 'Protocol' }));
    await screen.findByLabelText('Decryption');
  }
  const value = (label: string) => (screen.getByLabelText(label) as HTMLInputElement).value;
  const rttSelect = () => screen.getByLabelText<HTMLSelectElement>('Client RTT mode');
  const chooseRtt = (text: string) => chooseSelectOption(rttSelect().id, text);

  it('switches a saved inbound to 1-RTT without touching its keys', async () => {
    await openProtocolTab({ decryption, encryption: encryption('0rtt') });
    chooseRtt('1-RTT (full handshake)');
    expect(value('Encryption')).toBe(encryption('1rtt'));
    expect(value('Decryption')).toBe(decryption);
    expect(screen.getByText('Selected: X25519 (native), 1rtt')).toBeTruthy();
  });

  it('generates keys in the chosen mode and holds the choice until they arrive', async () => {
    await openProtocolTab({ decryption: 'none', encryption: 'none' });
    chooseRtt('1-RTT (full handshake)');
    let reply: (msg: unknown) => void = () => {};
    vi.mocked(HttpUtil.get).mockImplementationOnce(
      () => new Promise((resolve) => (reply = resolve as typeof reply)),
    );
    fireEvent.click(screen.getByRole('button', { name: 'Generate' }));
    await waitFor(() => expect(rttSelect().disabled).toBe(true));

    await act(async () => reply(generated));

    expect(value('Encryption')).toBe(encryption('1rtt'));
    expect(value('Decryption')).toBe(decryption);
    expect(rttSelect().disabled).toBe(false);
  });
});
