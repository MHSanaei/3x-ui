import { afterEach, describe, it, expect, vi } from 'vitest';
import { screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import ClientInfoModal from '@/pages/clients/ClientInfoModal';
import ClientQrModal from '@/pages/clients/ClientQrModal';
import type { ClientTunnelConfig } from '@/generated/zod';
import type { ClientRecord, InboundOption } from '@/hooks/useClients';
import type { HostRecord } from '@/schemas/api/host';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

afterEach(() => {
  vi.restoreAllMocks();
});

const deAwgInbound = {
  id: 101,
  tag: 'awg-de',
  remark: 'DE · Kelsterbach',
  port: 52716,
  protocol: 'amneziawg',
} as InboundOption;
const fiAwgInbound = {
  id: 102,
  tag: 'awg-fi',
  remark: 'FI · Helsinki',
  port: 26641,
  protocol: 'amneziawg',
} as InboundOption;
const usWgInbound = {
  id: 201,
  tag: 'wg-us',
  remark: 'US · New York',
  port: 51820,
  protocol: 'wireguard',
} as InboundOption;
const euWgInbound = {
  id: 202,
  tag: 'wg-eu',
  remark: 'EU · Frankfurt',
  port: 51821,
  protocol: 'wireguard',
} as InboundOption;

function client(email: string, inboundIds: number[]): ClientRecord {
  return { id: email, email, inboundIds, enable: true } as unknown as ClientRecord;
}

function conf(inboundId: number, endpoint = ''): ClientTunnelConfig {
  return {
    inboundId,
    deviceId: 'primary',
    deviceName: '',
    enabled: true,
    endpoint,
    text: `[Interface]\nPrivateKey = key-${inboundId}\n[Peer]\nEndpoint = ${endpoint || 'vpn.example.test:1'}`,
  };
}

// The panel renders the .conf files; the windows only label and present them.
function serveTunnelConfigs(configs: ClientTunnelConfig[]) {
  const get = HttpUtil.get.bind(HttpUtil);
  vi.spyOn(HttpUtil, 'get').mockImplementation((url, ...rest) =>
    url.startsWith('/panel/api/clients/tunnelConfigs/')
      ? Promise.resolve(new Msg(true, '', configs))
      : get(url, ...rest),
  );
}

describe('Multi-tunnel Client Modals', () => {
  it('renders distinct labeled ConfigBlocks in ClientInfoModal for multiple AmneziaWG inbounds', async () => {
    serveTunnelConfigs([conf(101), conf(102)]);
    renderWithProviders(
      <ClientInfoModal
        open
        client={client('NSK-RT-01', [101, 102])}
        inboundsById={{ 101: deAwgInbound, 102: fiAwgInbound }}
        isOnline={false}
        onOpenChange={() => {}}
      />,
    );

    expect(await screen.findByText('FI · Helsinki')).toBeTruthy();
    expect(screen.getAllByText('DE · Kelsterbach')).toHaveLength(2);
    expect(document.querySelectorAll('.config-block')).toHaveLength(2);
  });

  it('renders distinct labeled connection rows in ClientInfoModal for multiple WireGuard inbounds', async () => {
    serveTunnelConfigs([conf(201), conf(202)]);
    renderWithProviders(
      <ClientInfoModal
        open
        client={client('WG-CLIENT', [201, 202])}
        inboundsById={{ 201: usWgInbound, 202: euWgInbound }}
        isOnline={false}
        onOpenChange={() => {}}
      />,
    );

    expect(await screen.findByText('EU · Frankfurt')).toBeTruthy();
    expect(screen.getAllByText('US · New York')).toHaveLength(2);
    expect(document.querySelectorAll('.link-row')).toHaveLength(2);
  });

  it('shows the tunnel sections loading in ClientInfoModal until the panel answers', async () => {
    const get = HttpUtil.get.bind(HttpUtil);
    vi.spyOn(HttpUtil, 'get').mockImplementation((url, ...rest) =>
      url.startsWith('/panel/api/clients/tunnelConfigs/')
        ? new Promise(() => {})
        : get(url, ...rest),
    );
    renderWithProviders(
      <ClientInfoModal
        open
        client={client('PENDING', [101])}
        inboundsById={{ 101: deAwgInbound }}
        isOnline={false}
        onOpenChange={() => {}}
      />,
    );

    expect(await screen.findByText('AmneziaWG config')).toBeTruthy();
    expect(document.querySelector('.ant-spin-spinning')).not.toBeNull();
    expect(document.querySelectorAll('.config-block')).toHaveLength(0);
  });

  it('renders single default-labeled ConfigBlock in ClientInfoModal for single inbound', async () => {
    serveTunnelConfigs([conf(101)]);
    renderWithProviders(
      <ClientInfoModal
        open
        client={client('SINGLE-CLIENT', [101])}
        inboundsById={{ 101: deAwgInbound }}
        isOnline={false}
        onOpenChange={() => {}}
      />,
    );

    expect(await screen.findByText('Config')).toBeTruthy();
    expect(document.querySelectorAll('.config-block')).toHaveLength(1);
  });

  it('renders separate collapse panels in ClientQrModal for multiple AmneziaWG inbounds', async () => {
    serveTunnelConfigs([conf(101), conf(102)]);
    renderWithProviders(
      <MemoryRouter initialEntries={['/clients']}>
        <ClientQrModal
          open
          client={client('NSK-RT-01', [101, 102])}
          inboundsById={{ 101: deAwgInbound, 102: fiAwgInbound }}
          onOpenChange={() => {}}
        />
      </MemoryRouter>,
    );

    expect(await screen.findByText('DE · Kelsterbach')).toBeTruthy();
    expect(screen.getByText('FI · Helsinki')).toBeTruthy();
  });

  // The panel renders one config per Host address the subscription advertises.
  const edgeConfigs = [conf(201, 'edge.example.com:443'), conf(201, 'edge2.example.com:51820')];
  const edgeLabels = [
    'US · New York - edge.example.com:443',
    'US · New York - edge2.example.com:51820',
  ];

  it('renders one ConfigBlock per Host in ClientInfoModal', async () => {
    serveTunnelConfigs(edgeConfigs);
    renderWithProviders(
      <ClientInfoModal
        open
        client={client('WG-CLIENT', [201])}
        inboundsById={{ 201: usWgInbound }}
        isOnline={false}
        onOpenChange={() => {}}
      />,
    );

    for (const label of edgeLabels) expect(await screen.findByText(label)).toBeTruthy();
  });

  it('renders one collapse panel per Host in ClientQrModal', async () => {
    serveTunnelConfigs(edgeConfigs);
    renderWithProviders(
      <MemoryRouter initialEntries={['/clients']}>
        <ClientQrModal
          open
          client={client('WG-CLIENT', [201])}
          inboundsById={{ 201: usWgInbound }}
          onOpenChange={() => {}}
        />
      </MemoryRouter>,
    );

    for (const label of edgeLabels) expect(await screen.findByText(label)).toBeTruthy();
  });

  it('builds the TUIC Clash config only from Hosts the Clash subscription serves', () => {
    const tuicInbound = { id: 301, remark: 'tuic', protocol: 'tuic', port: 8443 } as InboundOption;
    const tuicClient = {
      id: 'c4',
      email: 'TUIC-CLIENT',
      uuid: 'e79b9107-1607-4e6c-a496-d8f99e4f0dc5',
      password: 'secret',
      inboundIds: [301],
    } as unknown as ClientRecord;
    const hosts: HostRecord[] = [
      { groupId: 'clash', inboundIds: [301], hosts: ['clash.example.com:443'] },
      {
        groupId: 'raw-only',
        inboundIds: [301],
        hosts: ['raw.example.com:443'],
        excludeFromSubTypes: ['clash'],
      },
    ];
    renderWithProviders(
      <MemoryRouter initialEntries={['/clients']}>
        <ClientQrModal
          open
          client={tuicClient}
          inboundsById={{ 301: tuicInbound }}
          hosts={hosts}
          onOpenChange={() => {}}
        />
      </MemoryRouter>,
    );

    expect(screen.getAllByText('TUIC config (Clash)')).toHaveLength(1);
    expect(screen.queryByText('raw.example.com:443')).toBeNull();
  });
});
