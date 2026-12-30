import { fireEvent, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { Status } from '@/models/status';
import OverviewActionBar from '@/pages/index/OverviewActionBar';

import { renderWithProviders } from './test-utils';

const noop = () => {};

function renderBar(
  state: string,
  {
    onStopXray = noop,
    onRestartXray = noop,
    onLogout = noop,
    onOpenVersionSwitch = noop,
  }: {
    onStopXray?: () => void;
    onRestartXray?: () => void;
    onLogout?: () => void | Promise<void>;
    onOpenVersionSwitch?: () => void;
  } = {},
) {
  const status = new Status();
  status.xray.state = state;
  renderWithProviders(
    <OverviewActionBar
      status={status}
      isMobile={false}
      accessLogEnable={false}
      panelVersion="v3.10.1"
      latestVersion="v3.10.1"
      updateAvailable={false}
      historyRange={2}
      onHistoryRangeChange={() => undefined}
      onStopXray={onStopXray}
      onRestartXray={onRestartXray}
      onLogout={onLogout}
      onOpenLogs={noop}
      onOpenXrayLogs={noop}
      onOpenAmneziaWGLogs={noop}
      onOpenConfig={noop}
      onOpenBackup={noop}
      onOpenSystemHistory={noop}
      onOpenXrayMetrics={noop}
      onOpenPanelUpdate={noop}
      onOpenVersionSwitch={onOpenVersionSwitch}
    />,
  );
}

// Stop used to fire on the first click, so a mis-click killed every proxy connection (#7103).
describe('OverviewActionBar stop confirmation', () => {
  it('does not stop Xray until the dialog is confirmed', async () => {
    const onStopXray = vi.fn();
    renderBar('running', { onStopXray });

    fireEvent.click(screen.getByRole('button', { name: 'Stop' }));
    expect(await screen.findAllByText('Stop Xray?')).not.toHaveLength(0);
    expect(onStopXray).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(onStopXray).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: 'Stop' }));
    await waitFor(() =>
      expect(screen.getAllByRole('button', { name: 'Stop Xray' })).not.toHaveLength(0),
    );
    fireEvent.click(screen.getAllByRole('button', { name: 'Stop Xray' }).at(-1)!);
    await waitFor(() => expect(onStopXray).toHaveBeenCalledOnce());
  });
});

describe('OverviewActionBar logout', () => {
  it('logs out from the dashboard header action bar', () => {
    const onLogout = vi.fn();
    renderBar('running', { onLogout });

    const logout = screen.getByRole('button', { name: 'Log Out' });
    const restart = screen.getByRole('button', { name: 'Restart' });
    expect(logout.compareDocumentPosition(restart) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    fireEvent.click(logout);

    expect(onLogout).toHaveBeenCalledOnce();
  });
});

describe('OverviewActionBar start / disabled stop', () => {
  it('offers Start and disables Stop when the core is stopped', () => {
    const onRestartXray = vi.fn();
    renderBar('stop', { onRestartXray });

    expect(screen.queryByRole('button', { name: 'Restart' })).toBeNull();
    expect((screen.getByRole('button', { name: 'Stop' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    expect(onRestartXray).toHaveBeenCalledOnce();
  });

  it('keeps Restart and leaves Stop usable when the core errored', async () => {
    const onStopXray = vi.fn();
    renderBar('error', { onStopXray });

    expect(screen.getByRole('button', { name: 'Restart' })).toBeTruthy();
    const stop = screen.getByRole('button', { name: 'Stop' }) as HTMLButtonElement;
    expect(stop.disabled).toBe(false);
    fireEvent.click(stop);
    fireEvent.click(await screen.findByRole('button', { name: 'Stop Xray' }));
    await waitFor(() => expect(onStopXray).toHaveBeenCalledOnce());
  });
});

// A missing or broken core has no version to report, and installing one is how to repair it.
describe('OverviewActionBar version switch', () => {
  it('opens while Xray is down and its version unknown', () => {
    const onOpenVersionSwitch = vi.fn();
    renderBar('error', { onOpenVersionSwitch });

    fireEvent.click(screen.getByRole('button', { name: 'Version' }));
    expect(onOpenVersionSwitch).toHaveBeenCalledOnce();
  });
});
