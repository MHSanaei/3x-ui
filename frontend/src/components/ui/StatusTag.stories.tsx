import type { Meta, StoryObj } from '@storybook/react-vite';
import { Space, Tag } from 'antd';

// The a11y scan is the check: a status tag in a table or dialog is often hidden from it by an overlay.
const meta = {
  title: 'UI/Status Tag',
  component: Tag,
  render: () => (
    <Space>
      <Tag color="success">Enabled</Tag>
      <Tag color="processing">Checking</Tag>
      <Tag color="warning">Pending</Tag>
      <Tag color="error">Failed</Tag>
    </Space>
  ),
} satisfies Meta<typeof Tag>;
export default meta;
type Story = StoryObj<typeof meta>;

export const Light: Story = {};
