import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';

import WarpModal from '@/pages/xray/overrides/WarpModal';
import { emptyImpact } from '@/pages/xray/reference-cleanup';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const account = JSON.stringify({ device_id: 'device-1', access_token: 'token-1' });

function mockApi(failOnce: string) {
  let failed = false;
  return vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
    if (url === failOnce && !failed) {
      failed = true;
      return new Msg(false, 'panel is restarting');
    }
    if (url === '/panel/api/xray/warp/data') return new Msg(true, '', account);
    if (url === '/panel/api/setting/all') return new Msg(true, '', { warpUpdateInterval: 14 });
    return new Msg(true, '', '');
  });
}

function renderModal() {
  renderWithProviders(
    <WarpModal
      open
      templateSettings={{ outbounds: [] }}
      onClose={() => {}}
      onAddOutbound={() => {}}
      onResetOutbound={() => {}}
      planRemoveOutbound={emptyImpact}
      onRemoveOutbound={() => {}}
    />,
  );
}

async function retry() {
  const alert = await screen.findByText('Something went wrong');
  const button = alert.closest('[role="alert"]')!.querySelector('button')!;
  await waitFor(() => expect(button.className).not.toContain('ant-btn-loading'));
  fireEvent.click(button);
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('WarpModal after a failed load', () => {
  // The form fell back to 0, and saving that turned off the stored IP rotation.
  it('keeps the update interval unsavable until the stored one is loaded', async () => {
    const post = mockApi('/panel/api/setting/all');
    renderModal();
    fireEvent.click(await screen.findByText('Auto Update IP Address'));

    await waitFor(() => expect(screen.queryByRole('button', { name: 'Save' })).toBeNull());
    expect(screen.queryByRole('spinbutton')).toBeNull();

    await retry();
    const field = await screen.findByRole<HTMLInputElement>('spinbutton');
    expect(field.value).toBe('14');
    const save = screen.getByRole('button', { name: 'Save' });
    await waitFor(() => expect(save.className).not.toContain('ant-btn-loading'));
    fireEvent.click(save);
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/panel/api/xray/warp/interval', { interval: 14 }),
    );
  });

  // JSON.parse threw before the interval request, so both fell back to "nothing stored".
  it('treats unparsable account data as a failed load and still loads the interval', async () => {
    let data = '{"device_id":';
    const post = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/warp/data') return new Msg(true, '', data);
      if (url === '/panel/api/setting/all') return new Msg(true, '', { warpUpdateInterval: 14 });
      return new Msg(true, '', '');
    });
    renderModal();

    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /Create WARP account/ })).toBeNull(),
    );
    expect(post).toHaveBeenCalledWith('/panel/api/setting/all');

    data = account;
    await retry();
    fireEvent.click(await screen.findByText('Auto Update IP Address'));
    expect((await screen.findByRole<HTMLInputElement>('spinbutton')).value).toBe('14');
  });

  it('shows no interval while the stored one is still loading', async () => {
    vi.spyOn(HttpUtil, 'post').mockImplementation((url) =>
      url === '/panel/api/setting/all'
        ? new Promise(() => {})
        : Promise.resolve(new Msg(true, '', account)),
    );
    renderModal();
    fireEvent.click(await screen.findByText('Auto Update IP Address'));

    expect(screen.queryByRole('spinbutton')).toBeNull();
    expect(screen.queryByText('Something went wrong')).toBeNull();
  });

  // "Create account" registers a new device over the stored one, WARP+ license included.
  it('does not offer to create an account while the stored one is unknown', async () => {
    mockApi('/panel/api/xray/warp/data');
    renderModal();

    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /Create WARP account/ })).toBeNull(),
    );

    await retry();
    expect(await screen.findByText('device-1')).toBeTruthy();
  });
});
