import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, userEvent, within } from 'storybook/test';

import { ThemeProvider } from '@/hooks/useTheme';
import OutboundFormModal from './OutboundFormModal';

const meta = {
  title: 'Xray/SOCKS outbound',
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

export const ImportLink: StoryObj<typeof meta> = {
  play: async ({ canvasElement, args }) => {
    const dialog = within(await within(canvasElement.ownerDocument.body).findByRole('dialog'));
    await userEvent.click(dialog.getByRole('tab', { name: 'JSON' }));
    await userEvent.type(
      await dialog.findByPlaceholderText(/socks5:\/\//),
      'socks5://alice:example%40pass@proxy.example.com:8080#Office',
    );
    await userEvent.click(dialog.getByRole('button', { name: 'Import' }));
    await expect(await dialog.findByDisplayValue('proxy.example.com')).toBeVisible();
    for (const value of ['Office', '8080', 'alice', 'example@pass']) {
      await expect(dialog.getByDisplayValue(value)).toBeVisible();
    }
    await expect(args.onConfirm).not.toHaveBeenCalled();
  },
};
