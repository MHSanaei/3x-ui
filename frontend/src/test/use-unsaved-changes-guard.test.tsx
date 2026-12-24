import { StrictMode, useState } from 'react';
import { createMemoryRouter, Link, RouterProvider, useLocation } from 'react-router';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { endPanelSession, PANEL_SESSION_END_EVENT } from '@/api/inboundInvalidation';
import { useUnsavedChangesGuard, type NavigationPredicate } from '@/hooks/useUnsavedChangesGuard';
import SettingsPage from '@/pages/settings/SettingsPage';
import XrayPage from '@/pages/xray/XrayPage';
import { chooseSelectOption, renderWithProviders } from '@/test/test-utils';
import { HttpUtil, Msg } from '@/utils';

const originalLocationDescriptor = Object.getOwnPropertyDescriptor(window, 'location');

function outboundsButton() {
  const button = screen
    .getAllByRole('button', { name: 'Outbounds' })
    .find((element) => !element.closest('.mobile-bottom-nav'));
  if (!button) throw new Error('Outbounds button not found');
  return button;
}

function stubWindowLocation(initialHref = 'http://localhost/panel/settings') {
  const url = new URL(initialHref);
  const replace = vi.fn();
  const state = {
    href: initialHref,
    origin: url.origin,
    protocol: url.protocol,
    pathname: url.pathname,
    search: url.search,
    hash: url.hash,
    replace,
  };
  Object.defineProperty(window, 'location', {
    configurable: true,
    value: state,
  });
  return state;
}

function dispatchBeforeUnload() {
  const event = new Event('beforeunload', { cancelable: true });
  window.dispatchEvent(event);
  return event;
}

function GuardHarness({
  initialDirty = false,
  shouldBlock,
  onGuardedAction,
}: {
  initialDirty?: boolean;
  shouldBlock?: NavigationPredicate;
  onGuardedAction?: () => void;
}) {
  const [dirty, setDirty] = useState(initialDirty);
  const location = useLocation();
  const { modalHolder, confirmLeave } = useUnsavedChangesGuard({ dirty, shouldBlock });

  return (
    <ConfigProvider theme={{ token: { motion: false } }}>
      {modalHolder}
      <div data-testid="path">{location.pathname + location.hash}</div>
      <button type="button" onClick={() => setDirty((d) => !d)}>
        Toggle dirty ({dirty ? 'dirty' : 'clean'})
      </button>
      <button type="button" onClick={() => confirmLeave(() => onGuardedAction?.())}>
        Run guarded action
      </button>
      <Link to="/other">Go other</Link>
      <Link to="/current#tab2">Go hash</Link>
    </ConfigProvider>
  );
}

function xrayResponsePayload() {
  return JSON.stringify({
    xraySetting: {
      log: { loglevel: 'warning' },
      routing: { domainStrategy: 'AsIs', rules: [] },
      inbounds: [],
      outbounds: [{ tag: 'direct', protocol: 'freedom', settings: {} }],
    },
    inboundTags: [],
    clientReverseTags: [],
    outboundTestUrl: 'https://www.google.com/generate_204',
    subscriptionOutbounds: [],
    subscriptionOutboundTags: [],
  });
}

function isOpenDialog(el: HTMLElement | null): el is HTMLElement {
  return el !== null && !el.classList.contains('ant-zoom-leave');
}

function queryOpenDialog(): HTMLElement | null {
  return screen.queryAllByRole('dialog').find(isOpenDialog) ?? null;
}

afterEach(() => {
  if (originalLocationDescriptor) {
    Object.defineProperty(window, 'location', originalLocationDescriptor);
  }
  delete window.X_UI_BASE_PATH;
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}) as Msg<unknown>);
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url: string) => {
    const isList =
      url.includes('/panel/api/inbounds/options') ||
      url.includes('/panel/api/hosts/') ||
      url.endsWith('/fallbacks');
    return new Msg(true, '', isList ? [] : {});
  });
});

