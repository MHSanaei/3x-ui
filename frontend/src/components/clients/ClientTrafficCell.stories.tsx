import type { Meta, StoryObj } from '@storybook/react-vite';
import { ConfigProvider } from 'antd';
import { expect } from 'storybook/test';

import { ThemeProvider } from '@/hooks/useTheme';

import ClientTrafficCell from './ClientTrafficCell';

const GiB = 1024 ** 3;

const meta = {
  title: 'Clients/ClientTrafficCell',
  component: ClientTrafficCell,
  tags: ['autodocs'],
  decorators: [
    (Story) => (
      <ThemeProvider>
        <Story />
      </ThemeProvider>
    ),
  ],
  parameters: {
    layout: 'padded',
    docs: {
      description: {
        component:
          'Traffic usage cell for the clients table: used bytes, a color-coded progress bar, and the quota (or an infinity icon for unlimited clients), with an upload/download/remaining breakdown in a hover popover.',
      },
    },
  },
  argTypes: {
    up: { description: 'Uploaded bytes counted against the client.' },
    down: { description: 'Downloaded bytes counted against the client.' },
    total: { description: 'Traffic quota in bytes; 0 or less renders as unlimited.' },
    enabled: { description: 'Grays the bar out when the client is disabled.' },
    trafficDiff: {
      description:
        'Headroom in bytes below the quota at which the bar shifts from green to orange.',
    },
    compact: { description: 'Smaller bar and tighter layout for dense table rows.' },
  },
} satisfies Meta<typeof ClientTrafficCell>;

export default meta;

type Story = StoryObj<typeof meta>;

export const Default: Story = {
  args: {
    up: 6 * GiB,
    down: 35 * GiB,
    total: 100 * GiB,
    trafficDiff: 5 * GiB,
  },
};

export const Unlimited: Story = {
  args: {
    up: 87 * GiB,
    down: 940 * GiB,
    total: 0,
  },
};

export const Depleted: Story = {
  args: {
    up: 9 * GiB,
    down: 42 * GiB,
    total: 50 * GiB,
    trafficDiff: 5 * GiB,
  },
};

export const DisabledCompact: Story = {
  args: {
    up: 2 * GiB,
    down: 11 * GiB,
    total: 40 * GiB,
    enabled: false,
    compact: true,
  },
};

function textRect(owner: HTMLElement, needle: string): DOMRect {
  const text = owner.firstChild as Text;
  const range = document.createRange();
  range.setStart(text, text.data.indexOf(needle));
  range.setEnd(text, text.data.indexOf(needle) + needle.length);
  return range.getBoundingClientRect();
}

// In a Persian or Arabic panel the bidi algorithm drew "41.00 GB" as "GB 41.00";
// the byte counts must keep their own left-to-right order inside the mirrored cell.
export const RightToLeft: Story = {
  args: {
    up: 6 * GiB,
    down: 35 * GiB,
    total: 100 * GiB,
    trafficDiff: 5 * GiB,
  },
  render: (args) => (
    <div dir="rtl">
      <ConfigProvider direction="rtl">
        <ClientTrafficCell {...args} />
      </ConfigProvider>
    </div>
  ),
  play: async ({ canvasElement }) => {
    const used = canvasElement.querySelector<HTMLElement>('.client-traffic-cell-used')!;
    const limit = canvasElement.querySelector<HTMLElement>('.client-traffic-cell-limit')!;
    await expect(used.getBoundingClientRect().left).toBeGreaterThan(
      limit.getBoundingClientRect().right,
    );
    await expect(textRect(used, '41.00').right).toBeLessThanOrEqual(textRect(used, 'GB').left);
    await expect(textRect(limit, '100.00').right).toBeLessThanOrEqual(textRect(limit, 'GB').left);
  },
};
