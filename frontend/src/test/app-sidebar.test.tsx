import { act, fireEvent, screen } from '@testing-library/react';
import { MemoryRouter, useNavigate } from 'react-router';
import { afterEach, expect, test, vi } from 'vitest';

import AppSidebar from '@/layouts/AppSidebar';
import { renderWithProviders } from './test-utils';

vi.mock('@/api/queries/useAllSettings', () => ({
  useAllSettings: () => ({ allSetting: {} }),
}));

afterEach(() => {
  localStorage.clear();
});

// rc-menu registers its items in a microtask after render; settle it inside act().
async function renderSidebar(initialEntries: string[] = ['/']) {
  let navFn: ReturnType<typeof useNavigate> | undefined;
  function NavProbe() {
    navFn = useNavigate();
    return null;
  }
  const view = renderWithProviders(
    <MemoryRouter initialEntries={initialEntries}>
      <NavProbe />
      <AppSidebar />
    </MemoryRouter>,
  );
  await act(async () => {});
  return { ...view, navigateTo: (to: string) => navFn!(to) };
}

function submenuTitle(root: ParentNode, key: string) {
  return root.querySelector(`.sider-nav .ant-menu-submenu-title[data-menu-id$="-${key}"]`);
}

test('keeps the sidebar expanded after pinning it from the header and restores the choice', async () => {
  const first = await renderSidebar();
  const sidebar = first.container.querySelector('.ant-layout-sider');
  const sidebarRoot = first.container.querySelector('.ant-sidebar');

  expect(sidebar?.classList.contains('ant-layout-sider-collapsed')).toBe(true);

  fireEvent.mouseEnter(sidebarRoot!);

  const pinButton = screen.getByRole('button', { name: 'Pin sidebar' });
  expect(pinButton.closest('.brand-actions')).not.toBeNull();

  fireEvent.click(pinButton);
  fireEvent.mouseLeave(sidebarRoot!);

  expect(sidebar?.classList.contains('ant-layout-sider-collapsed')).toBe(false);
  expect(sidebarRoot?.getAttribute('style')).toContain('--sider-rail: 220px');
  expect(localStorage.getItem('sidebar-pinned')).toBe('true');

  first.unmount();

  const second = await renderSidebar();
  const restoredSidebar = second.container.querySelector('.ant-layout-sider');
  const restoredSidebarRoot = second.container.querySelector('.ant-sidebar');

  expect(restoredSidebar?.classList.contains('ant-layout-sider-collapsed')).toBe(false);
  expect(restoredSidebarRoot?.getAttribute('style')).toContain('--sider-rail: 220px');
  expect(screen.getByRole('button', { name: 'Pin sidebar' })).not.toBeNull();
});

test('returns to the compact rail after unpinning', async () => {
  const view = await renderSidebar();
  const sidebar = view.container.querySelector('.ant-layout-sider');
  const sidebarRoot = view.container.querySelector('.ant-sidebar');

  fireEvent.mouseEnter(sidebarRoot!);
  fireEvent.click(screen.getByRole('button', { name: 'Pin sidebar' }));
  fireEvent.click(screen.getByRole('button', { name: 'Pin sidebar' }));
  fireEvent.mouseLeave(sidebarRoot!);

  expect(sidebar?.classList.contains('ant-layout-sider-collapsed')).toBe(true);
  expect(sidebarRoot?.getAttribute('style')).toContain('--sider-rail: 72px');
  expect(localStorage.getItem('sidebar-pinned')).toBe('false');
});

test('labels the palette shortcut with the modifier the platform actually uses', async () => {
  const view = await renderSidebar();
  const chip = view.container.querySelector('.sidebar-command-kbd');
  expect(chip?.textContent).toBe('CtrlK');
});
test('opens the full menu as a bottom sheet from the mobile bottom nav', async () => {
  await renderSidebar();
  fireEvent.click(screen.getByRole('button', { name: 'Open menu' }));
  await act(async () => {});

  expect(document.querySelector('.ant-drawer-bottom')).not.toBeNull();
});