describe('useUnsavedChangesGuard', () => {
  it('allows navigation without prompting when clean', async () => {
    const router = createMemoryRouter(
      [
        { path: '/current', element: <GuardHarness initialDirty={false} /> },
        { path: '/other', element: <div data-testid="other">Other page</div> },
      ],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    fireEvent.click(screen.getByRole('link', { name: 'Go other' }));

    await waitFor(() => expect(screen.getByTestId('other')).toBeTruthy());
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('blocks navigation when dirty, stays on cancel, and proceeds on leave', async () => {
    const router = createMemoryRouter(
      [
        { path: '/current', element: <GuardHarness initialDirty={true} /> },
        { path: '/other', element: <div data-testid="other">Other page</div> },
      ],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    fireEvent.click(screen.getByRole('link', { name: 'Go other' }));

    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog).getByText('You have unsaved changes. Leave this page and discard them?'),
    ).toBeTruthy();

    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(screen.getByTestId('path').textContent).toBe('/current');

    fireEvent.click(screen.getByRole('link', { name: 'Go other' }));
    const secondDialog = await screen.findByRole('dialog');
    fireEvent.click(within(secondDialog).getByRole('button', { name: 'Leave' }));

    await waitFor(() => expect(screen.getByTestId('other')).toBeTruthy());
  });

  it('ignores hash-only navigation by default even when dirty', async () => {
    const router = createMemoryRouter(
      [{ path: '/current', element: <GuardHarness initialDirty={true} /> }],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    fireEvent.click(screen.getByRole('link', { name: 'Go hash' }));

    await waitFor(() => expect(screen.getByTestId('path').textContent).toBe('/current#tab2'));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('resets a pending blocker if dirty clears while the dialog is open', async () => {
    const router = createMemoryRouter(
      [
        { path: '/current', element: <GuardHarness initialDirty={true} /> },
        { path: '/other', element: <div data-testid="other">Other page</div> },
      ],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    fireEvent.click(screen.getByRole('link', { name: 'Go other' }));
    await screen.findByRole('dialog');

    fireEvent.click(screen.getByRole('button', { name: /Toggle dirty/ }));

    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(screen.getByTestId('path').textContent).toBe('/current');

    // Verify the blocker is no longer stuck in blocked state after dirty clears.
    fireEvent.click(screen.getByRole('link', { name: 'Go other' }));
    await waitFor(() => expect(screen.getByTestId('other')).toBeTruthy());
  });

  it('registers beforeunload handler only while dirty', () => {
    const router = createMemoryRouter(
      [{ path: '/current', element: <GuardHarness initialDirty={false} /> }],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    const cleanEvent = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(cleanEvent);
    expect(cleanEvent.defaultPrevented).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: /Toggle dirty/ }));

    const dirtyEvent = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(dirtyEvent);
    expect(dirtyEvent.defaultPrevented).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: /Toggle dirty/ }));

    const clearedEvent = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(clearedEvent);
    expect(clearedEvent.defaultPrevented).toBe(false);
  });

  it('drops the beforeunload listener when the panel session ends', () => {
    const router = createMemoryRouter(
      [{ path: '/current', element: <GuardHarness initialDirty={true} /> }],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(<RouterProvider router={router} />);

    const dirtyEvent = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(dirtyEvent);
    expect(dirtyEvent.defaultPrevented).toBe(true);

    // Avoid a post-logout "leave site?" prompt after endPanelSession() destroys the session.
    act(() => {
      endPanelSession();
    });

    const afterLogoutEvent = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(afterLogoutEvent);
    expect(afterLogoutEvent.defaultPrevented).toBe(false);
  });

  it('shows a single confirmation dialog under React StrictMode', async () => {
    const router = createMemoryRouter(
      [
        { path: '/current', element: <GuardHarness initialDirty={true} /> },
        { path: '/other', element: <div data-testid="other">Other page</div> },
      ],
      { initialEntries: ['/current'] },
    );

    renderWithProviders(
      <StrictMode>
        <RouterProvider router={router} />
      </StrictMode>,
    );

    fireEvent.click(screen.getByRole('link', { name: 'Go other' }));

    const dialogs = await waitFor(() => {
      const open = screen.queryAllByRole('dialog').filter(isOpenDialog);
      expect(open.length).toBe(1);
      return open;
    });
    fireEvent.click(within(dialogs[0]).getByRole('button', { name: 'Leave' }));
    await waitFor(() => expect(screen.getByTestId('other')).toBeTruthy());
  });

  it('confirmLeave runs immediately when clean, skips on cancel, runs once on leave, and cleans up on unmount', async () => {
    const action = vi.fn();
    const router = createMemoryRouter(
      [
        {
          path: '/current',
          element: <GuardHarness initialDirty={false} onGuardedAction={action} />,
        },
      ],
      { initialEntries: ['/current'] },
    );

    const view = renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run guarded action' }));
    expect(action).toHaveBeenCalledTimes(1);
    expect(queryOpenDialog()).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /Toggle dirty/ }));
    expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: 'Run guarded action' }));
    const cancelDialog = await screen.findByRole('dialog');
    expect(action).toHaveBeenCalledTimes(1);

    fireEvent.click(within(cancelDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(action).toHaveBeenCalledTimes(1);
    expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: 'Run guarded action' }));
    const leaveDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected leave dialog');
      return d;
    });
    const leaveBtn = within(leaveDialog).getByRole('button', { name: 'Leave' });
    fireEvent.click(leaveBtn);
    fireEvent.click(leaveBtn);
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(action).toHaveBeenCalledTimes(2);

    // Unmounting while dirty removes beforeunload listeners cleanly.
    view.unmount();
    expect(dispatchBeforeUnload().defaultPrevented).toBe(false);
  });

  it('blocks browser back and forward navigation when dirty', async () => {
    const router = createMemoryRouter(
      [
        { path: '/prev', element: <div data-testid="prev">Prev page</div> },
        { path: '/current', element: <GuardHarness initialDirty={true} /> },
        { path: '/next', element: <div data-testid="next">Next page</div> },
      ],
      { initialEntries: ['/prev', '/current', '/next'], initialIndex: 1 },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    await act(async () => {
      void router.navigate(-1);
    });
    const backDialog = await screen.findByRole('dialog');
    fireEvent.click(within(backDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(screen.getByTestId('path').textContent).toBe('/current');

    await act(async () => {
      void router.navigate(1);
    });
    const forwardDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected forward confirmation dialog');
      return d;
    });
    fireEvent.click(within(forwardDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(screen.getByTestId('path').textContent).toBe('/current');

    await act(async () => {
      void router.navigate(-1);
    });
    const backLeaveDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected back leave dialog');
      return d;
    });
    fireEvent.click(within(backLeaveDialog).getByRole('button', { name: 'Leave' }));
    await waitFor(() => expect(screen.getByTestId('prev')).toBeTruthy());
  });
});

