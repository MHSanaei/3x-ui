import { useState } from 'react';
import type { Meta, StoryObj } from '@storybook/react-vite';

import { AllSetting } from '@/models/setting';
import { ClientTrafficRule } from './ClientTrafficRule';

const meta = {
  title: 'UI/Notifications/ClientTrafficRule',
  component: ClientTrafficRule,
  tags: ['autodocs'],
  parameters: {
    layout: 'padded',
    docs: {
      description: {
        component:
          'The limit of the client traffic alert, written as one translated sentence with its two numbers editable in place: megabytes and the minutes they are counted over. Every notifier shares the rule, so each notification tab renders the same two settings.',
      },
    },
  },
  argTypes: {
    allSetting: {
      description:
        'Panel settings snapshot; reads `clientTrafficAlertMB` and `clientTrafficAlertMinutes`.',
    },
    updateSetting: {
      description:
        'Called with a one-key settings patch when a number changes. An emptied field calls nothing.',
    },
  },
} satisfies Meta<typeof ClientTrafficRule>;

export default meta;

type Story = StoryObj<typeof meta>;

function Demo({ initial }: { initial: AllSetting }) {
  const [settings, setSettings] = useState(initial);
  return (
    <ClientTrafficRule
      allSetting={settings}
      updateSetting={(patch) => setSettings((prev) => new AllSetting({ ...prev, ...patch }))}
    />
  );
}

export const Default: Story = {
  args: { allSetting: new AllSetting(), updateSetting: () => undefined },
  render: (args) => <Demo initial={args.allSetting} />,
};

export const DayLongWindow: Story = {
  args: {
    allSetting: new AllSetting({ clientTrafficAlertMB: 51200, clientTrafficAlertMinutes: 1440 }),
    updateSetting: () => undefined,
  },
  render: (args) => <Demo initial={args.allSetting} />,
};
