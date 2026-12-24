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
  configFilename: 'Office VPN - alice@example.test.ovpn',
};

describe('VirtualConnectionList', () => {
  it('downloads the server-built profile without exposing connection details', () => {
    const download = vi.spyOn(FileManager, 'downloadTextFile').mockImplementation(() => {});
    renderWithProviders(<VirtualConnectionList connections={[base]} />);

    expect(screen.queryByText('vpn.example.com')).toBeNull();
    expect(screen.queryByText('1194')).toBeNull();
    expect(screen.queryByText('alice@example.test')).toBeNull();
    expect(screen.queryByText('s3cret-Pass')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /Download OpenVPN profile/i }));
    expect(download).toHaveBeenCalledWith(base.config, 'Office VPN - alice@example.test.ovpn');
    download.mockRestore();
  });

  it('marks a disabled inbound and hides the profile download', () => {
    renderWithProviders(
      <VirtualConnectionList
        connections={[
          {
            ...base,
            inboundId: 30,
            remark: 'Home OpenVPN',
            enable: false,
            config: undefined,
            configFilename: undefined,
          },
        ]}
      />,
    );

    expect(screen.getByText('Home OpenVPN')).toBeTruthy();
    expect(screen.getByText('Inbound disabled')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Download OpenVPN profile/i })).toBeNull();
  });
});