describe('XrayPage unsaved changes guard', () => {
  it('preserves draft across sibling xray routes and prompts when leaving the xray group', async () => {
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', xrayResponsePayload());
      return new Msg(true, '', {});
    });
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
      if (url.includes('getOutboundsTraffic') || url.includes('/options')) {
        return new Msg(true, '', []);
      }
      return new Msg(true, '', {});
    });

    const router = createMemoryRouter(
      [
        { path: '/outbound', element: <XrayPage /> },
        { path: '/routing', element: <XrayPage /> },
        { path: '/xray', element: <XrayPage /> },
        { path: '/inbounds', element: <div data-testid="inbounds-page">Inbounds</div> },
      ],
      { initialEntries: ['/outbound'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    const saveBtn = await screen.findByRole('button', { name: 'Save' });
    expect((saveBtn as HTMLButtonElement).disabled).toBe(true);

    // Add an unsaved outbound directly on /outbound.
    fireEvent.click(outboundsButton());
    const addModal = await screen.findByRole('dialog');
    chooseSelectOption('protocol', 'freedom');
    fireEvent.change(within(addModal).getByPlaceholderText('unique-tag'), {
      target: { value: 'draft-exit' },
    });
    fireEvent.click(within(addModal).getByRole('button', { name: 'Create' }));

    await waitFor(() => expect((saveBtn as HTMLButtonElement).disabled).toBe(false));
    expect(screen.getByText('draft-exit')).toBeTruthy();

    // Navigating within sibling Xray routes preserves the draft without prompting.
    await act(async () => {
      await router.navigate('/routing');
    });
    expect(queryOpenDialog()).toBeNull();
    expect(router.state.location.pathname).toBe('/routing');

    await act(async () => {
      await router.navigate('/outbound');
    });
    expect(screen.getByText('draft-exit')).toBeTruthy();
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(
      false,
    );

    // Leaving the Xray route group prompts before discarding unsaved edits.
    await act(async () => {
      void router.navigate('/inbounds');
    });
    const confirmDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected confirmation dialog');
      return d;
    });
    expect(
      within(confirmDialog).getByText(
        'You have unsaved changes. Leave this page and discard them?',
      ),
    ).toBeTruthy();

    fireEvent.click(within(confirmDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(router.state.location.pathname).toBe('/outbound');
    expect(screen.getByText('draft-exit')).toBeTruthy();

    await act(async () => {
      void router.navigate('/inbounds');
    });
    const secondConfirm = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected second confirmation dialog');
      return d;
    });
    fireEvent.click(within(secondConfirm).getByRole('button', { name: 'Leave' }));
    await waitFor(() => expect(screen.getByTestId('inbounds-page')).toBeTruthy());
  }, 15_000);

  it('guards dirty logout on desktop and mobile sidebar and keeps clean logout immediate', async () => {
    window.X_UI_BASE_PATH = '/secret/';
    const loc = stubWindowLocation('http://localhost/secret/panel/outbound');
    const postSpy = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', xrayResponsePayload());
      return new Msg(true, '', {});
    });
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
      if (url.includes('getOutboundsTraffic') || url.includes('/options')) {
        return new Msg(true, '', []);
      }
      return new Msg(true, '', {});
    });

    const onSessionEnd = vi.fn();
    window.addEventListener(PANEL_SESSION_END_EVENT, onSessionEnd);

    try {
      // Clean logout proceeds immediately without a confirmation modal.
      const cleanRouter = createMemoryRouter([{ path: '/outbound', element: <XrayPage /> }], {
        initialEntries: ['/outbound'],
      });
      const cleanView = renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <RouterProvider router={cleanRouter} />
        </ConfigProvider>,
      );
      const cleanSave = await screen.findByRole('button', { name: 'Save' });
      expect((cleanSave as HTMLButtonElement).disabled).toBe(true);

      const cleanLogout = cleanView.container.querySelector('.sider-utility .ant-menu-item');
      expect(cleanLogout).toBeTruthy();
      fireEvent.click(cleanLogout!);

      await waitFor(() => expect(postSpy).toHaveBeenCalledWith('/logout'));
      expect(queryOpenDialog()).toBeNull();
      expect(onSessionEnd).toHaveBeenCalledTimes(1);
      expect(loc.href).toBe('/secret/');
      cleanView.unmount();

      // Dirty logout prompts on desktop and mobile drawer; Cancel retains draft, Leave logs out once.
      postSpy.mockClear();
      onSessionEnd.mockClear();
      loc.href = 'http://localhost/secret/panel/outbound';

      const dirtyRouter = createMemoryRouter([{ path: '/outbound', element: <XrayPage /> }], {
        initialEntries: ['/outbound'],
      });
      const dirtyView = renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <RouterProvider router={dirtyRouter} />
        </ConfigProvider>,
      );
      const saveBtn = await screen.findByRole('button', { name: 'Save' });
      fireEvent.click(outboundsButton());
      const addModal = await screen.findByRole('dialog');
      chooseSelectOption('protocol', 'freedom');
      fireEvent.change(within(addModal).getByPlaceholderText('unique-tag'), {
        target: { value: 'draft-logout' },
      });
      fireEvent.click(within(addModal).getByRole('button', { name: 'Create' }));
      await waitFor(() => expect((saveBtn as HTMLButtonElement).disabled).toBe(false));
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

      const desktopLogout = dirtyView.container.querySelector('.sider-utility .ant-menu-item');
      expect(desktopLogout).toBeTruthy();
      fireEvent.click(desktopLogout!);

      const cancelDialog = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected dirty logout confirmation');
        return d;
      });
      expect(onSessionEnd).not.toHaveBeenCalled();
      expect(postSpy).not.toHaveBeenCalledWith('/logout');
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

      fireEvent.click(within(cancelDialog).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(queryOpenDialog()).toBeNull());
      expect(screen.getByText('draft-logout')).toBeTruthy();
      expect(onSessionEnd).not.toHaveBeenCalled();
      expect(postSpy).not.toHaveBeenCalledWith('/logout');
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

      // Mobile drawer logout routes through the same guarded logout branch.
      fireEvent.click(screen.getByRole('button', { name: 'Open menu' }));
      const drawerLogout = await waitFor(() => {
        const item = document.querySelector('.drawer-utility .ant-menu-item');
        if (!item) throw new Error('Expected drawer logout item');
        return item;
      });
      fireEvent.click(drawerLogout);

      const leaveDialog = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected drawer logout confirmation');
        return d;
      });
      fireEvent.click(within(leaveDialog).getByRole('button', { name: 'Leave' }));

      await waitFor(() => expect(loc.href).toBe('/secret/'));
      expect(onSessionEnd).toHaveBeenCalledTimes(1);
      expect(postSpy.mock.calls.filter(([url]) => url === '/logout')).toHaveLength(1);
      // Session termination removes beforeunload so no second native warning appears on redirect.
      expect(dispatchBeforeUnload().defaultPrevented).toBe(false);
    } finally {
      window.removeEventListener(PANEL_SESSION_END_EVENT, onSessionEnd);
    }
  }, 15_000);

  it('preserves sibling xray routes and blocks external exit under a custom router basename', async () => {
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/xray/') return new Msg(true, '', xrayResponsePayload());
      return new Msg(true, '', {});
    });
    vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
      if (url.includes('getOutboundsTraffic') || url.includes('/options')) {
        return new Msg(true, '', []);
      }
      return new Msg(true, '', {});
    });

    const router = createMemoryRouter(
      [
        { path: '/outbound', element: <XrayPage /> },
        { path: '/routing', element: <XrayPage /> },
        { path: '/xray', element: <XrayPage /> },
        { path: '/inbounds', element: <div data-testid="inbounds-page">Inbounds</div> },
      ],
      {
        basename: '/custom/panel',
        initialEntries: ['/custom/panel/outbound'],
      },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    const saveBtn = await screen.findByRole('button', { name: 'Save' });
    fireEvent.click(outboundsButton());
    const addModal = await screen.findByRole('dialog');
    chooseSelectOption('protocol', 'freedom');
    fireEvent.change(within(addModal).getByPlaceholderText('unique-tag'), {
      target: { value: 'basename-draft' },
    });
    fireEvent.click(within(addModal).getByRole('button', { name: 'Create' }));
    await waitFor(() => expect((saveBtn as HTMLButtonElement).disabled).toBe(false));

    await act(async () => {
      await router.navigate('/routing');
    });
    expect(queryOpenDialog()).toBeNull();
    expect(router.state.location.pathname).toBe('/custom/panel/routing');

    await act(async () => {
      await router.navigate('/xray');
    });
    expect(queryOpenDialog()).toBeNull();
    expect(router.state.location.pathname).toBe('/custom/panel/xray');

    await act(async () => {
      void router.navigate('/inbounds');
    });
    const confirmDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected basename exit dialog');
      return d;
    });
    fireEvent.click(within(confirmDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(router.state.location.pathname).toBe('/custom/panel/xray');

    await act(async () => {
      void router.navigate('/inbounds');
    });
    const leaveDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected basename leave dialog');
      return d;
    });
    fireEvent.click(within(leaveDialog).getByRole('button', { name: 'Leave' }));
    await waitFor(() => expect(screen.getByTestId('inbounds-page')).toBeTruthy());
  }, 15_000);
});

