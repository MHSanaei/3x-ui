import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import IndexPage from './IndexPage';

const XRAY_VERSION = 'v26.1.0';
const ACCESS_ADDRESS = '192.0.2.10:50123';

function Fixture() {
  const [client] = useState(() => new QueryClient());
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/panel/']}>
        <ThemeProvider>
          <IndexPage />
        </ThemeProvider>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

function mockPanelApi() {
  const original = window.fetch;
  const responses: Record<string, unknown> = {
    '/csrf-token': 'story-token',
    '/panel/api/setting/defaultSettings': { accessLogEnable: true },
    '/panel/api/setting/all': {},
    '/panel/api/server/status': { xray: { state: 'running', version: XRAY_VERSION.slice(1) } },
    '/panel/api/server/getPanelUpdateInfo': { currentVersion: '3.0.0' },
    '/panel/api/server/getXrayVersion': [XRAY_VERSION],
  };
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, location.href);
    const path = url.pathname;
    let obj = responses[path];
    if (path.startsWith('/panel/api/server/xraylogs/')) {
      obj = [
        {
          DateTime: '2026-12-14T00:00:00Z',
          FromAddress: ACCESS_ADDRESS,
          ToAddress: 'example.test:443',
          Event: 0,
        },
      ];
    } else if (path.startsWith('/panel/api/server/logs/')) {
      obj = ['2026/12/14 00:00:00 INFO - panel log fixture'];
    }
    if (obj === undefined && !path.startsWith('/panel/api/')) return original(input, init);
    return Promise.resolve(Response.json({ success: true, msg: '', obj: obj ?? [] }));
  };
  return () => {
    window.fetch = original;
  };
}

const meta = {
  title: 'Pages/Overview/Access log stylesheet order',
  component: IndexPage,
  render: () => <Fixture />,
  parameters: {
    a11y: { disable: true },
    viewport: {
      options: {
        desktop1536: { name: 'Desktop 1536', styles: { width: '1536px', height: '864px' } },
        mobile390: { name: 'Mobile 390', styles: { width: '390px', height: '844px' } },
      },
    },
  },
  beforeEach: mockPanelApi,
} satisfies Meta<typeof IndexPage>;
export default meta;
type Story = StoryObj<typeof meta>;

const verifyLogStyles: NonNullable<Story['play']> = async ({
  canvasElement,
  globals,
  userEvent,
  step,
}) => {
  const canvas = within(canvasElement);
  const screen = within(canvasElement.ownerDocument.body);
  const mobile = globals.viewport.value === 'mobile390';
  expect(window.matchMedia('(max-width: 768px)').matches).toBe(mobile);

  async function open(button: string) {
    await userEvent.click(await canvas.findByRole('button', { name: button }));
    return screen.findByRole('dialog');
  }

  async function close(dialog: HTMLElement) {
    await userEvent.click(within(dialog).getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(dialog).not.toBeVisible());
  }

  async function accessLogStyles() {
    const dialog = await open('Access Logs');
    const content = within(dialog);
    await content.findByText(ACCESS_ADDRESS);
    const reload = getComputedStyle(content.getByRole('button', { name: 'Refresh' }));
    const container = dialog.querySelector('.log-container')!;
    const timestamp = container.querySelector('.log-time');
    const timeStyle = timestamp && getComputedStyle(timestamp);
    const styles = {
      marginLeft: reload.marginLeft,
      marginRight: reload.marginRight,
      whiteSpace: getComputedStyle(container).whiteSpace,
      timestamp: timeStyle && { display: timeStyle.display, gap: timeStyle.columnGap },
    };
    await close(dialog);
    return styles;
  }

  const baseline = await accessLogStyles();
  expect(baseline).toEqual({
    marginLeft: '10px',
    marginRight: '0px',
    whiteSpace: 'normal',
    timestamp: mobile ? { display: 'block', gap: 'normal' } : null,
  });

  await step('Open Panel Logs and compare the reopened Access Logs', async () => {
    const dialog = await open('Logs');
    await within(dialog).findByText(/panel log fixture/);
    await close(dialog);
    expect(await accessLogStyles()).toEqual(baseline);
  });

  await step('Open Version Modal and compare the reopened Access Logs', async () => {
    const dialog = await open(XRAY_VERSION);
    await within(dialog).findByText(XRAY_VERSION);
    await close(dialog);
    expect(await accessLogStyles()).toEqual(baseline);
  });
};

export const Desktop: Story = {
  globals: { viewport: { value: 'desktop1536', isRotated: false } },
  play: verifyLogStyles,
};

export const Mobile: Story = {
  globals: { viewport: { value: 'mobile390', isRotated: false } },
  play: verifyLogStyles,
};
