import { beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, screen, waitFor } from '@testing-library/react';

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

function rowEditButtons(): HTMLElement[] {
  return Array.from(document.querySelectorAll<HTMLElement>('.ant-table-row button[title="Edit"]'));
}

function modalPrimaryButton(): HTMLElement {
  const btn = document.querySelector('.ant-modal-footer .ant-btn-primary');
  if (!btn) throw new Error('Modal primary button not found');
  return btn as HTMLElement;
}

describe('SubscriptionBalancersTab enable toggle', () => {
  beforeEach(() => {
    vi.mocked(HttpUtil.post).mockClear();
    vi.mocked(HttpUtil.post).mockResolvedValue(new Msg(true, '', null));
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

  it('keeps weights and override when the edit form is saved unchanged', async () => {
    renderTab([STORED]);
    await waitFor(() => expect(rowEditButtons()).toHaveLength(1));
    fireEvent.click(rowEditButtons()[0]);
    await waitFor(() => expect(document.querySelector('.ant-modal')).toBeTruthy());
    await waitFor(() =>
      expect(
        document.querySelectorAll('.sub-balancer-observatory input:not([role="switch"])'),
      ).toHaveLength(3),
    );
    fireEvent.click(modalPrimaryButton());

    await waitFor(() => expect(HttpUtil.post).toHaveBeenCalledTimes(1));
    expect(HttpUtil.post).toHaveBeenCalledWith('/panel/api/sub-balancers/7', {
      remark: 'weighted',
      strategy: 'leastLoad',
      inboundIds: [2, 1],
      sortOrder: 4,
      enabled: true,
      memberWeights: JSON.stringify(STORED.memberWeights),
      observatory: JSON.stringify(STORED.observatory),
    });
  });

  // A backend validation error must leave the modal open so the operator can
  // fix the value; HttpUtil.post shows the error toast itself.
  it('keeps the edit modal open when the update is rejected', async () => {
    vi.mocked(HttpUtil.post).mockResolvedValueOnce(
      new Msg(false, 'balancer observatory interval must be a duration of at least 60s'),
    );
    renderTab([STORED]);
    await waitFor(() => expect(rowEditButtons()).toHaveLength(1));
    fireEvent.click(rowEditButtons()[0]);
    await waitFor(() => expect(document.querySelector('.ant-modal')).toBeTruthy());
    fireEvent.click(modalPrimaryButton());

    await waitFor(() => expect(HttpUtil.post).toHaveBeenCalledTimes(1));
    await act(async () => {});
    // jsdom never finishes the close motion, so a closing modal is the one carrying its leave class.
    expect(screen.getByRole('dialog').classList.contains('ant-zoom-leave')).toBe(false);
  });

  // A stored invalid override stays visible in the edit form so it can be fixed.
  it('opens the edit form with an invalid stored override intact', async () => {
    renderTab([
      {
        ...STORED,
        observatory: { destination: 'not-a-url', interval: '5s', sampling: -5 },
      },
    ]);
    await waitFor(() => expect(rowEditButtons()).toHaveLength(1));
    fireEvent.click(rowEditButtons()[0]);
    await waitFor(() =>
      expect(
        document.querySelectorAll('.sub-balancer-observatory input:not([role="switch"])'),
      ).toHaveLength(3),
    );
    const inputs = Array.from(
      document.querySelectorAll<HTMLInputElement>(
        '.sub-balancer-observatory input:not([role="switch"])',
      ),
    );
    expect(inputs.map((i) => i.value)).toEqual(['not-a-url', '5s', '-5']);
  });
});