describe('SettingsPage unsaved changes guard', () => {
  it('allows hash tab switches and prompts before leaving with unsaved changes', async () => {
    vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/setting/all') {
        return new Msg(true, '', { webListen: '0.0.0.0', webPort: 2053, webBasePath: '/' });
      }
      return new Msg(true, '', {});
    });

    const router = createMemoryRouter(
      [
        { path: '/settings', element: <SettingsPage /> },
        { path: '/inbounds', element: <div data-testid="inbounds-page">Inbounds</div> },
      ],
      { initialEntries: ['/settings'] },
    );

    renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    const listenInput = await screen.findByDisplayValue('0.0.0.0');
    fireEvent.change(listenInput, { target: { value: '127.0.0.1' } });

    const saveBtn = screen.getByRole('button', { name: 'Save' });
    await waitFor(() => expect((saveBtn as HTMLButtonElement).disabled).toBe(false));

    // In-page hash switches do not unmount SettingsPage or trigger a prompt.
    await act(async () => {
      await router.navigate('/settings#telegram');
    });
    expect(queryOpenDialog()).toBeNull();
    expect(router.state.location.hash).toBe('#telegram');

    // Navigating to another route prompts before discarding settings edits.
    await act(async () => {
      void router.navigate('/inbounds');
    });
    const confirmDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected settings confirmation dialog');
      return d;
    });
    expect(
      within(confirmDialog).getByText(
        'You have unsaved changes. Leave this page and discard them?',
      ),
    ).toBeTruthy();

    fireEvent.click(within(confirmDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(router.state.location.pathname).toBe('/settings');

    await act(async () => {
      void router.navigate('/inbounds');
    });
    const secondConfirm = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected second settings confirmation dialog');
      return d;
    });
    fireEvent.click(within(secondConfirm).getByRole('button', { name: 'Leave' }));
    await waitFor(() => expect(screen.getByTestId('inbounds-page')).toBeTruthy());
  }, 15_000);

  it('guards dirty credential changes before mutation or 2FA and removes beforeunload only after session end', async () => {
    window.X_UI_BASE_PATH = '/secret/';
    const loc = stubWindowLocation('http://localhost/secret/panel/settings');
    let updateShouldSucceed = false;
    const postSpy = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url) => {
      if (url === '/panel/api/setting/all') {
        return new Msg(true, '', { webListen: '0.0.0.0', webPort: 2053, webBasePath: '/' });
      }
      if (url === '/panel/api/setting/updateUser') {
        return updateShouldSucceed
          ? new Msg(true, '', {})
          : new Msg(false, 'wrong current password', null);
      }
      return new Msg(true, '', {});
    });

    const onSessionEnd = vi.fn();
    window.addEventListener(PANEL_SESSION_END_EVENT, onSessionEnd);

    try {
      const router = createMemoryRouter([{ path: '/settings', element: <SettingsPage /> }], {
        initialEntries: ['/settings'],
      });
      const firstView = renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <RouterProvider router={router} />
        </ConfigProvider>,
      );

      const listenInput = await screen.findByDisplayValue('0.0.0.0');
      fireEvent.change(listenInput, { target: { value: '127.0.0.1' } });
      await waitFor(() =>
        expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(
          false,
        ),
      );
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

      await act(async () => {
        await router.navigate('/settings#security');
      });
      expect(queryOpenDialog()).toBeNull();

      // Cancel must abort before any updateUser mutation or session termination.
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
      const cancelDialog = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected credential discard confirmation');
        return d;
      });
      expect(postSpy).not.toHaveBeenCalledWith('/panel/api/setting/updateUser', expect.anything());
      fireEvent.click(within(cancelDialog).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(queryOpenDialog()).toBeNull());
      expect(postSpy).not.toHaveBeenCalledWith('/panel/api/setting/updateUser', expect.anything());
      expect(postSpy).not.toHaveBeenCalledWith('/logout');
      expect(onSessionEnd).not.toHaveBeenCalled();
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);
      expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(
        false,
      );

      // Failed updateUser keeps beforeunload active and does not end the session.
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
      const failLeaveDialog = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected credential leave confirmation');
        return d;
      });
      fireEvent.click(within(failLeaveDialog).getByRole('button', { name: 'Leave' }));
      await waitFor(() =>
        expect(postSpy).toHaveBeenCalledWith('/panel/api/setting/updateUser', expect.anything()),
      );
      await waitFor(() => expect(queryOpenDialog()).toBeNull());
      const readyConfirmBtn = await screen.findByRole('button', { name: 'Confirm' });
      expect(onSessionEnd).not.toHaveBeenCalled();
      expect(postSpy).not.toHaveBeenCalledWith('/logout');
      expect(loc.replace).not.toHaveBeenCalled();
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

      // Successful updateUser ends the session, removes beforeunload, logs out, and redirects.
      updateShouldSucceed = true;
      fireEvent.click(readyConfirmBtn);
      const successLeaveDialog = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected second credential leave confirmation');
        return d;
      });
      fireEvent.click(within(successLeaveDialog).getByRole('button', { name: 'Leave' }));
      await waitFor(() => expect(loc.replace).toHaveBeenCalledWith('/secret/'));
      expect(onSessionEnd).toHaveBeenCalledTimes(1);
      expect(postSpy.mock.calls.filter(([url]) => url === '/logout')).toHaveLength(1);
      expect(dispatchBeforeUnload().defaultPrevented).toBe(false);
      firstView.unmount();

      // With 2FA enabled, confirmation appears before opening the 2FA modal.
      postSpy.mockClear();
      onSessionEnd.mockClear();
      loc.replace.mockClear();
      postSpy.mockImplementation(async (url) => {
        if (url === '/panel/api/setting/all') {
          return new Msg(true, '', {
            webListen: '0.0.0.0',
            webPort: 2053,
            webBasePath: '/',
            twoFactorEnable: true,
          });
        }
        return new Msg(true, '', {});
      });

      const tfaRouter = createMemoryRouter([{ path: '/settings', element: <SettingsPage /> }], {
        initialEntries: ['/settings'],
      });
      renderWithProviders(
        <ConfigProvider theme={{ token: { motion: false } }}>
          <RouterProvider router={tfaRouter} />
        </ConfigProvider>,
      );

      const tfaListenInput = await screen.findByDisplayValue('0.0.0.0');
      fireEvent.change(tfaListenInput, { target: { value: '127.0.0.2' } });
      await waitFor(() =>
        expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(
          false,
        ),
      );

      await act(async () => {
        await tfaRouter.navigate('/settings#security');
      });

      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
      const tfaGuardCancel = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected pre-2FA unsaved confirmation');
        return d;
      });
      expect(
        within(tfaGuardCancel).getByText(
          'You have unsaved changes. Leave this page and discard them?',
        ),
      ).toBeTruthy();
      fireEvent.click(within(tfaGuardCancel).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(queryOpenDialog()).toBeNull());
      expect(postSpy).not.toHaveBeenCalledWith('/panel/api/setting/updateUser', expect.anything());

      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
      const tfaGuardLeave = await waitFor(() => {
        const d = queryOpenDialog();
        if (!d) throw new Error('Expected pre-2FA leave confirmation');
        return d;
      });
      fireEvent.click(within(tfaGuardLeave).getByRole('button', { name: 'Leave' }));

      const tfaDialog = await waitFor(() => {
        const dialogs = screen.queryAllByRole('dialog').filter(isOpenDialog);
        const match = dialogs.find((d) => within(d).queryByRole('textbox'));
        if (!match) throw new Error('Expected 2FA confirmation modal');
        return match;
      });
      // Session has not ended yet while awaiting 2FA confirmation.
      expect(dispatchBeforeUnload().defaultPrevented).toBe(true);
      expect(postSpy).not.toHaveBeenCalledWith('/panel/api/setting/updateUser', expect.anything());

      fireEvent.change(within(tfaDialog).getByRole('textbox'), { target: { value: '123456' } });
      fireEvent.click(within(tfaDialog).getByRole('button', { name: 'Confirm' }));

      await waitFor(() => expect(loc.replace).toHaveBeenCalledWith('/secret/'));
      expect(postSpy).toHaveBeenCalledWith(
        '/panel/api/setting/updateUser',
        expect.objectContaining({ twoFactorCode: '123456' }),
      );
      expect(onSessionEnd).toHaveBeenCalledTimes(1);
      expect(dispatchBeforeUnload().defaultPrevented).toBe(false);
    } finally {
      window.removeEventListener(PANEL_SESSION_END_EVENT, onSessionEnd);
    }
  }, 15_000);

  it('guards dirty logout on SettingsPage and distinguishes failed save from successful save', async () => {
    window.X_UI_BASE_PATH = '/secret/';
    const loc = stubWindowLocation('http://localhost/secret/panel/settings');
    let savedListen = '0.0.0.0';
    let saveShouldSucceed = false;
    const postSpy = vi.spyOn(HttpUtil, 'post').mockImplementation(async (url, body) => {
      if (url === '/panel/api/setting/all') {
        return new Msg(true, '', { webListen: savedListen, webPort: 2053, webBasePath: '/' });
      }
      if (url === '/panel/api/setting/update') {
        if (!saveShouldSucceed) return new Msg(false, 'save rejected', null);
        savedListen = String((body as { webListen?: string })?.webListen ?? savedListen);
        return new Msg(true, '', {});
      }
      return new Msg(true, '', {});
    });

    const router = createMemoryRouter(
      [
        { path: '/settings', element: <SettingsPage /> },
        { path: '/inbounds', element: <div data-testid="inbounds-page">Inbounds</div> },
      ],
      { initialEntries: ['/settings'] },
    );

    const view = renderWithProviders(
      <ConfigProvider theme={{ token: { motion: false } }}>
        <RouterProvider router={router} />
      </ConfigProvider>,
    );

    const listenInput = await screen.findByDisplayValue('0.0.0.0');
    fireEvent.change(listenInput, { target: { value: '127.0.0.1' } });
    const saveBtn = screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement;
    await waitFor(() => expect(saveBtn.disabled).toBe(false));

    // Failed save must leave the draft dirty and keep logout, navigation, and beforeunload guarded.
    fireEvent.click(saveBtn);
    await waitFor(() =>
      expect(postSpy).toHaveBeenCalledWith('/panel/api/setting/update', expect.anything()),
    );
    expect(saveBtn.disabled).toBe(false);
    expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

    const logoutItem = view.container.querySelector('.sider-utility .ant-menu-item');
    expect(logoutItem).toBeTruthy();
    fireEvent.click(logoutItem!);
    const logoutDialog = await waitFor(() => {
      const d = queryOpenDialog();
      if (!d) throw new Error('Expected dirty settings logout dialog');
      return d;
    });
    fireEvent.click(within(logoutDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(queryOpenDialog()).toBeNull());
    expect(postSpy).not.toHaveBeenCalledWith('/logout');
    expect(loc.href).toBe('http://localhost/secret/panel/settings');
    expect((screen.getByDisplayValue('127.0.0.1') as HTMLInputElement).value).toBe('127.0.0.1');

    // Successful save clears dirty state and allows navigation without prompting.
    saveShouldSucceed = true;
    fireEvent.click(saveBtn);
    await waitFor(() => expect(saveBtn.disabled).toBe(true));
    expect(dispatchBeforeUnload().defaultPrevented).toBe(false);

    await act(async () => {
      await router.navigate('/inbounds');
    });
    expect(queryOpenDialog()).toBeNull();
    expect(screen.getByTestId('inbounds-page')).toBeTruthy();
  });
});
