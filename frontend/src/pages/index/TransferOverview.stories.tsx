import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, within } from 'storybook/test';

import TransferOverview from './TransferOverview';
import './IndexPage.css';

const meta = {
  title: 'Monitoring/Transfer overview',
  component: TransferOverview,
  tags: ['autodocs'],
  decorators: [
    (Story) => (
      <div className="index-page">
        <Story />
      </div>
    ),
  ],
} satisfies Meta<typeof TransferOverview>;

export default meta;
type Story = StoryObj<typeof meta>;

function outbound(tag: string, status: string) {
  return {
    tag,
    managedByNode: false,
    trafficCheckInterval: 300,
    trafficFailureThreshold: 10,
    trafficCheck: {
      tag,
      status,
      failures: status === 'failed' ? 10 : 0,
      lastCheck: 1750000000,
      lastSuccess: 1749990000,
    },
  };
}

export const Mixed: Story = {
  args: {
    nodes: [
      {
        id: 1,
        enable: true,
        status: 'online',
        trafficProbeTag: 'east',
        ...outbound('east', 'healthy'),
      },
      {
        id: 2,
        enable: true,
        status: 'online',
        trafficProbeTag: 'west',
        ...outbound('west', 'failed'),
      },
      {
        id: 3,
        enable: true,
        status: 'offline',
        trafficProbeTag: 'north',
        trafficCheckInterval: 300,
      },
      { id: 4, enable: true, status: 'online' },
    ],
    outbounds: [
      { ...outbound('east', 'healthy'), managedByNode: true },
      { ...outbound('west', 'failed'), managedByNode: true },
      { ...outbound('north', 'unknown'), managedByNode: true },
      outbound('relay', 'healthy'),
      outbound('edge', 'pending'),
      {
        tag: 'standby',
        managedByNode: false,
        trafficCheckInterval: 0,
        trafficFailureThreshold: 10,
      },
    ],
  },
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    const nodes = within(canvas.getByRole('region', { name: 'Nodes' }));
    const outbounds = within(canvas.getByRole('region', { name: 'Outbounds' }));
    await expect(nodes.getByText('3 / 4')).toBeVisible();
    await expect(nodes.getByText('1 / 3')).toBeVisible();
    await expect(outbounds.getByText('5 / 6')).toBeVisible();
    await expect(outbounds.getByText('2 / 5')).toBeVisible();
  },
};

export const Narrow: Story = {
  args: Mixed.args,
  decorators: [
    (Story) => (
      <div style={{ width: 296 }}>
        <Story />
      </div>
    ),
  ],
  play: async ({ canvasElement }) => {
    const [nodes, outbounds] = within(canvasElement).getAllByRole('region');
    await expect(outbounds.getBoundingClientRect().top).toBeGreaterThan(
      nodes.getBoundingClientRect().bottom,
    );
    for (const card of [nodes, outbounds]) {
      await expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth);
    }
  },
};
