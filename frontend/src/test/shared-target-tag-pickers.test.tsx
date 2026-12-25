import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { resolveOutboundAvailability } from '@/lib/xray/outbound-availability';
import { AllSetting } from '@/models/setting';
import GeneralTab from '@/pages/settings/GeneralTab';
import BalancerFormModal from '@/pages/xray/balancers/BalancerFormModal';
import RuleFormModal from '@/pages/xray/routing/RuleFormModal';
import type { XraySettingsValue } from '@/schemas/xray';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

// "live" is a running balancer beside a disabled outbound, "lost" an emptied one beside a running outbound.
const settings = {
  outbounds: [
    { tag: 'exit', protocol: 'freedom' },
    { tag: 'lost', protocol: 'freedom' },
    { tag: 'live', protocol: 'freedom', enabled: false },
    { tag: 'off', protocol: 'freedom', enabled: false },
  ],
  routing: {
    rules: [],
    balancers: [
      { tag: 'live', selector: ['exit'] },
      { tag: 'lost', selector: ['off'] },
    ],
  },
} as unknown as XraySettingsValue;
const outboundTags = ['exit', 'lost', 'live', 'off'];
const availability = resolveOutboundAvailability(settings);

async function selectable(field: HTMLElement): Promise<string[]> {
  await act(async () => {
    fireEvent.mouseDown(field);
  });
  const listId = field.getAttribute('aria-controls') ?? '';
  const popup = await waitFor(() => {
    const found = document.getElementById(listId)?.closest('.ant-select-dropdown');
    if (!found) throw new Error('the list did not open');
    return found;
  });
  return [
    ...popup.querySelectorAll('.ant-select-item-option:not(.ant-select-item-option-disabled)'),
  ].map((option) => option.textContent ?? '');
}

describe('pickers over a tag shared by an outbound and a balancer', () => {
  afterEach(() => vi.restoreAllMocks());

  it('judges each target of a rule by its own kind', async () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    renderWithProviders(
      <RuleFormModal
        open
        rule={null}
        inboundTags={[]}
        outboundTags={outboundTags}
        balancerTags={['live', 'lost']}
        availability={availability}
        onClose={vi.fn()}
        onConfirm={vi.fn()}
      />,
    );
    expect(await selectable(screen.getByRole('combobox', { name: 'Outbound tag' }))).toEqual([
      '(none)',
      'exit',
      'lost',
    ]);
    expect(await selectable(screen.getByRole('combobox', { name: /Balancer tag/ }))).toEqual([
      '(none)',
      'live',
    ]);
  });

  it('offers a balancer the outbounds that run', async () => {
    renderWithProviders(
      <BalancerFormModal
        open
        balancer={null}
        outboundTags={outboundTags}
        balancerTags={['live', 'lost']}
        availability={availability}
        otherTags={[]}
        balancers={[]}
        templateSettings={settings}
        onClose={vi.fn()}
        onConfirm={vi.fn()}
      />,
    );
    expect(await selectable(screen.getByRole('combobox', { name: /Selector/ }))).toEqual([
      'exit',
      'lost',
    ]);
  });

  it("offers the panel's own traffic only what a pin really reaches", async () => {
    const respond = async (url: string) =>
      url === '/panel/api/xray/'
        ? new Msg(true, '', JSON.stringify({ xraySetting: settings }))
        : new Msg(true, '', []);
    vi.spyOn(HttpUtil, 'get').mockImplementation(respond as typeof HttpUtil.get);
    vi.spyOn(HttpUtil, 'post').mockImplementation(respond as typeof HttpUtil.post);
    renderWithProviders(
      <MemoryRouter initialEntries={['/settings']}>
        <GeneralTab allSetting={new AllSetting({})} updateSetting={vi.fn()} />
      </MemoryRouter>,
    );
    await act(async () => {});
    const options = await selectable(screen.getByRole('combobox', { name: /outbound/i }));
    expect(options).toEqual(expect.arrayContaining(['exit', 'live']));
    expect(options).not.toContain('lost');
    expect(options).not.toContain('off');
  });
});
