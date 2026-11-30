import { screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import HostSockoptForm from '@/pages/hosts/json-forms/HostSockoptForm';
import { renderWithProviders } from './test-utils';

vi.mock('@/api/queries/useRawHostsQuery', () => ({
  useRawHostsQuery: () => ({
    hosts: [
      { id: 5, groupId: 'g-edited', inboundId: 1, remark: 'entry', address: 'entry.example.com' },
      { id: 6, groupId: 'g-hop', inboundId: 2, remark: 'hop', address: 'hop.example.com' },
      {
        id: 7,
        groupId: 'g-off',
        inboundId: 3,
        remark: 'off',
        address: 'off.example.com',
        isDisabled: true,
      },
    ],
    loading: false,
    fetched: true,
    fetchError: '',
    refetch: vi.fn(),
  }),
}));

const dialerProxy = (tag: string) => JSON.stringify({ dialerProxy: tag });

// A host chains through another host by its row id; the select shows that host's
// name, and a value it cannot offer stays visible as the raw tag instead.
describe('Host dialer proxy picker', () => {
  it('shows the chained host by name', async () => {
    renderWithProviders(
      <HostSockoptForm value={dialerProxy('host-g-hop')} excludeGroupId="g-edited" />,
    );
    expect(await screen.findByText('hop (hop.example.com)')).toBeTruthy();
  });

  it('does not offer the edited host itself', async () => {
    renderWithProviders(
      <HostSockoptForm value={dialerProxy('host-g-edited')} excludeGroupId="g-edited" />,
    );
    expect(await screen.findByText('host-g-edited')).toBeTruthy();
    expect(screen.queryByText('entry (entry.example.com)')).toBeNull();
  });

  it('does not offer a disabled host', async () => {
    renderWithProviders(
      <HostSockoptForm value={dialerProxy('host-g-off')} excludeGroupId="g-edited" />,
    );
    expect(await screen.findByText('host-g-off')).toBeTruthy();
    expect(screen.queryByText('off (off.example.com)')).toBeNull();
  });
});
