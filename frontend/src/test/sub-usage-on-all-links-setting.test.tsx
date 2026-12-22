import { useState } from 'react';
import { fireEvent, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it } from 'vitest';

import { AllSetting } from '@/models/setting';
import SubscriptionGeneralTab from '@/pages/settings/SubscriptionGeneralTab';
import { renderWithProviders } from './test-utils';

const patches: Partial<AllSetting>[] = [];

function Harness({ initial }: { initial?: unknown }) {
  const [allSetting, setAllSetting] = useState(() => new AllSetting(initial));
  return (
    <SubscriptionGeneralTab
      allSetting={allSetting}
      updateSetting={(patch) => {
        patches.push(patch);
        setAllSetting((current) => new AllSetting({ ...current, ...patch }));
      }}
    />
  );
}

function usageSwitch() {
  return screen.getByRole('switch', { name: 'Show usage on every link' });
}

function renderTab(initial?: unknown) {
  patches.length = 0;
  const rendered = renderWithProviders(
    <MemoryRouter>
      <Harness initial={initial} />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole('tab', { name: /Information/ }));
  return rendered;
}

describe('Show usage on every link setting', () => {
  it('starts off, sends true when switched on and false when switched off again', () => {
    renderTab();
    expect(usageSwitch().getAttribute('aria-checked')).toBe('false');

    fireEvent.click(usageSwitch());
    expect(patches).toEqual([{ subShowUsageOnAllLinks: true }]);
    expect(usageSwitch().getAttribute('aria-checked')).toBe('true');

    fireEvent.click(usageSwitch());
    expect(patches.at(-1)).toEqual({ subShowUsageOnAllLinks: false });
    expect(usageSwitch().getAttribute('aria-checked')).toBe('false');
  });

  it('shows the saved value after a reload', () => {
    const { unmount } = renderTab({ subShowUsageOnAllLinks: true });
    expect(usageSwitch().getAttribute('aria-checked')).toBe('true');
    unmount();

    renderTab({ subShowUsageOnAllLinks: false });
    expect(usageSwitch().getAttribute('aria-checked')).toBe('false');
  });

  it('reads an older response that omits the setting as off', () => {
    renderTab({});
    expect(usageSwitch().getAttribute('aria-checked')).toBe('false');
  });
});
