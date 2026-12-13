import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, waitFor } from '@testing-library/react';

import SubscriptionBalancersTab from '@/pages/settings/SubscriptionBalancersTab';
import type { SubBalancer } from '@/schemas/subBalancer';
import type { AllSetting } from '@/models/setting';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

// A leastLoad row carrying everything the full-row update would silently
// wipe if the toggle left it out.
const STORED: SubBalancer = {
  id: 7,
  remark: 'weighted',
  strategy: 'leastLoad',
  inboundIds: [2, 1],
  memberWeights: { 2: 0.25 },
  observatory: { destination: 'http://own.example/204', interval: '2m', sampling: 3 },
  sortOrder: 4,
  enabled: true,
};

function renderTab(balancers: SubBalancer[]) {
  vi.mocked(HttpUtil.get).mockImplementation(async (url: string) => {
    if (url.endsWith('/panel/api/sub-balancers')) return new Msg(true, '', balancers);
    return new Msg(true, '', []);
  });
  return renderWithProviders(
    <SubscriptionBalancersTab
      allSetting={{ subJsonObservatory: '' } as AllSetting}
      updateSetting={vi.fn()}
    />,
  );
}

function rowSwitches(): HTMLElement[] {
  return Array.from(document.querySelectorAll<HTMLElement>('.ant-table-row .ant-switch'));
}

describe('SubscriptionBalancersTab enable toggle', () => {
  beforeEach(() => {
    vi.mocked(HttpUtil.post).mockClear();
  });

  it('posts the whole row, override and weights included, with enabled flipped', async () => {
    renderTab([STORED]);
    await waitFor(() => expect(rowSwitches()).toHaveLength(1));

    fireEvent.click(rowSwitches()[0]);

    await waitFor(() => expect(HttpUtil.post).toHaveBeenCalledTimes(1));
    expect(HttpUtil.post).toHaveBeenCalledWith('/panel/api/sub-balancers/7', {
      remark: 'weighted',
      strategy: 'leastLoad',
      inboundIds: [2, 1],
      sortOrder: 4,
      enabled: false,
      memberWeights: JSON.stringify(STORED.memberWeights),
      observatory: JSON.stringify(STORED.observatory),
    });
  });
});
