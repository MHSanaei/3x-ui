import { fireEvent, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import VirtualConnectionList from '@/components/clients/VirtualConnectionList';
import { FileManager } from '@/utils';
import type { VirtualConnection } from '@/schemas/virtualConnection';
import { renderWithProviders } from './test-utils';

const base: VirtualConnection = {
  inboundId: 29,
  protocol: 'openvpn',
  remark: 'Office VPN',
  tag: 'in-1194-openvpn',
  enable: true,
  server: 'vpn.example.com',
  port: 1194,
  transport: 'udp',
  username: 'alice@example.test',
  password: 's3cret-Pass',
  config: 'client\nremote vpn.example.com 1194\n',
  configFilename: 'openvpn-29.ovpn',
};

describe('VirtualConnectionList', () => {
  it('shows the OpenVPN credentials and downloads the server-built profile', () => {
    const download = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
    const copy = vi.fn();
    renderWithProviders(<VirtualConnectionList connections={[base]} onCopy={copy} />);

    expect(screen.getByText('vpn.example.com')).toBeTruthy();
    expect(screen.getByText('1194')).toBeTruthy();
    expect(screen.getByText('alice@example.test')).toBeTruthy();
    expect(screen.getByText('s3cret-Pass')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Download OpenVPN profile/i }));
    expect(download).toHaveBeenCalledWith(base.config, 'openvpn-29.ovpn');
    download.mockRestore();
  });

  it('shows the L2TP pre-shared key and marks a disabled inbound', () => {
    renderWithProviders(
      <VirtualConnectionList
        connections={[
          {
            ...base,
            inboundId: 30,
            protocol: 'l2tp',
            tag: 'in-1701-l2tp',
            remark: 'Home L2TP',
            port: 1701,
            transport: 'udp',
            psk: 'l2tp-secret',
            config: undefined,
            configFilename: undefined,
            enable: false,
          },
        ]}
        onCopy={vi.fn()}
      />,
    );

    expect(screen.getByText('Home L2TP')).toBeTruthy();
    expect(screen.getByText('l2tp-secret')).toBeTruthy();
    expect(screen.getByText('Inbound disabled')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Download OpenVPN profile/i })).toBeNull();
  });

  it('shows the IKEv2 server identity and CA download without a PSK', () => {
    const download = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
    renderWithProviders(
      <VirtualConnectionList
        connections={[
          {
            ...base,
            inboundId: 32,
            protocol: 'ikev2',
            tag: 'in-500-ikev2',
            remark: 'Phone IKEv2',
            port: 500,
            transport: 'udp',
            psk: undefined,
            serverIdentity: 'vpn.example.test',
            ca: '-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----',
            config: undefined,
            configFilename: undefined,
          },
        ]}
        onCopy={vi.fn()}
      />,
    );

    expect(screen.getByText('vpn.example.test')).toBeTruthy();
    expect(screen.queryByText('Pre-shared key')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: /Download CA certificate/i }));
    expect(download).toHaveBeenCalledWith(
      expect.stringContaining('BEGIN CERTIFICATE'),
      'ca-32.crt',
    );
    download.mockRestore();
  });

  it('offers the AnyConnect CA certificate download', () => {
    const download = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
    renderWithProviders(
      <VirtualConnectionList
        connections={[
          {
            ...base,
            inboundId: 31,
            protocol: 'anyconnect',
            tag: 'in-4443-anyconnect',
            port: 4443,
            transport: 'tcp+udp',
            psk: undefined,
            ca: '-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----',
            config: undefined,
            configFilename: undefined,
          },
        ]}
        onCopy={vi.fn()}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /Download CA certificate/i }));
    expect(download).toHaveBeenCalledWith(
      expect.stringContaining('BEGIN CERTIFICATE'),
      'ca-31.pem',
    );
    download.mockRestore();
  });
});
