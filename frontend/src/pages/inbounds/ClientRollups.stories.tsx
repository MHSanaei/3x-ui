import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect } from 'storybook/test';

import { keys } from '@/api/queryKeys';

import { useInbounds } from './useInbounds';

const meta = { title: 'Inbounds/Client rollup performance' } satisfies Meta;
export default meta;

function Rollups() {
  const { dbInbounds, clientCount, applyTrafficEvent } = useInbounds(false);
  const [input, setInput] = useState('');
  return (
    <>
      <label>
        Filter
        <input value={input} onChange={(event) => setInput(event.target.value)} />
      </label>
      <p role="status">
        {clientCount[30]
          ? 'Rollups ready'
          : dbInbounds.length
            ? 'Calculating rollups'
            : 'Waiting for inbounds'}
      </p>
      <button
        onClick={() =>
          applyTrafficEvent({
            onlineByGuid: { node: ['client-3999@example.test'] },
            activeInbounds: { node: ['in-30'] },
          })
        }
      >
        Apply online update
      </button>
      <div>Last inbound online: {clientCount[30]?.online.length ?? '…'}</div>
      <div>First inbound online: {clientCount[1]?.online.length ?? '…'}</div>
    </>
  );
}

function Fixture() {
  const [queryClient] = useState(() => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(keys.settings.defaults(), {});
    client.setQueryData(keys.inbounds.slim(), []);
    client.setQueryData(keys.clients.onlines(), []);
    client.setQueryData(keys.clients.onlinesByGuid(), {});
    client.setQueryData(keys.clients.activeInbounds(), {});
    client.setQueryData(keys.clients.lastOnline(), {});
    return client;
  });

  return (
    <QueryClientProvider client={queryClient}>
      <button
        onClick={() => {
          const clients = Array.from({ length: 4_000 }, (_, i) => ({
            email: 'client-' + i + '@example.test',
            enable: true,
            comment: 'shared client',
          }));
          const settings = JSON.stringify({ clients });
          queryClient.setQueryData(
            keys.inbounds.slim(),
            Array.from({ length: 30 }, (_, i) => ({
              id: i + 1,
              protocol: 'vless',
              enable: true,
              settings,
              originNodeGuid: 'node',
              tag: 'in-' + (i + 1),
              clientStats: clients.map(({ email }) => ({
                email,
                up: 1,
                down: 2,
                total: 0,
                expiryTime: 0,
                enable: true,
              })),
            })),
          );
        }}
      >
        Load 120,000 memberships
      </button>
      <Rollups />
    </QueryClientProvider>
  );
}

export const LargeDeployment: StoryObj<typeof meta> = {
  render: () => <Fixture />,
  play: async ({ canvas, userEvent }) => {
    const start = performance.now();
    await userEvent.click(canvas.getByRole('button', { name: 'Load 120,000 memberships' }));
    await userEvent.type(canvas.getByRole('textbox', { name: 'Filter' }), 'a');
    const responsiveAt = performance.now();
    await canvas.findByText('Rollups ready');
    const readyAt = performance.now();
    const updateAt = performance.now();
    await userEvent.click(canvas.getByRole('button', { name: 'Apply online update' }));
    await canvas.findByText('Last inbound online: 1');
    await expect(canvas.getByText('First inbound online: 0')).toBeVisible();
    await expect(canvas.getByRole('textbox', { name: 'Filter' })).toHaveValue('a');
    console.info('120,000 memberships (ms)', {
      input: Math.round(responsiveAt - start),
      initial: Math.round(readyAt - start),
      update: Math.round(performance.now() - updateAt),
    });
  },
};
