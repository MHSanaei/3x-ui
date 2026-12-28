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

type StoryPlay = NonNullable<Story['play']>;

function logDialogs({ canvasElement, userEvent }: Parameters<StoryPlay>[0]) {
  const canvas = within(canvasElement);
  const screen = within(canvasElement.ownerDocument.body);

  async function open(button: string) {
    await userEvent.click(await canvas.findByRole('button', { name: button }));
    return screen.findByRole('dialog');
  }

  async function close(dialog: HTMLElement) {
    await userEvent.click(within(dialog).getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(dialog).not.toBeVisible());
  }

  return { open, close };
}

const verifyLogStyles: StoryPlay = async (context) => {
  const { globals, step } = context;
  const { open, close } = logDialogs(context);
  const mobile = globals.viewport.value === 'mobile390';
  expect(window.matchMedia('(max-width: 768px)').matches).toBe(mobile);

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

const logThemes = [
  {
    name: 'Light',
    divider: 'rgba(128, 128, 128, 0.18)',
    blocked: '#e04141',
    proxy: '#3c89e8',
    info: '#008771',
    warning: '#f37b24',
    unknown: '#595959',
  },
  {
    name: 'Dark',
    divider: 'rgba(255, 255, 255, 0.1)',
    blocked: '#ff7575',
    proxy: '#6aa6ee',
    info: '#4ed3a6',
    warning: '#ffb872',
    unknown: '#b5b5b5',
  },
  {
    name: 'Ultra Dark',
    divider: 'rgba(255, 255, 255, 0.12)',
    blocked: '#ff8a8a',
    proxy: '#7fb6f1',
    info: '#5fd9b0',
    warning: '#ffcc88',
    unknown: '#c4c4c4',
  },
];

function expectLogColors(element: Element, expected: Record<string, string>) {
  const style = getComputedStyle(element);
  for (const [key, color] of Object.entries(expected)) {
    const property = `--log-${key}`;
    expect(style.getPropertyValue(property).trim(), property).toBe(color);
  }
}

export const ThemeColors: Story = {
  globals: { ...Desktop.globals, theme: 'light' },
  // Story files run side by side and share one origin's localStorage, so the theme this story
  // cycles through is kept in a storage of its own instead of leaking into other stories.
  beforeEach: () => {
    const storage = new Map<string, string>([
      ['theme-mode', 'light'],
      ['dark-mode', 'false'],
      ['isUltraDarkThemeEnabled', 'false'],
      ['sidebar-pinned', 'true'],
    ]);
    const isolated: Storage = {
      get length() {
        return storage.size;
      },
      clear: () => storage.clear(),
      getItem: (key) => storage.get(key) ?? null,
      key: (index) => Array.from(storage.keys())[index] ?? null,
      removeItem: (key) => void storage.delete(key),
      setItem: (key, value) => void storage.set(key, String(value)),
    };
    Object.defineProperty(window, 'localStorage', { configurable: true, value: isolated });
    const root = document.documentElement;
    const colorScheme = root.style.colorScheme;
    const themeAttributes = ['data-theme', 'data-theme-animations'].map(
      (name) => [name, root.getAttribute(name)] as const,
    );
    const themeClasses = ['light', 'dark'].map(
      (name) => [name, document.body.classList.contains(name)] as const,
    );

    return () => {
      delete (window as { localStorage?: Storage }).localStorage;
      for (const [name, value] of themeAttributes) {
        if (value === null) root.removeAttribute(name);
        else root.setAttribute(name, value);
      }
      for (const [name, enabled] of themeClasses) document.body.classList.toggle(name, enabled);
      root.style.colorScheme = colorScheme;
    };
  },
  play: async (context) => {
    const { canvasElement, step, userEvent } = context;
    const { open, close } = logDialogs(context);
    const canvas = within(canvasElement);

    for (const [index, colors] of logThemes.entries()) {
      const { name, divider, blocked, proxy, info, warning, unknown } = colors;
      await step(`Check ${name} log colors`, async () => {
        const accessLogs = await open('Access Logs');
        await within(accessLogs).findByText(ACCESS_ADDRESS);
        expectLogColors(accessLogs.querySelector('.xraylog-table')!, { divider, blocked, proxy });
        await close(accessLogs);

        const panelLogs = await open('Logs');
        await within(panelLogs).findByText(/panel log fixture/);
        expectLogColors(panelLogs.querySelector('.panel-log')!, {
          divider,
          stamp: proxy,
          debug: proxy,
          info,
          notice: info,
          warning,
          error: blocked,
          unknown,
        });
        await close(panelLogs);
      });

      if (index < logThemes.length - 1) {
        await userEvent.click(canvas.getByRole('button', { name: `Theme: ${name}` }));
      }
    }
  },
};
