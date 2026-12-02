import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import IndexPage from '@/pages/index/IndexPage';
import { renderWithProviders } from './test-utils';

const { get, chart } = vi.hoisted(() => ({ get: vi.fn(), chart: vi.fn() }));

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/components/sponsor/SponsorSlot', () => ({ default: () => null }));
vi.mock('@/components/viz', async (importOriginal) => {
  const original = await importOriginal<typeof import('@/components/viz')>();
  return {
    ...original,
    Sparkline: ({ data, data2 }: { data: number[]; data2?: number[] }) => {
      chart(data, data2);
      return null;
    },
  };
});
vi.mock('@/api/queries/useStatusQuery', async () => {
  const { Status } = await import('@/models/status');
  const status = new Status({ cpu: 12, mem: { current: 10, total: 100 } });
  return { useStatusQuery: () => ({ status, fetched: true, fetchError: '', refresh: vi.fn() }) };
});
vi.mock('@/utils', async (importOriginal) => {
  const original = await importOriginal<typeof import('@/utils')>();
  return { ...original, HttpUtil: { get, post: vi.fn().mockResolvedValue({ success: false }) } };
});

const key = '3x-ui:overview-range:/test/';
const rangeControl = () => screen.getByRole('combobox', { name: 'Time range' });
const historyRequests = () =>
  get.mock.calls
    .map(([path]) => String(path))
    .filter((path) => /\/(overviewHistory|history)\//.test(path));

beforeEach(() => {
  vi.stubGlobal('X_UI_BASE_PATH', '/test/');
  window.localStorage.clear();
  get.mockReset();
  chart.mockClear();
  get.mockImplementation(async (path: string) => {
    if (path.includes('/overviewHistory/')) {
      const range = Number(path.split('/').at(-1));
      return {
        success: true,
        obj: Object.fromEntries(
          ['cpu', 'mem', 'swap', 'diskUsage', 'netUp', 'netDown', 'tcpCount', 'udpCount'].map(
            (metric, i) => [metric, [{ t: 1, v: range + i }]],
          ),
        ),
      };
    }
    return { success: true, obj: [] };
  });
});

afterEach(() => {
  window.localStorage.clear();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it('uses one action-bar selector to update all chart summaries and save the range', async () => {
  renderWithProviders(<IndexPage />);
  const control = rangeControl();
  const metrics = screen.getByRole('button', { name: 'Xray Metrics' });
  expect(metrics.closest('.ov-bar')?.contains(control)).toBe(true);

  fireEvent.mouseDown(control);
  fireEvent.click(await screen.findByRole('option', { name: '30m' }));
  await waitFor(() => expect(window.localStorage.getItem(key)).toBe('30'));
  expect(
    await within(screen.getByRole('group', { name: 'CPU' })).findAllByText('30%'),
  ).toHaveLength(2);
  expect(
    await within(screen.getByRole('group', { name: 'RAM' })).findAllByText('31%'),
  ).toHaveLength(2);
  expect(historyRequests()).toContain('/panel/api/server/overviewHistory/30');
  for (const value of [30, 31, 32, 33]) {
    expect(chart).toHaveBeenCalledWith([value], undefined);
  }
  expect(chart).toHaveBeenCalledWith([34], [35]);
  expect(chart).toHaveBeenCalledWith([36], [37]);
});

it.each([5, 30, 60, 360, 720])(
  'restores %im on mount without querying the default history window',
  async (range) => {
    window.localStorage.setItem(key, String(range));
    const first = renderWithProviders(<IndexPage />);
    await waitFor(() =>
      expect(historyRequests()).toEqual(['/panel/api/server/overviewHistory/' + range]),
    );
    first.unmount();
    get.mockClear();
    renderWithProviders(<IndexPage />);
    await waitFor(() =>
      expect(historyRequests()).toEqual(['/panel/api/server/overviewHistory/' + range]),
    );
  },
);

it.each([null, '2', '90', 'bad'])('uses the live range for %s', async (saved) => {
  if (saved !== null) window.localStorage.setItem(key, saved);
  window.localStorage.setItem('3x-ui:overview-range:/another-panel/', '720');
  renderWithProviders(<IndexPage />);
  expect(rangeControl()).toBeTruthy();
  await waitFor(() => expect(historyRequests()).toContain('/panel/api/server/history/cpu/2'));
  expect(historyRequests().some((path) => path.includes('/overviewHistory/'))).toBe(false);
});

it('renders even when storage is blocked', async () => {
  vi.spyOn(Storage.prototype, 'getItem').mockImplementation((name) => {
    if (name === key) throw new DOMException('Storage blocked', 'SecurityError');
    return null;
  });
  renderWithProviders(<IndexPage />);
  expect(rangeControl()).toBeTruthy();
  await waitFor(() => expect(historyRequests()).toContain('/panel/api/server/history/cpu/2'));
});

it('applies a new range and updates its charts when saving the preference is blocked', async () => {
  window.localStorage.setItem(key, '30');
  const originalSetItem = Storage.prototype.setItem;
  const setItem = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (
    this: Storage,
    name,
    value,
  ) {
    if (name === key) throw new DOMException('Storage blocked', 'QuotaExceededError');
    originalSetItem.call(this, name, value);
  });
  renderWithProviders(<IndexPage />);
  await waitFor(() => expect(historyRequests()).toEqual(['/panel/api/server/overviewHistory/30']));

  fireEvent.mouseDown(rangeControl());
  fireEvent.click(await screen.findByRole('option', { name: '1h' }));

  expect(setItem).toHaveBeenCalledWith(key, '60');
  expect(window.localStorage.getItem(key)).toBe('30');
  expect(
    await within(screen.getByRole('group', { name: 'CPU' })).findAllByText('60%'),
  ).toHaveLength(2);
  expect(historyRequests()).toEqual([
    '/panel/api/server/overviewHistory/30',
    '/panel/api/server/overviewHistory/60',
  ]);
});
