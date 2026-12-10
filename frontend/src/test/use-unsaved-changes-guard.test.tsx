import { StrictMode, useState } from 'react';
import { createMemoryRouter, Link, RouterProvider, useLocation } from 'react-router';
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { ConfigProvider } from 'antd';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { endPanelSession } from '@/api/inboundInvalidation';
import { useUnsavedChangesGuard, type NavigationPredicate } from '@/hooks/useUnsavedChangesGuard';
import SettingsPage from '@/pages/settings/SettingsPage';
import XrayPage from '@/pages/xray/XrayPage';
import { chooseSelectOption, renderWithProviders } from '@/test/test-utils';
import { HttpUtil, Msg } from '@/utils';

function GuardHarness({
  initialDirty = false,
  shouldBlock,
}: {
  initialDirty?: boolean;
  shouldBlock?: NavigationPredicate;
}) {
  const [dirty, setDirty] = useState(initialDirty);
  const location = useLocation();
  const modalHolder = useUnsavedChangesGuard({ dirty, shouldBlock });

  return (
    <ConfigProvider theme={{ token: { motion: false } }}>
      {modalHolder}
      <div data-testid="path">{location.pathname + location.hash}</div>
      <button type="button" onClick={() => setDirty((d) => !d)}>
        Toggle dirty ({dirty ? 'dirty' : 'clean'})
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
    fireEvent.click(screen.getByRole('button', { name: 'Outbounds' }));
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
  });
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
  });
});
