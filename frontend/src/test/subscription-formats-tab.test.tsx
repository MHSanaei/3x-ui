import { useState } from 'react';
import { screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { AllSetting } from '@/models/setting';
import SubscriptionFormatsTab from '@/pages/settings/SubscriptionFormatsTab';
import { chooseSelectOption, renderWithProviders } from './test-utils';

function Harness() {
  const [allSetting, setAllSetting] = useState(() => new AllSetting({ subJsonEnable: true }));

  return (
    <>
      <SubscriptionFormatsTab
        allSetting={allSetting}
        updateSetting={(patch) =>
          setAllSetting((current) => new AllSetting({ ...current, ...patch }))
        }
      />
      <output data-testid="strategy">{allSetting.subJsonDomainStrategy}</output>
    </>
  );
}

describe('SubscriptionFormatsTab', () => {
  it('stores the domain strategy picked for the JSON subscription', () => {
    renderWithProviders(<Harness />);
    expect(screen.getByTestId('strategy').textContent).toBe('AsIs');

    chooseSelectOption('sub-json-domain-strategy', 'IPIfNonMatch');

    expect(screen.getByTestId('strategy').textContent).toBe('IPIfNonMatch');
  });
});
