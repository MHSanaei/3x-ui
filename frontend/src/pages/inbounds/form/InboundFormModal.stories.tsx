import { useState } from 'react';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, within, waitFor } from 'storybook/test';
import { Button } from 'antd';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { DBInbound } from '@/models/dbinbound';
import { ThemeProvider } from '@/hooks/useTheme';
import { setDatepicker } from '@/hooks/useDatepicker';

import InboundFormModal from './InboundFormModal';

const meta = {
  title: 'Inbounds/InboundFormModal',
  component: InboundFormModal,
  tags: ['autodocs'],
  beforeEach: () => {
    setDatepicker('gregorian');
  },
  args: {
    open: false,
    mode: 'add',
    dbInbound: null,
    dbInbounds: [],
    onClose: () => {},
    onSaved: () => {},
  },
  parameters: {
    docs: {
      description: {
        component:
          'The real inbound form. Exercise named options, keyboard navigation, validation and modal focus here; verify TalkBack/Chrome and NVDA separately before claiming screen-reader compatibility.',
      },
    },
  },
} satisfies Meta<typeof InboundFormModal>;

export default meta;
type Story = StoryObj<typeof meta>;

function InboundDemo({ edit = false, tsubasa = false }: { edit?: boolean; tsubasa?: boolean }) {
  const [open, setOpen] = useState(false);
  const [queryClient] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  const [inbound] = useState(
    () =>
      new DBInbound({
        id: 41,
        protocol: 'shadowsocks',
        enable: true,
        port: 14443,
        settings: {
          method: 'chacha20-ietf-poly1305',
          password: 'example-password',
          network: 'tcp,udp',
          clients: [],
        },
        streamSettings: { network: 'tcp', security: 'none', tcpSettings: {} },
      }),
  );
  return (
    <QueryClientProvider client={queryClient}>
      <AntdRootConfig>
        <ThemeProvider>
          <Button onClick={() => setOpen(true)}>{edit ? 'Edit inbound' : 'Add inbound'}</Button>
          <InboundFormModal
            open={open}
            mode={edit ? 'edit' : 'add'}
            dbInbound={edit ? inbound : null}
            dbInbounds={[]}
            availableNodes={[]}
            tsubasaAvailable={tsubasa}
            onClose={() => setOpen(false)}
            onSaved={() => {}}
          />
        </ThemeProvider>
      </AntdRootConfig>
    </QueryClientProvider>
  );
}

export const Create: Story = {
  render: () => <InboundDemo />,
};

export const SelectableOptions: Story = {
  ...Create,
  play: async ({ canvas, canvasElement, userEvent }) => {
    const page = within(canvasElement.ownerDocument.body);
    const opener = canvas.getByRole('button', { name: 'Add inbound' });
    await userEvent.click(opener);
    const dialog = await page.findByRole('dialog', { name: 'Add Inbound' });
    const protocol = within(dialog).getByRole('combobox', { name: 'Protocol' });
    await userEvent.selectOptions(
      protocol,
      within(protocol).getByRole('option', { name: 'shadowsocks' }),
    );
    await expect(protocol).toHaveDisplayValue('shadowsocks');
    await expect(protocol).toHaveFocus();
    await userEvent.click(within(dialog).getByRole('tab', { name: 'Protocol' }));
    const cipher = within(dialog).getByRole('combobox', { name: 'Encryption method' });
    await userEvent.selectOptions(
      cipher,
      within(cipher).getByRole('option', { name: 'chacha20-ietf-poly1305' }),
    );
    await userEvent.click(within(dialog).getByRole('tab', { name: 'Stream' }));
    const transport = within(dialog).getByRole('combobox', { name: 'Transmission' });
    await userEvent.selectOptions(
      transport,
      within(transport).getByRole('option', { name: 'WebSocket' }),
    );
    await expect(within(dialog).getByRole('textbox', { name: 'Path' })).toHaveValue('/');
    await userEvent.click(within(dialog).getAllByRole('button', { name: 'Close' })[0]);
    await waitFor(() => expect(opener).toHaveFocus());
  },
};

export const Edit: Story = {
  render: () => <InboundDemo edit />,
};

