import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { keys } from '@/api/queryKeys';
import { Msg } from '@/utils';
import NodeFormModal from './NodeFormModal';

const meta = {
  id: 'nodes-client-traffic-settings',
  title: 'Nodes/Transfer check settings',
  component: NodeFormModal,
  decorators: [
    (Story) => {
      const [client] = useState(() => {
        const cache = new QueryClient();
        cache.setQueryData(keys.xray.config(), {
          xraySetting: {
            outbounds: [{ tag: 'edge-v6', protocol: 'vless' }],
          },
        });
        return cache;
      });
      return (
        <QueryClientProvider client={client}>
          <Story />
        </QueryClientProvider>
      );
    },
  ],
} satisfies Meta<typeof NodeFormModal>;
export default meta;

export const Enabled: StoryObj<typeof meta> = {
  args: {
    open: true,
    mode: 'edit',
    node: {
      id: 1,
      name: 'Frankfurt',
      scheme: 'https',
      address: 'edge.example.test',
      port: 443,
      enable: true,
      hasApiToken: true,
      trafficCheckInterval: 300,
      trafficProbeTag: 'edge-v6',
      trafficFailureThreshold: 10,
    },
    testConnection: async () => new Msg(true, '', { status: 'online', latencyMs: 42 }),
    fetchFingerprint: async () => new Msg(false),
    fetchInbounds: async () => new Msg(true, '', []),
    save: async () => new Msg(true),
    onOpenChange: () => {},
  },
};
