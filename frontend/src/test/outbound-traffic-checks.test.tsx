import { fireEvent, screen, waitFor, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { keys } from '@/api/queryKeys';
import type { XraySettingsValue } from '@/hooks/useXraySetting';
import OutboundsTab from '@/pages/xray/outbounds/OutboundsTab';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

afterEach(() => vi.restoreAllMocks());

function edit(isMobile = false) {
  const proxy = (tag: string) => ({
    tag,
    protocol: 'vless',
    settings: { address: 'proxy.example.com', port: 443 },
  });
  const saved = ['edge', 'managed', 'disabled', 'edited', 'duplicate', 'renamed'].map(proxy);
  const draft = [
    proxy('edge'),
    proxy('managed'),
    { ...proxy('disabled'), enabled: false },
    { ...proxy('edited'), settings: { address: 'changed.example.com', port: 8443 } },
    proxy('duplicate'),
    proxy('duplicate'),
    proxy('new'),
    { tag: 'direct', protocol: 'freedom' },
  ];
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.xray.config(), { xraySetting: { outbounds: saved } });
  queryClient.setQueryData(keys.xray.masterRouting(), []);
  let interval = 0;
  const requests: unknown[] = [];
  vi.spyOn(HttpUtil, 'get').mockImplementation(async <T,>(url: string) => {
    const obj =
      url === '/panel/api/xray/trafficChecks'
        ? saved.map(({ tag }) => ({
            tag,
            trafficCheckInterval: tag === 'managed' ? 300 : interval,
            trafficFailureThreshold: 10,
            managedByNode: tag === 'managed',
            trafficCheck: { tag, status: 'healthy', failures: 0, lastCheck: 1, lastSuccess: 1 },
          }))
        : [];
    return new Msg(true, '', obj as T);
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation(async <T,>(url: string, body?: unknown) => {
    if (url !== '/panel/api/xray/trafficChecks') return new Msg<T>(false);
    requests.push(body);
    interval = (body as { trafficCheckInterval: number }).trafficCheckInterval;
    return new Msg<T>(true);
  });
  renderWithProviders(
    <OutboundsTab
      templateSettings={{ outbounds: draft } as unknown as XraySettingsValue}
      setTemplateSettings={vi.fn()}
      outboundsTraffic={[]}
      outboundTestStates={{}}
      testingAll={false}
      inboundTags={[]}
      isMobile={isMobile}
      onResetTraffic={vi.fn()}
      onTest={vi.fn()}
      onTestAll={vi.fn()}
      onShowWarp={vi.fn()}
      onShowNord={vi.fn()}
      onShowPia={vi.fn()}
    />,
    { queryClient },
  );
  return requests;
}

it.each([false, true])(
  'excludes draft and disabled rows and keeps node-managed checks read-only (mobile %s)',
  async (mobile) => {
    edit(mobile);
    const configure = await screen.findByRole('button', { name: 'Edit · Transfer check · edge' });
    expect(screen.getAllByRole('button', { name: /Edit · Transfer check ·/ })).toEqual([configure]);
    const managed = screen.getByRole('button', { name: 'Transfer check · Passed' });
    fireEvent.focus(managed);
    expect((await screen.findByRole('tooltip')).textContent).toContain(
      'This check is managed in Nodes.',
    );
  },
);

it('saves only the selected tag and schedule, refreshes state, then turns monitoring off', async () => {
  const requests = edit();
  fireEvent.click(await screen.findByRole('button', { name: 'Edit · Transfer check · edge' }));
  const dialog = within(await screen.findByRole('dialog'));
  fireEvent.click(dialog.getByRole('switch'));
  expect(dialog.getByLabelText<HTMLInputElement>('Check interval (seconds)').value).toBe('300');
  expect(dialog.getByLabelText<HTMLInputElement>('Failures before alert').value).toBe('10');
  fireEvent.change(dialog.getByLabelText('Check interval (seconds)'), { target: { value: '120' } });
  fireEvent.click(dialog.getByRole('button', { name: 'Save' }));
  await waitFor(() =>
    expect(screen.getAllByRole('button', { name: 'Transfer check · Passed' })).toHaveLength(2),
  );
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  fireEvent.click(screen.getByRole('button', { name: 'Edit · Transfer check · edge' }));
  const reopened = within(await screen.findByRole('dialog'));
  expect(reopened.getByLabelText<HTMLInputElement>('Check interval (seconds)').value).toBe('120');
  fireEvent.click(reopened.getByRole('switch'));
  fireEvent.click(reopened.getByRole('button', { name: 'Save' }));
  await waitFor(() =>
    expect(screen.getAllByRole('button', { name: 'Transfer check · Passed' })).toHaveLength(1),
  );
  expect(requests).toEqual([
    { tag: 'edge', trafficCheckInterval: 120, trafficFailureThreshold: 10 },
    { tag: 'edge', trafficCheckInterval: 0, trafficFailureThreshold: 10 },
  ]);
});
