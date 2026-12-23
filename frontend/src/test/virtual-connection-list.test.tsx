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
        onCopy={vi.fn()}
      />,
    );

    expect(screen.getByText('Home OpenVPN')).toBeTruthy();
    expect(screen.getByText('Inbound disabled')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Download OpenVPN profile/i })).toBeNull();
  });
});
