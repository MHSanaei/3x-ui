import { useState } from 'react';
import { fireEvent, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { AllSetting } from '@/models/setting';
import SubscriptionPlaceholderTab from '@/pages/settings/SubscriptionPlaceholderTab';
import { renderWithProviders } from './test-utils';

function PlaceholderSettingsHarness() {
  const [allSetting, setAllSetting] = useState(() => new AllSetting());
  return (
    <>
      <SubscriptionPlaceholderTab
        allSetting={allSetting}
        updateSetting={(patch) =>
          setAllSetting((current) => new AllSetting({ ...current, ...patch }))
        }
      />
      <output data-testid="placeholder-settings">
        {String(allSetting.subPlaceholderEnable)}|{allSetting.subPlaceholderExpiredTemplate}|
        {allSetting.subPlaceholderDepletedTemplate}|{allSetting.subPlaceholderDisabledTemplate}
      </output>
    </>
  );
}

describe('SubscriptionPlaceholderTab', () => {
  it('persists the enable switch and each of the three message templates', () => {
    renderWithProviders(<PlaceholderSettingsHarness />);

    const toggle = screen.getByRole('switch', { name: 'Enable placeholder message' });
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    fireEvent.click(toggle);

    fireEvent.change(screen.getByRole('textbox', { name: 'Expired message' }), {
      target: { value: 'expired {{EMAIL}}' },
    });
    fireEvent.change(screen.getByRole('textbox', { name: 'Traffic depleted message' }), {
      target: { value: 'depleted {{EMAIL}}' },
    });
    fireEvent.change(screen.getByRole('textbox', { name: 'Disabled message' }), {
      target: { value: 'disabled {{EMAIL}}' },
    });

    expect(screen.getByTestId('placeholder-settings').textContent).toBe(
      'true|expired {{EMAIL}}|depleted {{EMAIL}}|disabled {{EMAIL}}',
    );
  });
});
