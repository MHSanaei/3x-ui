import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, userEvent, waitFor, within } from 'storybook/test';

import { ThemeProvider } from '@/hooks/useTheme';
import OutboundFormModal from './OutboundFormModal';

const meta = {
  title: 'Xray/Proxy outbound import',
  component: OutboundFormModal,
  decorators: [
    (Story) => (
      <ThemeProvider>
        <Story />
      </ThemeProvider>
    ),
  ],
  args: {
    open: true,
    existingTags: [],
    onClose: fn(),
    onConfirm: fn(),
    outbound: null,
  },
} satisfies Meta<typeof OutboundFormModal>;
export default meta;

function importProxy(scheme: 'socks5' | 'socks5h' | 'http'): StoryObj<typeof meta> {
  return {
    play: async ({ canvasElement, args }) => {
      const dialog = within(await within(canvasElement.ownerDocument.body).findByRole('dialog'));
      await userEvent.click(dialog.getByRole('tab', { name: 'JSON' }));
      await userEvent.type(
        await dialog.findByPlaceholderText(/socks5h:/),
        scheme + '://alice:example%40pass@proxy.example.com:8080#Office',
      );
      await userEvent.click(dialog.getByRole('button', { name: 'Import' }));
      await waitFor(() => expect(dialog.getByDisplayValue('proxy.example.com')).toBeVisible());
      await expect(dialog.getByText(scheme === 'http' ? 'http' : 'socks')).toBeVisible();
      if (scheme === 'socks5') await expect(dialog.getByText('ForceIP')).toBeVisible();
      if (scheme === 'socks5h') await expect(dialog.getByText('AsIs')).toBeVisible();
      for (const value of ['Office', '8080', 'alice', 'example@pass']) {
        await expect(dialog.getByDisplayValue(value)).toBeVisible();
      }
      await expect(args.onConfirm).not.toHaveBeenCalled();
    },
  };
}

export const Socks5 = importProxy('socks5');
export const Socks5h = importProxy('socks5h');
export const Http = importProxy('http');
