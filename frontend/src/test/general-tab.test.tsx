import { act, fireEvent, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it, vi } from 'vitest';

import { AllSetting } from '@/models/setting';
import GeneralTab from '@/pages/settings/GeneralTab';
import { renderWithProviders } from './test-utils';

// Mounting fetches inbound options with no visible change; settle it inside act().
async function renderGeneralTab(
  updateSetting: (patch: Partial<AllSetting>) => void,
  setting = new AllSetting({ pageSize: 25 }),
) {
  renderWithProviders(
    <MemoryRouter initialEntries={['/settings']}>
      <GeneralTab allSetting={setting} updateSetting={updateSetting} />
    </MemoryRouter>,
  );
  await act(async () => {});
}

describe('GeneralTab', () => {
  it('keeps the stored page size when the field is cleared', async () => {
    const updateSetting = vi.fn();

    await renderGeneralTab(updateSetting);

    const pageSizeInput = screen.getByDisplayValue('25');
    fireEvent.change(pageSizeInput, { target: { value: '' } });
    fireEvent.blur(pageSizeInput);

    expect(updateSetting).not.toHaveBeenCalled();
    expect((pageSizeInput as HTMLInputElement).value).toBe('25');
  });

  it('forwards typed page sizes unchanged, zero included', async () => {
    const updateSetting = vi.fn();

    await renderGeneralTab(updateSetting);

    fireEvent.change(screen.getByDisplayValue('25'), { target: { value: '0' } });

    expect(updateSetting).toHaveBeenCalledWith({ pageSize: 0 });
  });

  it('edits the PostgreSQL maintenance switch and local schedule time', async () => {
    const updateSetting = vi.fn();
    const setting = new AllSetting({
      pageSize: 25,
      postgresAutoMaintenanceEnabled: true,
      postgresAutoMaintenanceTime: '03:00',
      postgresAutoMaintenanceStatus: 'recovery_required',
    });

    await renderGeneralTab(updateSetting, setting);

    expect(screen.getByText('Recovery required').textContent).toBe('Recovery required');
    fireEvent.change(screen.getByLabelText('Maintenance time'), { target: { value: '04:30' } });
    expect(updateSetting).toHaveBeenCalledWith({ postgresAutoMaintenanceTime: '04:30' });
    fireEvent.click(screen.getByRole('switch', { name: 'PostgreSQL Maintenance' }));
    expect(updateSetting).toHaveBeenCalledWith({ postgresAutoMaintenanceEnabled: false });
  });

  it('shows the SSH menu setup hint when PostgreSQL maintenance is not configured', async () => {
    const updateSetting = vi.fn();
    const setting = new AllSetting({
      pageSize: 25,
      postgresAutoMaintenanceEnabled: true,
      postgresAutoMaintenanceTime: '03:00',
      postgresAutoMaintenanceStatus: 'not_configured',
    });

    await renderGeneralTab(updateSetting, setting);

    expect(screen.getByText('Not configured').textContent).toBe('Not configured');
    expect(
      screen.getByText(/sudo x-ui.*PostgreSQL Management.*Setup & Enable Automatic Maintenance/i)
        .textContent,
    ).toContain('sudo x-ui');
  });
});
