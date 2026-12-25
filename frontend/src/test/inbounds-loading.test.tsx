import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { expect, it, vi } from 'vitest';

import { keys } from '@/api/queryKeys';
import InboundsPage from '@/pages/inbounds/InboundsPage';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/hooks/useWebSocket', () => ({ useWebSocket: () => {} }));

const inbound = {
  id: 7,
  remark: 'Edge',
  enable: true,
  port: 7000,
  protocol: 'socks',
  tag: 'inbound-7000',
  listen: '',
  subSortIndex: 0,
  trafficReset: 'never',
  trafficResetDay: 0,
  lastTrafficResetTime: 0,
  excludeFromSub: false,
  shareAddrStrategy: 'node',
  shareAddr: '',
  network: 'tcp',
  security: 'none',
  udpSupported: false,
  nodeId: null,
  originNodeGuid: '',
  up: 0,
  down: 0,
  total: 0,
  expiryTime: 0,
  counts: { total: 0, active: 0, disabled: 0, depleted: 0, expiring: 0 },
  online: null,
  onlineAttribution: 'unsupported' as const,
};
const listUrl = '/panel/api/inbounds/summary';

function deferredList() {
  let resolve!: (value: Msg) => void;
  const promise = new Promise<Msg>((next) => {
    resolve = next;
  });
  return { promise, resolve };
}

function renderInbounds(loadList: () => Promise<Msg>, warm = false) {
  const queryClient = makeTestQueryClient();
  queryClient.setQueryDefaults(keys.inbounds.summary(), { staleTime: Infinity });
  if (warm) queryClient.setQueryData(keys.inbounds.summary(), [inbound]);
  const pending = new Promise<Msg>(() => {});
  vi.mocked(HttpUtil.get).mockImplementation(async (url) =>
    url === listUrl ? loadList() : pending,
  );
  vi.mocked(HttpUtil.post).mockImplementation(() => pending);

  const { container } = renderWithProviders(
    <MemoryRouter>
      <InboundsPage summaryMode />
    </MemoryRouter>,
    { queryClient },
  );
  return {
    queryClient,
    spacer: () => container.querySelector('#content-layout .loading-spacer'),
    spinner: () => container.querySelector('#content-layout .ant-spin-lg.ant-spin-spinning'),
  };
}

it('uses Slim for the production route pending Summary qualification', async () => {
  const queryClient = makeTestQueryClient();
  const pending = new Promise<Msg>(() => {});
  const get = vi
    .mocked(HttpUtil.get)
    .mockImplementation(async (url) =>
      url === '/panel/api/inbounds/list/slim'
        ? new Msg(true, '', [{ ...inbound, settings: {}, streamSettings: {} }])
        : pending,
    );
  vi.mocked(HttpUtil.post).mockImplementation(() => pending);
  renderWithProviders(
    <MemoryRouter>
      <InboundsPage />
    </MemoryRouter>,
    { queryClient },
  );
  expect(await screen.findByRole('row', { name: /Edge/ })).toBeTruthy();
  expect(get.mock.calls.some(([url]) => url === listUrl)).toBe(false);
});

it.each([false, true])(
  'delays the cold loader and renders with optional queries pending (fast: %s)',
  async (fast) => {
    vi.useFakeTimers();
    try {
      const request = deferredList();
      const { spacer, spinner } = renderInbounds(() => request.promise);
      await act(() => vi.advanceTimersByTimeAsync(fast ? 100 : 199));
      expect(spacer()?.innerHTML).toBe('');
      expect(spinner()).toBeNull();

      if (!fast) {
        await act(() => vi.advanceTimersByTimeAsync(1));
        expect(spinner()?.getAttribute('aria-live')).toBe('off');
        expect(spinner()?.textContent).toBe('Loading...');
      }

      await act(async () => request.resolve(new Msg(true, '', [inbound])));
      await act(() => vi.advanceTimersByTimeAsync(1));
      expect(screen.getByRole('row', { name: /Edge/ })).toBeTruthy();
      await act(() => vi.advanceTimersByTimeAsync(201));
      expect(spacer()).toBeNull();
      expect(spinner()).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  },
);

it('keeps cached rows visible throughout a background refresh', async () => {
  vi.useFakeTimers();
  try {
    const request = deferredList();
    const fetchList = vi.fn(() => request.promise);
    const { queryClient, spinner, spacer } = renderInbounds(fetchList, true);
    expect(screen.getByRole('row', { name: /Edge/ })).toBeTruthy();
    expect(fetchList).not.toHaveBeenCalled();

    await act(async () => {
      void queryClient.invalidateQueries({ queryKey: keys.inbounds.summary() });
      await vi.advanceTimersByTimeAsync(250);
    });
    expect(fetchList).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('row', { name: /Edge/ })).toBeTruthy();
    expect(spinner()).toBeNull();
    expect(spacer()).toBeNull();

    await act(async () => request.resolve(new Msg(true, '', [inbound])));
  } finally {
    vi.useRealTimers();
  }
});

it('clears the cold loader when the required list fails and retries the list', async () => {
  const fetchList = vi
    .fn<() => Promise<Msg>>()
    .mockResolvedValueOnce(new Msg(false, 'Required list unavailable'))
    .mockResolvedValueOnce(new Msg(true, '', [inbound]));
  const { spinner, spacer } = renderInbounds(fetchList);
  expect(await screen.findByText('Required list unavailable')).toBeTruthy();
  expect(spinner()).toBeNull();
  expect(spacer()).toBeNull();

  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await screen.findByRole('row', { name: /Edge/ })).toBeTruthy();
  expect(fetchList).toHaveBeenCalledTimes(2);
});

it('updates the enable switch immediately after the mutation succeeds', async () => {
  const fetchList = vi.fn(async () => new Msg(true, '', [{ ...inbound, enable: false }]));
  renderInbounds(fetchList, true);
  const toggle = () => within(screen.getByRole('row', { name: /Edge/ })).getByRole('switch');
  const post = vi.mocked(HttpUtil.post).mockResolvedValue(new Msg(true));
  expect(toggle().getAttribute('aria-checked')).toBe('true');

  fireEvent.click(toggle());
  await waitFor(() => expect(toggle().getAttribute('aria-checked')).toBe('false'));

  expect(post).toHaveBeenCalledWith('/panel/api/inbounds/setEnable/7', expect.any(FormData));
  expect(fetchList).toHaveBeenCalledTimes(1);
});
