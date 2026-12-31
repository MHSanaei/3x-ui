import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { PANEL_SESSION_END_EVENT } from '@/api/inboundInvalidation';
import AppSidebar from '@/layouts/AppSidebar';
import type { AllSetting } from '@/models/setting';
import SecurityTab from '@/pages/settings/SecurityTab';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

vi.mock('@/api/queries/useAllSettings', () => ({
  useAllSettings: () => ({ allSetting: {} }),
}));

const originalLocation = Object.getOwnPropertyDescriptor(window, 'location')!;
const wentTo = vi.fn();
const sessionEnded = vi.fn();

beforeEach(() => {
  Object.defineProperty(window, 'location', {
    configurable: true,
    value: {
      ...window.location,
      replace: wentTo,
      set href(url: string) {
        wentTo(url);
      },
    },
  });
  window.X_UI_BASE_PATH = '/panel-path/';
  window.addEventListener(PANEL_SESSION_END_EVENT, sessionEnded);
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
});

afterEach(() => {
  Object.defineProperty(window, 'location', originalLocation);
  delete window.X_UI_BASE_PATH;
  window.removeEventListener(PANEL_SESSION_END_EVENT, sessionEnded);
  vi.restoreAllMocks();
  wentTo.mockReset();
  sessionEnded.mockReset();
});

async function logOutFromTheSidebar() {
  renderWithProviders(
    <MemoryRouter>
      <AppSidebar />
    </MemoryRouter>,
  );
  await act(async () => {});
  fireEvent.click(screen.getByRole('menuitem', { name: /Log Out/ }));
}

async function changeTheCredentials() {
  render(
    <SecurityTab allSetting={{} as AllSetting} updateSetting={vi.fn()} saveSetting={vi.fn()} />,
  );
  await act(async () => {});
  fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
}

describe.each([
  ['the sidebar', logOutFromTheSidebar],
  ['a change of the credentials', changeTheCredentials],
])('signing out from %s', (_, signOutThere) => {
  function answerLogout(success: boolean) {
    return vi
      .spyOn(HttpUtil, 'post')
      .mockImplementation(async (url) => new Msg(url !== '/logout' || success));
  }

  it('leaves for the login page once the panel ended the session', async () => {
    answerLogout(true);
    await signOutThere();
    await waitFor(() => expect(wentTo).toHaveBeenCalledExactlyOnceWith('/panel-path/'));
    expect(sessionEnded).toHaveBeenCalledOnce();
  });

  it('stays where it is when the session could not be ended', async () => {
    const post = answerLogout(false);
    await signOutThere();
    await waitFor(() => expect(post).toHaveBeenCalledWith('/logout'));
    await act(async () => {});
    expect(wentTo).not.toHaveBeenCalled();
    expect(sessionEnded).not.toHaveBeenCalled();
  });
});
