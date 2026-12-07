import { fireEvent, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import GroupsPage from '@/pages/groups/GroupsPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));
vi.mock('@/pages/groups/HostGroupSelect', () => ({ default: () => null }));

const sampleGroups = [
  {
    id: 1,
    name: 'vip-users',
    clientCount: 12,
    hostGroupIds: ['h1', 'h2'],
    up: 1024,
    down: 2048,
    trafficUsed: 3072,
  },
  {
    id: 2,
    name: 'trial',
    clientCount: 0,
    hostGroupIds: [],
    up: 0,
    down: 0,
    trafficUsed: 0,
  },
];

function mockMobile(isMobile: boolean) {
  const nativeMatchMedia = window.matchMedia;
  vi.spyOn(window, 'matchMedia').mockImplementation((query) => ({
    ...nativeMatchMedia(query),
    matches: isMobile && query === '(max-width: 768px)',
  }));
}

function mockGroupsApi(groups = sampleGroups) {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url === '/panel/api/clients/groups') return new Msg(true, '', groups);
    if (url === '/panel/api/setting/defaultSettings') return new Msg(true, '', {});
    return new Msg(true, '', []);
  });
}

describe('GroupsPage responsive layout', () => {
  beforeEach(() => {
    mockGroupsApi();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('renders a horizontally scrollable table on desktop', async () => {
    mockMobile(false);
    renderWithProviders(
      <MemoryRouter>
        <GroupsPage />
      </MemoryRouter>,
    );

    await screen.findByText('vip-users');
    const table = document.querySelector('table');
    expect(table).not.toBeNull();
    expect(document.querySelector('.group-card')).toBeNull();
    const tableContent = document.querySelector('.ant-table-content') as HTMLElement | null;
    expect(tableContent?.style.overflow).toContain('auto');
  });

  it('renders group cards with stats and actions on mobile', async () => {
    mockMobile(true);
    renderWithProviders(
      <MemoryRouter>
        <GroupsPage />
      </MemoryRouter>,
    );

    await screen.findByText('vip-users');
    expect(document.querySelector('table')).toBeNull();

    const cards = document.querySelectorAll('.group-card');
    expect(cards).toHaveLength(2);
    expect(cards[0].textContent).toContain('vip-users');
    expect(cards[0].textContent).toContain('12');
    expect(cards[0].textContent).toContain('1.00 KB');
    expect(cards[0].textContent).toContain('2.00 KB');
    expect(cards[0].textContent).toContain('3.00 KB');

    // Row-scoped accessible names distinguish mobile card controls.
    expect(screen.getByRole('button', { name: 'more: vip-users' })).not.toBeNull();
    expect(screen.getByRole('button', { name: 'more: trial' })).not.toBeNull();

    // Edit action opens the edit dialog for the group.
    fireEvent.click(screen.getByRole('button', { name: 'Edit group: vip-users' }));
    await screen.findByRole('dialog');
  });

  it('renders an empty state when there are no groups on mobile', async () => {
    mockMobile(true);
    mockGroupsApi([]);
    renderWithProviders(
      <MemoryRouter>
        <GroupsPage />
      </MemoryRouter>,
    );

    await screen.findByText('Nothing here yet');
    expect(document.querySelector('table')).toBeNull();
    expect(document.querySelector('.group-card')).toBeNull();
  });
});
