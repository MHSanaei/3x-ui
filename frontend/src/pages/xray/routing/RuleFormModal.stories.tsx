import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, waitFor, within } from 'storybook/test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useState } from 'react';
import type { ComponentProps, ReactNode } from 'react';
import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';

import { HttpUtil, Msg } from '@/utils';
import RuleFormModal from './RuleFormModal';

function QueryFixture({ children }: { children: ReactNode }) {
  const [client] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  return (
    <QueryClientProvider client={client}>
      <AntdRootConfig>
        <ThemeProvider>{children}</ThemeProvider>
      </AntdRootConfig>
    </QueryClientProvider>
  );
}

function RoutingRuleFixture(props: ComponentProps<typeof RuleFormModal>) {
  const [open, setOpen] = useState(props.open);
  return (
    <RuleFormModal
      {...props}
      open={open}
      onClose={() => {
        props.onClose();
        setOpen(false);
      }}
      onConfirm={(rule) => {
        props.onConfirm(rule);
        setOpen(false);
      }}
    />
  );
}

const meta = {
  title: 'Xray/Routing Rule',
  component: RuleFormModal,
  render: (args) => <RoutingRuleFixture {...args} />,
  decorators: [
    (Story) => (
      <QueryFixture>
        <Story />
      </QueryFixture>
    ),
  ],
  args: {
    open: true,
    rule: { user: ['existing@test'], outboundTag: 'direct' },
    inboundTags: [],
    outboundTags: ['direct'],
    balancerTags: [],
    onClose: fn(),
    onConfirm: fn(),
  },
} satisfies Meta<typeof RuleFormModal>;
export default meta;
type Story = StoryObj<typeof meta>;

function largeCatalog(size: number): Story {
  const requests: Array<{ path: string; search: string; count: number }> = [];
  const target = `client-${size}@test`;
  const legacyList = '/panel/api/clients/list';
  const suggestionsPath = '/panel/api/clients/userSuggestions';

  return {
    beforeEach: () => {
      requests.length = 0;
      const get = HttpUtil.get;
      const fixture = Array.from({ length: size }, (_, index) => `client-${index + 1}@test`);
      HttpUtil.get = async <T,>(path: string, params?: unknown) => {
        if (path === legacyList) {
          requests.push({ path, search: '', count: size });
          return new Msg<T>(true, '', fixture.map((email) => ({ email })) as T);
        }
        if (path === suggestionsPath) {
          const { search } = params as { search: string };
          const emails = fixture.filter((email) => email.includes(search)).slice(0, 50);
          requests.push({ path, search, count: emails.length });
          return new Msg<T>(true, '', { emails } as T);
        }
        return new Msg<T>(true, '', [] as T);
      };
      return () => {
        HttpUtil.get = get;
      };
    },
    play: async ({ args, canvasElement, userEvent }) => {
      const screen = within(canvasElement.ownerDocument.body);
      const dialog = await screen.findByRole('dialog');
      const picker = within(dialog).getByRole('combobox', { name: 'User' });
      await expect(requests).toEqual([]);
      await userEvent.click(picker);
      await waitFor(() =>
        expect(requests).toEqual([{ path: suggestionsPath, search: '', count: 50 }]),
      );

      const search = target.replace('client-', '');
      await userEvent.type(picker, search);
      const option = await screen.findByText(target, {
        selector: '.ant-select-item-option-content',
      });
      await userEvent.click(option);
      await userEvent.type(picker, 'manual@test,existing@test,');
      await expect(screen.getByRole('button', { name: 'Remove existing@test' })).toBeVisible();
      await expect(screen.getByRole('button', { name: `Remove ${target}` })).toBeVisible();
      await userEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
      await expect(args.onConfirm).toHaveBeenCalledWith(
        expect.objectContaining({
          user: ['existing@test', target, 'manual@test'],
          outboundTag: 'direct',
        }),
      );
      await expect(requests.filter(({ search }) => search)).toEqual([
        { path: suggestionsPath, search, count: 1 },
      ]);
      await expect(
        requests.every(({ path, count }) => path === suggestionsPath && count <= 50),
      ).toBe(true);
      await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    },
  };
}

export const Thousand = largeCatalog(1_000);
export const TenThousand = largeCatalog(10_000);
export const FiftyThousand = largeCatalog(50_000);
