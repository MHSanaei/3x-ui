import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, waitFor, within } from 'storybook/test';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import ClientsPage from './ClientsPage';

const api = '/panel/api/clients';
const prefix = 'https://sub.example.test/plain/';
const clients = Array.from({ length: 11 }, (_, i) => ({
  id: i + 1,
  email: `client-${i + 1}@example.test`,
  subId: `s${i + 1}`,
  enable: true,
}));
let copied = '';
const lookedUp: string[][] = [];
const viewedPages: number[] = [];

function Fixture() {
  const [query] = useState(() => new QueryClient());
  return (
    <QueryClientProvider client={query}>
      <MemoryRouter initialEntries={['/panel/clients']}>
        <ThemeProvider>
          <ClientsPage />
        </ThemeProvider>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

function response(obj: unknown, success = true) {
  return Promise.resolve(Response.json({ success, msg: '', obj }));
}

const meta = {
  title: 'Pages/Clients/Selected subscription links',
  component: ClientsPage,
  render: () => <Fixture />,
} satisfies Meta<typeof ClientsPage>;
export default meta;
type Story = StoryObj<typeof meta>;

export const CrossPageExport: Story = {
  parameters: { a11y: { context: '.ant-modal' } },
  beforeEach: () => {
    const originalFetch = window.fetch;
    const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
    const originalFilters = localStorage.getItem('clientsFilterState');
    localStorage.removeItem('clientsFilterState');
    copied = '';
    lookedUp.length = 0;
    viewedPages.length = 0;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: async (value: string) => {
          copied = value;
        },
      },
    });
    window.fetch = (input, init) => {
      const url = new URL(input instanceof Request ? input.url : input, location.href);
      if (url.pathname === api + '/list/paged') {
        const page = Number(url.searchParams.get('page') ?? '1');
        const pageSize = Number(url.searchParams.get('pageSize') ?? '10');
        viewedPages.push(page);
        return response({
          items: clients.slice((page - 1) * pageSize, page * pageSize),
          total: clients.length,
          filtered: clients.length,
          page,
          pageSize,
        });
      }
      if (url.pathname === api + '/subLinks/lookup') {
        const { emails } = JSON.parse(String(init?.body)) as { emails: string[] };
        lookedUp.push(emails);
        return response(
          emails.flatMap((email) => {
            const client = clients.find((record) => record.email === email);
            if (!client || client.id === 2) return [];
            return [
              {
                email: client.email,
                id: client.id === 3 ? 99 : client.id,
                subId: client.id === 1 ? 'rotated' : client.subId,
              },
            ];
          }),
        );
      }
      if (url.pathname === '/panel/api/setting/defaultSettings') {
        return response({ subEnable: true, subURI: prefix, pageSize: 10 });
      }
      if (url.pathname === '/panel/api/setting/all') return response({});
      if (url.pathname === '/csrf-token') return response('story-token');
      if (url.pathname.startsWith('/panel/api/')) return response([]);
      return originalFetch(input, init);
    };
    return () => {
      window.fetch = originalFetch;
      if (originalFilters === null) localStorage.removeItem('clientsFilterState');
      else localStorage.setItem('clientsFilterState', originalFilters);
      if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard);
      else Reflect.deleteProperty(navigator, 'clipboard');
    };
  },
  play: async ({ canvasElement, userEvent }) => {
    const canvas = within(canvasElement);
    const screen = within(document.body);
    for (const id of [1, 2, 3]) {
      const row = await canvas.findByRole('row', { name: new RegExp(`client-${id}@example.test`) });
      await userEvent.click(within(row).getByRole('checkbox'));
    }
    await userEvent.click(within(canvas.getByTitle('2')).getByText('2'));
    await waitFor(() => expect(viewedPages).toContain(2));
    const last = await canvas.findByRole('row', { name: /client-11@example.test/ });
    await userEvent.click(within(last).getByRole('checkbox'));

    await userEvent.click(canvas.getByRole('button', { name: /^more$/i }));
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Sub links' }));
    const dialog = within(await screen.findByRole('dialog'));
    await waitFor(async () => {
      await expect(dialog.getByText(prefix + 'rotated')).toBeVisible();
      await expect(dialog.getByText(prefix + 's11')).toBeVisible();
    });
    await expect(dialog.queryByText(prefix + 's1')).not.toBeInTheDocument();
    await expect(dialog.queryByText(prefix + 's2')).not.toBeInTheDocument();
    await expect(dialog.queryByText(prefix + 's3')).not.toBeInTheDocument();
    await expect(dialog.getByText(/could not verify 2 selected client/i)).toBeVisible();
    await userEvent.click(dialog.getByRole('button', { name: 'Copy all' }));
    await waitFor(() => {
      expect(copied).toBe(
        `client-1@example.test\t${prefix}rotated\nclient-11@example.test\t${prefix}s11`,
      );
    });
    await expect(lookedUp.map((batch) => [...batch].sort())).toEqual([
      [1, 2, 3, 11].map((id) => clients[id - 1]!.email).sort(),
    ]);
  },
};
