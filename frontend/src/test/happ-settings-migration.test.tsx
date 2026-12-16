import { describe, expect, it, vi } from 'vitest';
import { fireEvent, screen } from '@testing-library/react';

import HappSettingsContent from '@/pages/settings/HappSettingsContent';
import { AllSetting } from '@/models/setting';

import { renderWithProviders } from './test-utils';

function openTab(name: string) {
  const tab = Array.from(document.querySelectorAll('.ant-tabs-tab')).find((t) =>
    (t.textContent ?? '').includes(name),
  );
  if (!tab) throw new Error(`tab '${name}' not found`);
  fireEvent.click(tab);
}

describe('Happ migration settings', () => {
  it('updates subHappNewDomain from the Migration & App Management tab', () => {
    const updateSetting = vi.fn();
    const allSetting = new AllSetting();
    allSetting.subHappNewDomain = 'old.example.com';

    renderWithProviders(
      <HappSettingsContent
        allSetting={allSetting}
        updateSetting={updateSetting}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    openTab('Migration');
    const domainInput = screen.getByDisplayValue('old.example.com');
    fireEvent.change(domainInput, { target: { value: 'next.example.com' } });

    expect(updateSetting).toHaveBeenCalledWith({ subHappNewDomain: 'next.example.com' });
  });

  it('inserts metadata template variables and previews New-Url and Fallback-Url', async () => {
    const updateSetting = vi.fn();
    const allSetting = new AllSetting();
    allSetting.subHappNewUrl = 'https://next.example.com/sub/';
    allSetting.subHappFallbackUrl = 'https://backup.example.com/sub/{{SUB_ID}}';

    renderWithProviders(
      <HappSettingsContent
        allSetting={allSetting}
        updateSetting={updateSetting}
        isMobile={false}
        remoteSourceBadge={() => null}
      />,
    );

    openTab('Migration');
    expect(screen.getByText('https://backup.example.com/sub/subABC')).toBeTruthy();
    expect(screen.getByText(/sample substitution only/i)).toBeTruthy();
    expect(screen.getByText(/no valid New-Url is emitted/i)).toBeTruthy();

    const pickerButtons = screen.getAllByRole('button', { name: /template variables/i });
    expect(pickerButtons.length).toBeGreaterThanOrEqual(2);
    fireEvent.click(pickerButtons[0]);
    fireEvent.click(await screen.findByText('{{SUB_ID}}'));

    expect(updateSetting).toHaveBeenCalledWith({
      subHappNewUrl: 'https://next.example.com/sub/{{SUB_ID}}',
    });
  });
});
