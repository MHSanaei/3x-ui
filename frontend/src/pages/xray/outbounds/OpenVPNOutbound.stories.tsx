import type { Meta, StoryObj } from '@storybook/react-vite';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, userEvent, waitFor, within } from 'storybook/test';

import OutboundFormModal from './OutboundFormModal';

const queryClient = new QueryClient();

const meta = {
  title: 'Xray/OpenVPN outbound',
  component: OutboundFormModal,
  decorators: [
    (Story) => (
      <QueryClientProvider client={queryClient}>
        <Story />
      </QueryClientProvider>
    ),
  ],
  args: {
    open: true,
    openvpnEnabled: true,
    existingTags: [],
    onClose: () => {},
    onConfirm: () => {},
    outbound: {
      tag: 'openvpn-de-01',
      protocol: 'openvpn',
      settings: {
        profile:
          'client\ndev tun\nproto udp\nremote vpn.example.test 1194\nremote-cert-tls server\nauth-user-pass\n',
        username: 'fixture',
        password: 'fixture-only',
      },
    },
  },
} satisfies Meta<typeof OutboundFormModal>;
export default meta;
type Story = StoryObj<typeof meta>;

export const Paste: Story = {};

export const FileImport: Story = {
  play: async ({ canvasElement }) => {
    const dialog = await within(canvasElement.ownerDocument.body).findByRole('dialog');
    await userEvent.click(within(dialog).getByText('Import .ovpn file'));
    await waitFor(() =>
      expect(within(dialog).getByText('Choose or drop an .ovpn file')).toBeVisible(),
    );
  },
};
