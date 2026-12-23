import { useState } from 'react';
import { screen, fireEvent } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { AllSetting } from '@/models/setting';
import SubscriptionFormatsTab from '@/pages/settings/SubscriptionFormatsTab';
import { chooseSelectOption, renderWithProviders } from './test-utils';

function Harness({ initial }: { initial?: Partial<AllSetting> }) {
  const [allSetting, setAllSetting] = useState(
    () => new AllSetting({ subJsonEnable: true, ...initial }),
  );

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

describe('SubscriptionFormatsTab routing profile precedence', () => {
  it('disables the strategy selector while a routing profile is configured without clearing its value', () => {
    renderWithProviders(
      <Harness
        initial={{
          subJsonRoutingRules: 'https://example.test/routing.json',
          subJsonDomainStrategy: 'IPOnDemand',
        }}
      />,
    );
    const select = document.getElementById('sub-json-domain-strategy')?.closest('.ant-select');
    expect(select?.classList.contains('ant-select-disabled')).toBe(true);
    expect(screen.getByTestId('strategy').textContent).toBe('IPOnDemand');
  });

  it('keeps a whitespace-only profile disabled and re-enables after clearing without losing the selection', () => {
    renderWithProviders(
      <Harness
        initial={{
          subJsonRoutingRules: ' \n\t ',
          subJsonDomainStrategy: 'IPOnDemand',
        }}
      />,
    );
    const select = () =>
      document.getElementById('sub-json-domain-strategy')?.closest('.ant-select');
    expect(select()?.classList.contains('ant-select-disabled')).toBe(true);
    expect(screen.getByTestId('strategy').textContent).toBe('IPOnDemand');

    fireEvent.change(
      screen.getByPlaceholderText(
        'happ://routing/onadd/... , routing JSON, or https://.../DEFAULT.JSON',
      ),
      { target: { value: '' } },
    );

    expect(select()?.classList.contains('ant-select-disabled')).toBe(false);
    expect(screen.getByTestId('strategy').textContent).toBe('IPOnDemand');
  });
});
