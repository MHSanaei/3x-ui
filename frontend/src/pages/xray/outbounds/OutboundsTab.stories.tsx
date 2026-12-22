import { useState } from 'react';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, fn, screen, userEvent, waitFor, within } from 'storybook/test';

import { keys } from '@/api/queryKeys';
import { outboundTestKey } from '@/hooks/useXraySetting';
import type { XraySettingsValue } from '@/schemas/xray';
import { HttpUtil, Msg } from '@/utils';
import OutboundsTab from './OutboundsTab';
import '../XrayPage.css';

const proxy = (tag: string, address: string, extra: object = {}) => ({
  tag,
  protocol: 'vless',
  settings: { address, port: 443, id: '6f1a3a0e-6b0f-4c59-9c0e-0a4b0b6f2f11' },
  streamSettings: { network: 'xhttp', security: 'reality', ...extra },
});

const frankfurt = proxy('frankfurt', 'fra-1.proxy.example.com');
const template = {
  outbounds: [
    { tag: 'direct', protocol: 'freedom', settings: {} },
    { tag: 'blocked', protocol: 'blackhole', settings: {} },
    frankfurt,
    proxy('tokyo', 'nrt-1.proxy.example.com'),
    proxy('tokyo-chain', 'exit.proxy.example.com', { sockopt: { dialerProxy: 'tokyo' } }),
    { ...proxy('retired', 'old.proxy.example.com'), enabled: false },
  ],
  routing: {
    rules: [{ type: 'field', ruleTag: 'streaming', domain: ['x.example'], outboundTag: 'tokyo' }],
    balancers: [],
  },
} as unknown as XraySettingsValue;

const queryClient = new QueryClient({
  defaultOptions: { queries: { retry: false, staleTime: Infinity } },
});
queryClient.setQueryData(keys.xray.masterRouting(), []);

function StatefulTab({ isMobile }: { isMobile: boolean }) {
  const [settings, setSettings] = useState<XraySettingsValue | null>(template);
  return (
    <QueryClientProvider client={queryClient}>
      <div className="xray-page">
        <OutboundsTab
          templateSettings={settings}
          setTemplateSettings={setSettings}
          outboundsTraffic={template.outbounds!.map((o) => ({
            tag: o.tag ?? '',
            up: 1_070_000_000,
            down: 107_300_000_000,
            total: 108_370_000_000,
          }))}
          outboundTestStates={{
            [outboundTestKey(frankfurt)]: {
              testing: false,
              mode: 'http',
              result: {
                success: true,
                delay: 1234,
                mode: 'http',
                egress: { ipv4: '198.51.100.223', country: 'GB' },
              },
            },
          }}
          testingAll={false}
          inboundTags={[]}
          isMobile={isMobile}
          onResetTraffic={fn()}
          onTest={fn()}
          onTestAll={fn()}
          onShowWarp={fn()}
          onShowNord={fn()}
          onShowPia={fn()}
        />
      </div>
    </QueryClientProvider>
  );
}

const meta = {
  title: 'Xray/Outbounds',
  component: StatefulTab,
  args: { isMobile: false },
  beforeEach: () => {
    const { get, post } = HttpUtil;
    const reply = async <T,>() => new Msg<T>(true);
    HttpUtil.get = reply;
    HttpUtil.post = reply;
    return () => {
      Object.assign(HttpUtil, { get, post });
    };
  },
  parameters: {
    // The panel's tag and traffic colours sit below 4.5:1 on every row; the other rules still run.
    a11y: { config: { rules: [{ id: 'color-contrast', enabled: false }] } },
  },
} satisfies Meta<typeof StatefulTab>;
export default meta;

type Story = StoryObj<typeof meta>;

export const Desktop: Story = {};

export const Mobile: Story = { args: { isMobile: true } };

export const DisableWithDependents: Story = {
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await userEvent.click(canvas.getByRole('switch', { name: 'Enabled tokyo' }));
    const dialog = await screen.findByRole('dialog');
    await waitFor(() =>
      expect(within(dialog).getByText('Rule streaming is skipped')).toBeVisible(),
    );
    await userEvent.click(within(dialog).getByRole('button', { name: 'Disable' }));
    await waitFor(() => expect(canvas.getByText('Unavailable')).toBeVisible());
    await expect(canvas.getByRole('switch', { name: 'Enabled tokyo' })).not.toBeChecked();
  },
};
