import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, within } from 'storybook/test';

import PagedInboundInfoModal from './PagedInboundInfoModal';
import type { DBInbound } from '@/models/dbinbound';

const serverKey = 'AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=';
const peerKey = 'AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=';
const totalPeers = 50_000;
const requests: string[] = [];
const identity = (inbound: DBInbound) => inbound;

function Fixture({ protocol }: { protocol: string }) {
  const [query] = useState(() => new QueryClient());
  return (
    <QueryClientProvider client={query}>
      <PagedInboundInfoModal
        inboundID={7}
        open
        onClose={() => {}}
        nodeAddress={protocol === 'wireguard' ? 'wg.node.example.test' : 'awg.node.example.test'}
        projectInbound={identity}
      />
    </QueryClientProvider>
  );
}

function fakePages(protocol: string) {
  requests.length = 0;
  const original = window.fetch;
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, window.location.href);
    if (url.pathname === '/panel/api/setting/defaultSettings') {
      return Promise.resolve(
        Response.json({ success: true, msg: '', obj: { datepicker: 'gregorian' } }),
      );
    }
    if (!url.pathname.startsWith('/panel/api/inbounds/')) return original(input, init);
    requests.push(url.pathname + url.search);
    if (url.pathname !== '/panel/api/inbounds/7/info')
      return Promise.resolve(new Response(null, { status: 404 }));
    const peerOffset = (Number(url.searchParams.get('page')) - 1) * 50;
    return Promise.resolve(
      Response.json({
        success: true,
        msg: '',
        obj: {
          inbound: {
            id: 7,
            protocol,
            port: 51820,
            listen: '',
            remark: 'fleet',
            settings: {
              secretKey: serverKey,
              server: { publicKey: serverKey },
              clients: Array.from({ length: 50 }, (_, index) => {
                const n = index + peerOffset + 1;
                return {
                  email: `client-${n}@example.test`,
                  allowedIPs: [`10.8.${Math.floor((n - 1) / 254)}.${((n - 1) % 254) + 1}/32`],
                  publicKey: serverKey,
                  privateKey: peerKey,
                };
              }),
            },
          },
          totalPeers,
          peerOffset,
        },
      }),
    );
  };
  return () => {
    window.fetch = original;
  };
}

const meta = {
  title: 'Pages/Inbounds/Bounded inbound information',
  component: Fixture,
  parameters: { a11y: { context: '.ant-modal' } },
} satisfies Meta<typeof Fixture>;
export default meta;
type Story = StoryObj<typeof meta>;

const play: NonNullable<Story['play']> = async ({ userEvent, args }) => {
  const screen = within(document.body);
  const el = await screen.findByRole('dialog');
  const dialog = within(el);
  await dialog.findByText('Peer 1 link');
  await expect(el.querySelectorAll('.link-panel').length).toBe(100);
  await expect(el.textContent).toContain(
    `${args.protocol === 'wireguard' ? 'wg' : 'awg'}.node.example.test:51820`,
  );
  await expect(dialog.queryByText('Peer 51 link')).toBeNull();
  const next = el.querySelector('.ant-pagination-next button');
  if (!(next instanceof HTMLButtonElement)) throw new Error('Next page control missing');
  await userEvent.click(next);
  await dialog.findByText('Peer 51 link');
  await expect(dialog.queryByText('Peer 1 link')).toBeNull();
  await expect(el.querySelectorAll('.link-panel').length).toBe(100);
  await expect(requests).toEqual([
    '/panel/api/inbounds/7/info?page=1',
    '/panel/api/inbounds/7/info?page=2',
  ]);
};

export const WireGuard: Story = {
  args: { protocol: 'wireguard' },
  beforeEach: () => fakePages('wireguard'),
  play,
};

export const AmneziaWG: Story = {
  args: { protocol: 'amneziawg' },
  beforeEach: () => fakePages('amneziawg'),
  play,
};
