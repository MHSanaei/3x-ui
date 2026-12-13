import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, waitFor, within } from 'storybook/test';
import { Button } from 'antd';
import { MemoryRouter } from 'react-router';

import { ThemeProvider } from '@/hooks/useTheme';
import AddClientsToGroupModal from '@/pages/inbounds/clients/AddClientsToGroupModal';
import GroupsPage from './GroupsPage';

const api = '/panel/api/clients';
const group = 'staff';
const groupCount = 10_000;
const requests: { path: string; query: URLSearchParams; body?: Record<string, unknown> }[] = [];
const exportedLinks = Array.from({ length: groupCount }, (_, index) => {
  const id = index + 1;
  return `client-${id}@example.test\thttps://sub.example.test/plain/s${id}`;
}).join('\n');
let copiedLinks = '';

function GroupFixture() {
  const [queryClient] = useState(() => new QueryClient());
  const [inboundOpen, setInboundOpen] = useState(false);
  return (
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={['/panel/groups']}>
        <ThemeProvider>
          <Button onClick={() => setInboundOpen(true)}>Group the source inbound</Button>
          <GroupsPage />
          <AddClientsToGroupModal
            open={inboundOpen}
            inboundId={7}
            count={groupCount}
            onClose={() => setInboundOpen(false)}
          />
        </ThemeProvider>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

function response(obj: unknown) {
  return Promise.resolve(Response.json({ success: true, msg: '', obj }));
}

const meta = {
  title: 'Pages/Groups/Client management',
  component: GroupsPage,
  render: () => <GroupFixture />,
} satisfies Meta<typeof GroupsPage>;

export default meta;
type Story = StoryObj<typeof meta>;

export const LargeGroup: Story = {
  parameters: { a11y: { context: '.ant-modal' } },
  beforeEach: () => {
    requests.length = 0;
    copiedLinks = '';
    const original = window.fetch;
    const clipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: async (value: string) => {
          copiedLinks = value;
        },
        write: async (items: ClipboardItem[]) => {
          copiedLinks = await (await items[0]!.getType('text/plain')).text();
        },
      },
    });
    window.fetch = (input, init) => {
      const url = new URL(input instanceof Request ? input.url : input, window.location.href);
      const path = url.pathname;
      const query = url.searchParams;
      const body =
        typeof init?.body === 'string' && init.body.startsWith('{')
          ? (JSON.parse(init.body) as Record<string, unknown>)
          : undefined;
      requests.push({ path, query, body });
      if (path === api + '/groups') {
        return response([
          {
            id: 1,
            name: group,
            clientCount: groupCount,
            hostGroupIds: [],
            trafficUsed: 0,
            up: 0,
            down: 0,
          },
        ]);
      }
      if (path === '/panel/api/setting/defaultSettings') {
        return response({ subEnable: true, subURI: 'https://sub.example.test/plain/' });
      }
      if (path === '/panel/api/setting/all') return response({});
      if (path === '/csrf-token') return response('story-token');
      if (path === api + '/groups/clientPage') {
        const mode = query.get('mode');
        const search = query.get('search');
        const total = search ? 1 : mode === 'add' ? 40_000 : groupCount;
        const maxId = mode === 'add' ? 50_000 : 10_000;
        if (query.get('freeze') === 'true') {
          return response({ items: [], total, scopeToken: `scope-${mode}-${search ?? ''}`, maxId });
        }
        const offset = (Number(query.get('page') ?? '1') - 1) * 100;
        const items = Array.from({ length: Math.min(100, total) }, (_, index) => {
          const id = search ? 10101 : (mode === 'add' ? groupCount : 0) + offset + index + 1;
          return {
            id,
            email: `client-${id}@example.test`,
            comment: '',
            group: mode === 'add' ? '' : group,
            enable: true,
            subId: `s${id}`,
            inScope: !query.get('scopeSearch') || id === 10101,
          };
        });
        return response({ items, total });
      }
      if (path === api + '/groups/subLinks/export') {
        return Promise.resolve(
          new Response(exportedLinks, { headers: { 'Content-Type': 'text/plain' } }),
        );
      }
      if (path === api + '/bulkAdjust') return response({ adjusted: groupCount });
      if (path === api + '/bulkDel') return response({ deleted: groupCount });
      if (path.endsWith('/bulkAdd') || path.endsWith('/bulkRemove'))
        return response({ affected: 1 });
      if (path.startsWith('/panel/api/')) return response([]);
      return original(input, init);
    };
    return () => {
      window.fetch = original;
      if (clipboard) Object.defineProperty(navigator, 'clipboard', clipboard);
      else Reflect.deleteProperty(navigator, 'clipboard');
    };
  },
  play: async ({ userEvent }) => {
    const screen = within(document.body);
    const open = async (label: RegExp) => {
      await userEvent.click((await screen.findAllByRole('button', { name: 'more' }))[0]!);
      await userEvent.click(await screen.findByRole('menuitem', { name: label }));
      return within(await screen.findByRole('dialog'));
    };
    const close = async (dialog: ReturnType<typeof within>, name = 'Cancel') => {
      await userEvent.click(dialog.getAllByRole('button', { name }).at(-1)!);
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    };
    const add = await open(/add clients…/i);
    await add.findByText('client-10001@example.test');
    await expect(add.getAllByRole('checkbox').length).toBeLessThan(101);
    await userEvent.click(add.getByRole('button', { name: 'Select this page' }));
    const nextPage = screen.getByRole('dialog').querySelector('.ant-pagination-next button');
    if (!(nextPage instanceof HTMLButtonElement)) {
      throw new Error(
        'Next page control missing: ' +
          screen.getByRole('dialog').querySelector('.ant-pagination')?.outerHTML,
      );
    }
    await userEvent.click(nextPage);
    await waitFor(() => {
      const loaded = requests
        .filter((request) => request.path.endsWith('/clientPage'))
        .map((request) => request.query.toString());
      expect(loaded).toContain('group=staff&mode=add&page=2&search=');
    });
    await add.findByText('client-10101@example.test');
    await expect(add.getByRole('status')).toHaveTextContent('100 of 40000 selected');
    const selectAll = add.getByRole('button', { name: /Select all matching clients/i });
    await userEvent.click(selectAll);
    await waitFor(() => expect(selectAll).toHaveAttribute('aria-pressed', 'true'));
    const checkbox = await add.findByRole('checkbox', { name: 'client-10101@example.test' });
    await waitFor(() => expect(checkbox).toBeChecked());
    await userEvent.click(checkbox);
    await userEvent.type(add.getByRole('searchbox'), '10101');
    await waitFor(() => expect(requests.some((r) => r.query.get('search') === '10101')).toBe(true));
    await userEvent.click(add.getByRole('button', { name: /^Add$/ }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await expect(requests.find((r) => r.path === api + '/groups/bulkAdd')?.body).toEqual({
      group,
      selection: {
        mode: 'allMatching',
        scopeToken: 'scope-add-',
        search: '',
        excludedClientIds: [10101],
      },
    });

    const remove = await open(/remove clients…/i);
    await remove.findByText('client-1@example.test');
    await expect(remove.getAllByRole('checkbox').length).toBeLessThan(101);
    await close(remove);

    const links = await open(/sub links/i);
    await links.findByText('https://sub.example.test/plain/s1');
    await expect(links.getAllByRole('row').length).toBeLessThanOrEqual(101);
    await expect(links.getByRole('link', { name: 'Download' })).toHaveAttribute(
      'href',
      api + '/groups/subLinks/export?group=staff',
    );
    await userEvent.click(links.getByRole('button', { name: /copy all/i }));
    await waitFor(() => expect(copiedLinks).toBe(exportedLinks));
    await close(links, 'Close');

    const adjust = await open(/adjust/i);
    await userEvent.type(adjust.getByLabelText('Add days'), '1');
    await userEvent.click(adjust.getByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await expect(requests.find((r) => r.path === api + '/bulkAdjust')?.body).toMatchObject({
      group,
      scopeToken: 'scope-remove-',
      addDays: 1,
    });
    const del = await open(/delete clients in group/i);
    await userEvent.click(del.getByRole('button', { name: /^Delete$/ }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await expect(requests.find((r) => r.path === api + '/bulkDel')?.body).toEqual({
      group,
      scopeToken: 'scope-remove-',
      keepTraffic: false,
    });

    await userEvent.click(screen.getByRole('button', { name: 'Group the source inbound' }));
    const inbound = within(await screen.findByRole('dialog'));
    await userEvent.type(inbound.getByRole('combobox'), group);
    await userEvent.click(inbound.getByRole('button', { name: /^Add$/ }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await expect(requests.filter((r) => r.path === api + '/groups/bulkAdd').at(-1)?.body).toEqual({
      inboundId: 7,
      group,
    });
    await expect(
      requests.some(
        (r) =>
          r.path === api + '/list' || r.path.endsWith('/emails') || Array.isArray(r.body?.emails),
      ),
    ).toBe(false);
    const picker = await open(/add clients…/i);
    await picker.findByRole('checkbox', { name: 'client-10001@example.test' });
  },
};
