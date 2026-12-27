import { Layout } from 'antd';
import { MemoryRouter } from 'react-router';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, userEvent, within } from 'storybook/test';

import TransferOverview from './TransferOverview';
import './IndexPage.css';

const meta = {
  title: 'Monitoring/Transfer overview',
  component: TransferOverview,
  tags: ['autodocs'],
  decorators: [
    (Story) => (
      <Layout className="index-page">
        <MemoryRouter basename="/demo/panel" initialEntries={['/demo/panel/']}>
          <div className="ov-page">
            <div className="ov-details">
              <Story />
            </div>
          </div>
        </MemoryRouter>
      </Layout>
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
        name: 'Cedar',
        enable: true,
        status: 'online',
        trafficProbeTag: 'east',
        ...outbound('east', 'healthy'),
      },
      {
        id: 2,
        name: 'Birch',
        enable: true,
        status: 'online',
        trafficProbeTag: 'west',
        ...outbound('west', 'failed'),
      },
      {
        id: 3,
        name: 'Maple',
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
    await expect(nodes.getByRole('link')).toHaveAttribute('href', '/demo/panel/nodes');
    await expect(outbounds.getByRole('link')).toHaveAttribute('href', '/demo/panel/outbound');
    await expect(nodes.getByText('Online')).toHaveTextContent('Online 3');
    await expect(nodes.getByText('Transfer check')).toHaveTextContent('Transfer check 1 / 3');
    await expect(outbounds.getByText('Monitored')).toHaveTextContent('Monitored 5');
    await expect(outbounds.getByText('Passed')).toHaveTextContent('Passed 2');
    await expect(nodes.getByText('Maple').closest('li')).toHaveTextContent('Maple (Offline)');
    await expect(outbounds.getByText('edge').closest('li')).toHaveTextContent('edge (Retrying)');
    const more = outbounds.getByRole('button', { expanded: false });
    more.focus();
    await userEvent.keyboard('{Enter}');
    await expect(outbounds.getByText('north').closest('li')).toHaveTextContent('north (Unknown)');
    await userEvent.click(more);
    await expect(more).toHaveAttribute('aria-expanded', 'false');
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
    await userEvent.click(within(outbounds).getByRole('button', { expanded: false }));
    await expect(within(outbounds).getByText('north')).toBeVisible();
    for (const card of [nodes, outbounds]) {
      await expect(card.scrollWidth).toBeLessThanOrEqual(card.clientWidth);
    }
  },
};

export const LargeFleet: Story = {
  args: {
    outbounds: Array.from({ length: 128 }, (_, index) => outbound(`egress-${index}`, 'healthy')),
  },
  play: async ({ canvasElement }) => {
    const outbounds = within(canvasElement).getByRole('region', { name: 'Outbounds' });
    await expect(within(outbounds).getByText('Passed')).toHaveTextContent('Passed 128');
    await expect(within(outbounds).queryByRole('list')).not.toBeInTheDocument();
    await expect(outbounds.scrollWidth).toBeLessThanOrEqual(outbounds.clientWidth);
  },
};
