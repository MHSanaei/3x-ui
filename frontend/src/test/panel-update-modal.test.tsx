import { fireEvent, screen } from '@testing-library/react';
import { Modal } from 'antd';
import { afterEach, describe, expect, it, vi } from 'vitest';

import PanelUpdateModal from '@/pages/index/PanelUpdateModal';
import { HttpUtil } from '@/utils';
import { renderWithProviders } from './test-utils';

let restoreUseModal = () => {};

describe('panel update modal', () => {
  afterEach(() => {
    restoreUseModal();
    restoreUseModal = () => {};
    vi.mocked(HttpUtil.post).mockReset();
    vi.mocked(HttpUtil.get).mockReset();
  });

  function mockModalConfirm() {
    const confirm = vi.fn();
    const useModal = vi.spyOn(Modal, 'useModal').mockReturnValue([
      {
        confirm,
        error: vi.fn(),
        warning: vi.fn(),
      } as unknown as ReturnType<typeof Modal.useModal>[0],
      <span key="modal-context" />,
    ]);
    restoreUseModal = () => useModal.mockRestore();
    return confirm;
  }

  it('lets the confirmation close before the update request finishes when dockerImage is omitted', () => {
    const confirm = mockModalConfirm();
    vi.mocked(HttpUtil.post).mockReturnValue(new Promise(() => {}));
    const onClose = vi.fn();
    const onBusy = vi.fn();
    renderWithProviders(
      <PanelUpdateModal
        open
        info={{
          channel: 'dev',
          currentVersion: 'dev+old',
          latestVersion: 'dev+new',
          currentCommit: 'old',
          latestCommit: 'new',
          updateAvailable: true,
        }}
        devChannelEnable
        onClose={onClose}
        onBusy={onBusy}
      />,
    );

    expect(
      screen.getByText(
        'This will update 3X-UI itself to the latest release and restart the panel service.',
      ),
    ).toBeTruthy();
    expect(screen.queryByText(/cannot update itself in place/i)).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /Update Panel/ }));
    expect(confirm).toHaveBeenCalledOnce();
    const config = confirm.mock.calls[0]?.[0];
    if (!config?.onOk) throw new Error('Confirmation onOk handler was not registered');

    expect(config.onOk()).toBeUndefined();
    expect(onClose).toHaveBeenCalledOnce();
    expect(HttpUtil.post).toHaveBeenCalledWith('/panel/api/server/updatePanel');
    expect(onBusy).toHaveBeenCalledWith({
      busy: true,
      tip: 'Installation is in progress, please do not refresh this page (dev+new)',
    });
  });

  it('keeps normal update flow enabled on ordinary Linux hosts', () => {
    const confirm = mockModalConfirm();
    renderWithProviders(
      <PanelUpdateModal
        open
        info={{
          channel: 'stable',
          currentVersion: '2.9.0',
          latestVersion: 'v2.9.1',
          updateAvailable: true,
          dockerImage: false,
        }}
        devChannelEnable={false}
        onClose={vi.fn()}
        onBusy={vi.fn()}
      />,
    );

    expect(
      screen.getByText(
        'This will update 3X-UI itself to the latest release and restart the panel service.',
      ),
    ).toBeTruthy();
    expect(screen.queryByText(/cannot update itself in place/i)).toBeNull();

    const button = screen.getByRole('button', { name: /Update Panel/ }) as HTMLButtonElement;
    expect(button.disabled).toBe(false);
    fireEvent.click(button);
    expect(confirm).toHaveBeenCalledOnce();
  });

  it.each([
    {
      name: 'Docker image with stable update available',
      devChannelEnable: false,
      info: {
        channel: 'stable',
        currentVersion: '2.9.0',
        latestVersion: 'v2.9.1',
        updateAvailable: true,
        dockerImage: true,
      },
      expectedTags: ['v2.9.0', 'v2.9.1'],
    },
    {
      name: 'Docker image with dev update available',
      devChannelEnable: true,
      info: {
        channel: 'dev',
        currentVersion: 'dev+11111111',
        latestVersion: 'dev+22222222',
        currentCommit: '11111111',
        latestCommit: '22222222',
        updateAvailable: true,
        dockerImage: true,
      },
      expectedTags: ['11111111', '22222222'],
    },
    {
      name: 'Docker image already up to date',
      devChannelEnable: false,
      info: {
        channel: 'stable',
        currentVersion: '2.9.1',
        latestVersion: 'v2.9.1',
        updateAvailable: false,
        dockerImage: true,
      },
      expectedTags: ['v2.9.1'],
    },
  ])(
    'disables in-place update with persistent guidance for $name',
    ({ devChannelEnable, info, expectedTags }) => {
      const confirm = mockModalConfirm();
      const onClose = vi.fn();
      const onBusy = vi.fn();
      renderWithProviders(
        <PanelUpdateModal
          open
          info={info}
          devChannelEnable={devChannelEnable}
          onClose={onClose}
          onBusy={onBusy}
        />,
      );

      expect(
        screen.getByText(/This panel runs from a Docker image and cannot update itself in place\./),
      ).toBeTruthy();
      expect(
        screen.getByText(
          /Pull your configured image and tag and recreate the container on the host/,
        ),
      ).toBeTruthy();
      expect(
        screen.getByText(/update your source checkout and rebuild for build-based Compose/),
      ).toBeTruthy();
      expect(
        screen.queryByText(
          'This will update 3X-UI itself to the latest release and restart the panel service.',
        ),
      ).toBeNull();

      for (const tag of expectedTags) {
        expect(screen.getByText(tag)).toBeTruthy();
      }
      expect(screen.getByRole('switch', { name: 'Dev channel' }).getAttribute('aria-checked')).toBe(
        String(devChannelEnable),
      );

      const button = screen.getByRole('button', { name: /Update Panel/ }) as HTMLButtonElement;
      expect(button.disabled).toBe(true);
      fireEvent.click(button);
      expect(confirm).not.toHaveBeenCalled();
      expect(onClose).not.toHaveBeenCalled();
      expect(onBusy).not.toHaveBeenCalled();
      expect(HttpUtil.post).not.toHaveBeenCalled();
      expect(HttpUtil.get).not.toHaveBeenCalled();
    },
  );
});