test('shows a bottom-nav item for every top-level route and marks the current one', async () => {
  const view = await renderSidebar(['/clients']);
  const items = Array.from(view.container.querySelectorAll<HTMLElement>('.mobile-bottom-item'));
  const navItems = items.filter((item) => !item.classList.contains('mobile-bottom-more'));
  expect(navItems).toHaveLength(12);
  expect(navItems.filter((item) => item.getAttribute('aria-current') === 'page')).toHaveLength(1);
  expect(view.container.querySelector('.mobile-bottom-item.is-active')?.textContent).toContain(
    'Clients',
  );
});

test('allows collapsing the active settings submenu and keeps it collapsed across hash changes', async () => {
  localStorage.setItem('sidebar-pinned', 'true');
  const view = await renderSidebar(['/settings#general']);
  const settingsTitle = submenuTitle(view.container, '/settings')!;
  expect(settingsTitle.getAttribute('aria-expanded')).toBe('true');

  fireEvent.click(settingsTitle);
  await act(async () => {});
  expect(settingsTitle.getAttribute('aria-expanded')).toBe('false');

  // Same-page hash changes (e.g. from Command Palette) must not force the submenu open again.
  await act(async () => {
    view.navigateTo('/settings#security');
  });
  await act(async () => {});
  expect(settingsTitle.getAttribute('aria-expanded')).toBe('false');

  // Entering another submenu route auto-opens its submenu.
  await act(async () => {
    view.navigateTo('/xray#basic');
  });
  await act(async () => {});
  expect(submenuTitle(view.container, '/xray')?.getAttribute('aria-expanded')).toBe('true');
});

test('preserves the active submenu open state across unpinned rail hover collapse and re-expand', async () => {
  const view = await renderSidebar(['/settings#general']);
  const sidebarRoot = view.container.querySelector('.ant-sidebar')!;

  // Let the mount-time :hover sync fire first; jsdom reports :hover as false.
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 200));
  });
  fireEvent.mouseEnter(sidebarRoot);
  await act(async () => {});
  expect(submenuTitle(view.container, '/settings')?.getAttribute('aria-expanded')).toBe('true');

  // Collapsing to the icon rail makes rc-menu emit onOpenChange([]); ignore it while collapsed.
  fireEvent.mouseLeave(sidebarRoot);
  await act(async () => {});
  fireEvent.mouseEnter(sidebarRoot);
  await act(async () => {});
  expect(submenuTitle(view.container, '/settings')?.getAttribute('aria-expanded')).toBe('true');

  // Reset module-level hoveredAcrossRemounts so later tests start unhovered.
  fireEvent.mouseLeave(sidebarRoot);
  await act(async () => {});
});

test('collapses the xray submenu when navigating to sibling XrayPage routes', async () => {
  localStorage.setItem('sidebar-pinned', 'true');
  const view = await renderSidebar(['/xray#basic']);
  const xrayTitle = submenuTitle(view.container, '/xray')!;
  expect(xrayTitle.getAttribute('aria-expanded')).toBe('true');

  await act(async () => {
    view.navigateTo('/outbound');
  });
  await act(async () => {});
  expect(xrayTitle.getAttribute('aria-expanded')).toBe('false');
});

test('collapses a manually expanded submenu when navigating between non-submenu routes', async () => {
  localStorage.setItem('sidebar-pinned', 'true');
  const view = await renderSidebar(['/outbound']);
  const xrayTitle = submenuTitle(view.container, '/xray')!;
  expect(xrayTitle.getAttribute('aria-expanded')).toBe('false');

  fireEvent.click(xrayTitle);
  await act(async () => {});
  expect(xrayTitle.getAttribute('aria-expanded')).toBe('true');

  await act(async () => {
    view.navigateTo('/routing');
  });
  await act(async () => {});
  expect(xrayTitle.getAttribute('aria-expanded')).toBe('false');
});
