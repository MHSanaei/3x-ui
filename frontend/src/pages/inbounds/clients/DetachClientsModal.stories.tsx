import { useEffect } from 'react';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { message } from 'antd';
import { expect, waitFor, within } from 'storybook/test';
import { DBInbound } from '@/models/dbinbound';
import { HttpUtil, Msg } from '@/utils';
import { setMessageInstance } from '@/utils/messageBus';
import DetachClientsModal from './DetachClientsModal';

function Fixture({ population }: { population: number }) {
  // Mounted as on the page: antd's static fallback would carry this story's toast into the next one.
  const [messages, holder] = message.useMessage();
  useEffect(() => setMessageInstance(messages), [messages]);
  const source = new DBInbound({
    id: population,
    tag: 'large-inbound',
    protocol: 'vless',
    settings: JSON.stringify({
      clients: Array.from({ length: population }, (_, i) => ({
        email: 'client-' + (i + 1) + '@test',
      })),
    }),
  });
  return (
    <>
      {holder}
      <DetachClientsModal open source={source} onClose={() => {}} />
    </>
  );
}

const meta = { title: 'Inbounds/Detach Clients', component: Fixture } satisfies Meta<
  typeof Fixture
>;
export default meta;
type Story = StoryObj<typeof meta>;

function largeInbound(population: number): Story {
  let submitted: unknown;
  let openedAt = 0;
  let longTasks: number[] = [];
  return {
    args: { population },
    beforeEach: () => {
      const { get, post } = HttpUtil;
      submitted = undefined;
      openedAt = performance.now();
      longTasks = [];
      const observer = new PerformanceObserver((list) => {
        for (const task of list.getEntries()) longTasks.push(task.duration);
      });
      if (PerformanceObserver.supportedEntryTypes.includes('longtask')) {
        observer.observe({ entryTypes: ['longtask'] });
      }
      HttpUtil.get = async <T,>(url: string, params?: unknown) => {
        if (url.endsWith('/fixture-job')) {
          return new Msg<T>(true, '', {
            running: false,
            processed: population - 1,
            total: population - 1,
            result: { detached: population - 1, skipped: 0, errors: 0 },
          } as T);
        }
        const { page, search, scopeToken } = params as {
          page: number;
          search: string;
          scopeToken?: string;
        };
        const ids =
          search === 'client-101@test'
            ? [101]
            : Array.from({ length: 100 }, (_, i) => (page - 1) * 100 + i + 1);
        return new Msg<T>(true, '', {
          items: ids.map((id) => ({
            id,
            email: 'client-' + id + '@test',
            enable: true,
            inScope: Boolean(scopeToken),
          })),
          total: search ? 1 : population,
          attached: population,
        } as T);
      };
      HttpUtil.post = async <T,>(url: string, payload?: unknown) => {
        if (url.endsWith('/freeze')) {
          return new Msg<T>(true, '', { scopeToken: 'fixture-scope', total: population } as T);
        }
        submitted = payload;
        return new Msg<T>(true, '', { jobId: 'fixture-job' } as T);
      };
      return () => {
        observer.disconnect();
        HttpUtil.get = get;
        HttpUtil.post = post;
      };
    },
    play: async ({ canvasElement, userEvent }) => {
      const screen = within(canvasElement.ownerDocument.body);
      const first = await screen.findByRole('checkbox', { name: 'client-1@test' });
      const openMs = performance.now() - openedAt;
      const dialog = await screen.findByRole('dialog');
      const rendered = dialog.querySelectorAll('[data-row-key]').length;
      await expect(rendered).toBeGreaterThan(0);
      await expect(rendered).toBeLessThanOrEqual(100);
      const toggleStart = performance.now();
      await userEvent.click(first);
      await expect(first).toBeChecked();
      const toggleMs = performance.now() - toggleStart;
      await userEvent.click(screen.getByRole('button', { name: 'Select this page' }));
      // The modal's zoom-in starts at opacity 0, so an instant check races its first frame.
      await waitFor(() => expect(screen.getByText('100 selected')).toBeVisible());

      await userEvent.click(screen.getByText('2', { exact: true }));
      await screen.findByRole('checkbox', { name: 'client-101@test' });
      await userEvent.click(screen.getByRole('button', { name: 'Select all attached clients' }));
      const row = () => screen.getByRole('checkbox', { name: 'client-101@test' });
      await waitFor(() => expect(row()).toBeChecked());
      await userEvent.click(row());

      const searchStart = performance.now();
      await userEvent.type(screen.getByRole('searchbox', { name: 'Search' }), 'client-101@test');
      await waitFor(() => expect(row()).not.toBeChecked());
      const searchMs = performance.now() - searchStart;
      await userEvent.click(screen.getByRole('button', { name: 'Detach Clients' }));
      await waitFor(() =>
        expect(submitted).toEqual({
          requestId: expect.any(String),
          inboundIds: [population],
          selection: { mode: 'allMatching', scopeToken: 'fixture-scope', excludedClientIds: [101] },
        }),
      );
      // The finished job re-enables the controls; a scan during their color transition reads a contrast in between.
      await screen.findByText(/^Detached/);
      const settling = () =>
        canvasElement.ownerDocument
          .getAnimations()
          .filter((animation) => animation.effect?.getTiming().iterations !== Infinity);
      await waitFor(() => expect(settling()).toHaveLength(0));
      console.info('Detach picker', {
        population,
        rendered,
        openMs,
        toggleMs,
        searchMs,
        longestTaskMs: Math.max(0, ...longTasks),
      });
    },
  };
}

export const Thousand = largeInbound(1_000);
export const TenThousand = largeInbound(10_000);
export const FiftyThousand = largeInbound(50_000);
