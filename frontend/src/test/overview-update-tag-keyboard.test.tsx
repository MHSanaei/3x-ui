import { fireEvent, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { Status } from '@/models/status';
import OverviewActionBar from '@/pages/index/OverviewActionBar';

import { renderWithProviders } from './test-utils';

const noop = () => {};

// The official release notice is informational for a custom fork: it must not
// become another update button, and the version button opens the repo updater.
describe('OverviewActionBar official update notice', () => {
  it('shows the official version without making it an update action', () => {
    const onOpenPanelUpdate = vi.fn();
    renderWithProviders(
      <OverviewActionBar
        status={new Status()}
        isMobile={false}
        accessLogEnable={false}
        panelVersion="v3.10.1"
        officialVersion="v3.10.2"
        officialUpdateAvailable
        historyRange={2}
        onHistoryRangeChange={() => undefined}
        onStopXray={noop}
        onRestartXray={noop}
        onOpenLogs={noop}
        onOpenXrayLogs={noop}
        onOpenAmneziaWGLogs={noop}
        onOpenConfig={noop}
        onOpenBackup={noop}
        onOpenSystemHistory={noop}
        onOpenXrayMetrics={noop}
        onOpenPanelUpdate={onOpenPanelUpdate}
        onOpenVersionSwitch={noop}
      />,
    );

    expect(screen.getByText(/Official v3\.10\.2/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /3\.10\.2/ })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'v3.10.1' }));
    expect(onOpenPanelUpdate).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole('button', { name: 'Update Panel' }));
    expect(onOpenPanelUpdate).toHaveBeenCalledTimes(2);
  });
});
