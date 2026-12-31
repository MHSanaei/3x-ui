import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

import RuleFormModal, { type RoutingRule } from '@/pages/xray/routing/RuleFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

const suggestionsURL = '/panel/api/clients/userSuggestions';

function renderRule(rule: RoutingRule | null = null) {
  const onConfirm = vi.fn();
  renderWithProviders(
    <RuleFormModal
      open
      rule={rule}
      inboundTags={[]}
      outboundTags={[]}
      balancerTags={[]}
      onClose={vi.fn()}
      onConfirm={onConfirm}
    />,
  );
  const input = screen.getByRole('combobox', { name: 'User' });
  return { input, onConfirm };
}

afterEach(() => vi.restoreAllMocks());

it('defers requests until the picker opens, debounces, and discards a late response', async () => {
  let respondToOldSearch: ((value: Msg<unknown>) => void) | undefined;
  const get = vi.spyOn(HttpUtil, 'get').mockImplementation(async (url, params) => {
    if (url !== suggestionsURL) return new Msg(true, '', []);
    const { search } = params as { search: string };
    if (search === 'old') return new Promise((resolve) => (respondToOldSearch = resolve));
    return new Msg(true, '', { emails: search === 'new' ? ['new-user@test'] : [] });
  });
  const requests = () => get.mock.calls.filter(([url]) => url.startsWith('/panel/api/clients/'));

  const { input } = renderRule();
  expect(requests()).toEqual([]);
  fireEvent.change(input, { target: { value: 'old' } });
  await waitFor(() => expect(respondToOldSearch).toBeTypeOf('function'));
  await act(async () => {
    fireEvent.change(input, { target: { value: 'n' } });
    fireEvent.change(input, { target: { value: 'ne' } });
    fireEvent.change(input, { target: { value: 'new' } });
  });
  expect(requests()).toHaveLength(1);
  expect(requests()[0][2]?.signal?.aborted).toBe(true);
  await screen.findByRole('option', { name: 'new-user@test' });
  await act(async () => {
    respondToOldSearch?.(new Msg(true, '', { emails: ['old-user@test'] }));
  });
  expect(screen.queryByRole('option', { name: 'old-user@test' })).toBeNull();
  expect(requests().map(([, params]) => params)).toEqual([{ search: 'old' }, { search: 'new' }]);
});

it('preserves selected users and saves comma-delimited tags even when suggestions fail', async () => {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) =>
    url === suggestionsURL ? new Msg(false, 'offline') : new Msg(true, '', []),
  );
  const { input, onConfirm } = renderRule({
    user: 'saved@test,remove@test',
    outboundTag: 'direct',
  });
  fireEvent.change(input, { target: { value: 'typed' } });
  await screen.findByText('Could not load users');
  expect(screen.getByRole('button', { name: 'Remove saved@test' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Remove remove@test' }));
  fireEvent.change(input, { target: { value: 'manual@test,saved@test,manual@test,' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
  expect(onConfirm).toHaveBeenCalledWith(
    expect.objectContaining({ user: ['saved@test', 'manual@test'] }),
  );
});