export const Tsubasa: Story = {
  render: () => <InboundDemo tsubasa />,
  play: async ({ canvas, canvasElement, userEvent }) => {
    await userEvent.click(canvas.getByRole('button', { name: 'Add inbound' }));
    const page = within(canvasElement.ownerDocument.body);
    const dialog = within(await page.findByRole('dialog', { name: 'Add Inbound' }));
    const protocol = dialog.getByRole('combobox', { name: 'Protocol' });
    await userEvent.selectOptions(protocol, 'tsubasa');
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'End port (optional)' }), '15331');
    await expect(dialog.getByRole('switch', { name: 'Enabled' })).not.toBeChecked();
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'Inbound cap (bytes)' }), '4096');
    await expect(dialog.queryByRole('tab', { name: 'Stream' })).toBeNull();
    await userEvent.click(dialog.getByRole('tab', { name: 'Protocol' }));
    await userEvent.click(dialog.getByRole('button', { name: 'Add Client' }));
    await userEvent.type(dialog.getByLabelText('Email'), 'alice@example.test');
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'Client cap (bytes)' }), '2048');
    await userEvent.type(dialog.getByPlaceholderText('10.253.0.2/32'), '10.253.0.2/32');
    await expect(dialog.getByDisplayValue('10.253.0.1/24')).toBeVisible();
    await expect(dialog.getByDisplayValue('10.253.0.2/32')).toBeVisible();
    await userEvent.type(
      dialog.getByLabelText('Private tunnel IPv6 (/64, optional)'),
      'fd12:3456:789a::1/64',
    );
    await userEvent.type(dialog.getByLabelText('Fixed IPv6 address'), 'fd12:3456:789a::2');
    await expect(dialog.getByDisplayValue('fd12:3456:789a::2')).toBeVisible();
    await userEvent.click(dialog.getByRole('button', { name: 'Advanced server options' }));
    await waitFor(() =>
      expect(dialog.getByRole('spinbutton', { name: 'UDP payload ceiling (bytes)' })).toBeVisible(),
    );
    await expect(dialog.getByRole('combobox', { name: 'Tail repair' })).toHaveDisplayValue(
      'Core default',
    );
    const gateway = dialog.getByRole('combobox', { name: 'Routed gateway' });
    await expect(gateway).toHaveDisplayValue('Core default');
    await userEvent.selectOptions(gateway, 'Disabled');
    await userEvent.selectOptions(
      dialog.getByRole('combobox', { name: 'Client-to-client access' }),
      'Enabled',
    );
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'Reorder hold (ms)' }), '100');
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'Reorder depth' }), '64');
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'TUN MTU (bytes)' }), '1380');
    const transport = dialog.getByRole('combobox', { name: 'Server transport' });
    await expect(transport).toHaveDisplayValue('UDP');
    await userEvent.selectOptions(transport, 'Auto (UDP / FakeTCP)');
    await userEvent.selectOptions(
      dialog.getByRole('combobox', { name: 'Share link mode' }),
      'QUIC',
    );
    await userEvent.type(
      dialog.getByLabelText('Operator-controlled hostname'),
      'operator.example.com',
    );
    await userEvent.type(dialog.getByLabelText('Pinned public IPv4'), '1.2.3.4');
    await userEvent.type(
      dialog.getByRole('textbox', { name: 'Alternate UDP endpoints (optional)' }),
      '5.6.7.8{Enter}[[2607:f8b0::1]:443',
    );
    const linkMode = dialog.getByRole('combobox', { name: 'Share link mode' });
    await userEvent.selectOptions(linkMode, 'TLS browser look (FakeTCP)');
    await expect(dialog.getByLabelText('Operator-controlled hostname')).toHaveValue(
      'operator.example.com',
    );
    await userEvent.selectOptions(linkMode, 'No outer obfuscation');
    await expect(dialog.queryByLabelText('Operator-controlled hostname')).toBeNull();
    await userEvent.click(dialog.getByRole('button', { name: 'Add carry configuration' }));
    await expect(dialog.getByRole('switch', { name: 'Enable carry listener' })).not.toBeChecked();
    await userEvent.type(dialog.getByRole('spinbutton', { name: 'Carry UDP port' }), '15332');
    await expect(dialog.getByLabelText('Carry password')).toHaveAttribute('type', 'password');
    await userEvent.click(dialog.getByRole('button', { name: 'Add relay profile' }));
    await expect(dialog.getByRole('switch', { name: 'Enable carried links' })).not.toBeChecked();
    await userEvent.type(dialog.getByLabelText('First relay endpoint'), 'relay.example.com:15300');
    await expect(dialog.getByLabelText('First-hop chain password')).toHaveAttribute(
      'type',
      'password',
    );
    await userEvent.click(dialog.getByRole('button', { name: 'Remove relay profile' }));
    await expect(dialog.queryByLabelText('First relay endpoint')).toBeNull();
  },
};
