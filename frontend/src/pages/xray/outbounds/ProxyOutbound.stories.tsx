import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, userEvent, waitFor, within } from 'storybook/test';

import { ThemeProvider } from '@/hooks/useTheme';
import { HttpUtil, Msg } from '@/utils';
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

// What the server's parser (link.ParseProxyLink) returns for the link the story types.
const serverReply = {
  socks5: { protocol: 'socks', targetStrategy: 'ForceIP' },
  socks5h: { protocol: 'socks', targetStrategy: 'AsIs' },
  http: { protocol: 'http' },
};

function importProxy(scheme: 'socks5' | 'socks5h' | 'http'): StoryObj<typeof meta> {
  const requests: unknown[] = [];
  return {
    beforeEach: () => {
      const { post } = HttpUtil;
      requests.length = 0;
      HttpUtil.post = async <T,>(url: string, payload?: unknown) => {
        if (url !== '/panel/api/xray/parseOutboundLink') return new Msg<T>(true);
        requests.push(payload);
        return new Msg<T>(true, '', {
          ...serverReply[scheme],
          tag: 'Office',
          settings: {
            servers: [
              {
                address: 'proxy.example.com',
                port: 8080,
                users: [{ user: 'alice', pass: 'example@pass' }],
              },
            ],
          },
        } as T);
      };
      return () => {
        HttpUtil.post = post;
      };
    },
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
      await expect(requests).toEqual([
        {
          link: scheme + '://alice:example%40pass@proxy.example.com:8080#Office',
          includeProxy: 'true',
        },
      ]);
      await expect(args.onConfirm).not.toHaveBeenCalled();
    },
  };
}

export const Socks5 = importProxy('socks5');
export const Socks5h = importProxy('socks5h');
export const Http = importProxy('http');
