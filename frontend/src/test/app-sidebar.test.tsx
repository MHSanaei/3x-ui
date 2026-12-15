import { act, fireEvent, screen } from '@testing-library/react';
import { ConfigProvider } from 'antd';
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

// The mobile drawer slid in from the left even in Persian and Arabic, opposite the
// side its right-aligned menu reads from.
test.each([
  ['ltr', 'left'],
  ['rtl', 'right'],
] as const)('opens the mobile drawer from the %s start side', async (direction, side) => {
  renderWithProviders(
    <ConfigProvider direction={direction}>
      <MemoryRouter>
        <AppSidebar />
      </MemoryRouter>
    </ConfigProvider>,
  );
  await act(async () => {});

  fireEvent.click(screen.getByRole('button', { name: 'Open menu' }));
  await act(async () => {});

  expect(document.querySelector(`.ant-drawer-${side}`)).not.toBeNull();
});

test('allows collapsing the active settings submenu and keeps it collapsed across hash changes', async () => {
  localStorage.setItem('sidebar-pinned', 'true');
  const view = await renderSidebar(['/settings#general']);
  const nav = view.container.querySelector('.sider-nav')!;

  const settingsTitle = nav.querySelector('.ant-menu-submenu-title')!;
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
  const submenuTitles = Array.from(nav.querySelectorAll('.ant-menu-submenu-title'));
  expect(submenuTitles[1].getAttribute('aria-expanded')).toBe('true');
});

test('preserves the active submenu open state across unpinned rail hover collapse and re-expand', async () => {
  const view = await renderSidebar(['/settings#general']);
  const sidebarRoot = view.container.querySelector('.ant-sidebar')!;

  fireEvent.mouseEnter(sidebarRoot);
  await act(async () => {});
  expect(
    view.container
      .querySelector('.sider-nav .ant-menu-submenu-title')
      ?.getAttribute('aria-expanded'),
  ).toBe('true');

  // Collapsing to the icon rail makes rc-menu emit onOpenChange([]); ignore it while collapsed.
  fireEvent.mouseLeave(sidebarRoot);
  await act(async () => {});
  fireEvent.mouseEnter(sidebarRoot);
  await act(async () => {});
  expect(
    view.container
      .querySelector('.sider-nav .ant-menu-submenu-title')
      ?.getAttribute('aria-expanded'),
  ).toBe('true');

  // Reset module-level hoveredAcrossRemounts so later tests start unhovered.
  fireEvent.mouseLeave(sidebarRoot);
  await act(async () => {});
});
