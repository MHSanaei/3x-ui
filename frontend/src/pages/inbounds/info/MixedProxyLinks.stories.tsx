import { useState, type ReactNode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, userEvent, waitFor, within } from 'storybook/test';

import type { MixedProxyLinks } from '@/generated/zod';
import { setDatepicker } from '@/hooks/useDatepicker';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';
import InboundInfoModal from './InboundInfoModal';

// The modal reads the Mixed links through React Query.
function WithQueryClient({ children }: { children: ReactNode }) {
  const [client] = useState(() => new QueryClient());
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>;
}

const accounts = [
  { number: 1, user: 'alice', pass: 'example@pass' },
  { number: 2, user: 'bob', pass: 'second#pass' },
];

const served: MixedProxyLinks = {
  accounts,
  endpoints: ['edge.example.com:1080', 'proxy.example.com:8080'].map((address) => ({
    address,
    links: accounts.map(({ number, user, pass }) => {
      const authority = `${user}:${encodeURIComponent(pass)}@${address}`;
      return {
        account: number,
        socks5: `socks5://${authority}`,
        socks5h: `socks5h://${authority}`,
        http: `http://${authority}`,
        telegram: `https://t.me/socks?server=${address.split(':')[0]}`,
        plain: `${address}:${user}:${pass}`,
      };
    }),
  })),
};

const meta = {
  title: 'Inbounds/Mixed proxy links',
  component: InboundInfoModal,
  decorators: [
    (Story) => (
      <WithQueryClient>
        <Story />
      </WithQueryClient>
    ),
  ],
  beforeEach: () => {
    setDatepicker('gregorian');
    const { get } = HttpUtil;
    HttpUtil.get = async <T,>(url: string) =>
      new Msg<T>(url === '/panel/api/inbounds/7/mixedLinks', '', served as T);
    return () => {
      HttpUtil.get = get;
    };
  },
  args: {
    open: true,
    onClose: () => {},
    dbInbound: new DBInbound({
      id: 7,
      protocol: 'mixed',
      port: 1080,
      listen: '0.0.0.0',
      settings: {
        auth: 'password',
        udp: true,
        accounts: [
          { user: 'alice', pass: 'example@pass' },
          { user: 'bob', pass: 'second#pass' },
        ],
      },
    }),
  },
} satisfies Meta<typeof InboundInfoModal>;
export default meta;

export const Accounts: StoryObj<typeof meta> = {
  play: async ({ canvasElement }) => {
    const dialog = within(await within(canvasElement.ownerDocument.body).findByRole('dialog'));
    const selector = await dialog.findByRole('combobox', { name: 'Proxy endpoint' });
    await userEvent.selectOptions(selector, 'proxy.example.com:8080');
    await expect(dialog.queryByText(/alice|bob|pass$/)).toBeNull();
    await userEvent.click(dialog.getAllByRole('button', { name: 'Show credentials' })[0]);
    await waitFor(() => expect(dialog.getByText('alice:example@pass')).toBeVisible());
    await expect(dialog.queryByText(/bob/)).toBeNull();
    await userEvent.click(dialog.getByRole('button', { name: 'Hide credentials' }));
    await expect(dialog.queryByText(/alice/)).toBeNull();
    await userEvent.click(dialog.getByText('Proxy endpoint'));
  },
};
