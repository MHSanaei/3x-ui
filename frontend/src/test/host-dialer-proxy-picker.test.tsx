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
      <HostSockoptForm value={dialerProxy('host-6')} excludeGroupId="g-edited" />,
    );
    expect(await screen.findByText('hop (hop.example.com) (#6)')).toBeTruthy();
  });

  it('does not offer the edited host itself', async () => {
    renderWithProviders(
      <HostSockoptForm value={dialerProxy('host-5')} excludeGroupId="g-edited" />,
    );
    expect(await screen.findByText('host-5')).toBeTruthy();
    expect(screen.queryByText('entry (entry.example.com) (#5)')).toBeNull();
  });

  it('does not offer a disabled host', async () => {
    renderWithProviders(
      <HostSockoptForm value={dialerProxy('host-7')} excludeGroupId="g-edited" />,
    );
    expect(await screen.findByText('host-7')).toBeTruthy();
    expect(screen.queryByText('off (off.example.com) (#7)')).toBeNull();
  });
});
