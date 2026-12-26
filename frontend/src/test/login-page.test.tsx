import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import i18next from 'i18next';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import enUS from '../../../internal/web/translation/en-US.json';
import faIR from '../../../internal/web/translation/fa-IR.json';
import ruRU from '../../../internal/web/translation/ru-RU.json';
import * as passkeys from '@/api/passkeys';
import LoginPage from '@/pages/login/LoginPage';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

function mockLoginEndpoints(twoFactorEnabled: boolean, loginSucceeds = false) {
  return vi.spyOn(HttpUtil, 'post').mockImplementation(async (url: string) => {
    if (url === '/getTwoFactorEnable') {
      return new Msg(true, '', twoFactorEnabled);
    }
    if (url === '/login') {
      return new Msg(loginSucceeds, '');
    }
    return new Msg(true, '', {});
  });
}

async function renderLoginPage(twoFactorEnabled = false) {
  const postSpy = mockLoginEndpoints(twoFactorEnabled);
  const view = renderWithProviders(<LoginPage />);
  await screen.findByRole('button', { name: enUS.login });
  return { ...view, postSpy };
}

beforeEach(async () => {
  localStorage.clear();
  document.cookie = 'lang=en-US; path=/';
  if (!i18next.hasResourceBundle('ru-RU', 'translation')) {
    i18next.addResourceBundle('ru-RU', 'translation', ruRU, true, true);
  }
  if (!i18next.hasResourceBundle('fa-IR', 'translation')) {
    i18next.addResourceBundle('fa-IR', 'translation', faIR, true, true);
  }
  if (i18next.language !== 'en-US') {
    await act(async () => {
      await i18next.changeLanguage('en-US');
    });
  }
});

afterEach(async () => {
  vi.useRealTimers();
  document.body.className = '';
  document.documentElement.style.colorScheme = '';
  document.documentElement.removeAttribute('data-theme');
  document.cookie = 'lang=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/';
  if (i18next.language !== 'en-US') {
    await act(async () => {
      await i18next.changeLanguage('en-US');
    });
  }
});

describe('LoginPage', () => {
  it('keeps the translated heading, input values, and focus stable while idle across past headline intervals', async () => {
    vi.useFakeTimers();
    let view: ReturnType<typeof renderWithProviders> | undefined;
    try {
      const postSpy = mockLoginEndpoints(false);
      view = renderWithProviders(<LoginPage />);
      expect(postSpy).toHaveBeenNthCalledWith(1, '/getTwoFactorEnable');

      await act(async () => {
        await postSpy.mock.results[0].value;
      });

      const title = i18next.t('pages.login.title');
      const heading = screen.getByRole('heading', { level: 2 });
      const headingBold = heading.querySelector('b');
      const usernameInput = screen.getByPlaceholderText(enUS.username) as HTMLInputElement;
      const passwordInput = screen.getByPlaceholderText(enUS.password) as HTMLInputElement;

      expect(heading.textContent).toBe(title);
      expect(headingBold).not.toBeNull();

      fireEvent.change(usernameInput, { target: { value: 'admin-user' } });
      fireEvent.change(passwordInput, { target: { value: 's3cret-pass' } });
      act(() => {
        passwordInput.focus();
      });
      expect(document.activeElement).toBe(passwordInput);

      // Advance past three previous 2000ms headline swap intervals.
      for (let step = 0; step < 3; step += 1) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(2500);
        });

        const currentHeading = screen.getByRole('heading', { level: 2 });
        const currentUsername = screen.getByPlaceholderText(enUS.username) as HTMLInputElement;
        const currentPassword = screen.getByPlaceholderText(enUS.password) as HTMLInputElement;

        expect(currentHeading.textContent).toBe(title);
        expect(currentHeading).toBe(heading);
        expect(currentHeading.querySelector('b')).toBe(headingBold);
        expect(currentUsername).toBe(usernameInput);
        expect(currentPassword).toBe(passwordInput);
        expect(currentUsername.value).toBe('admin-user');
        expect(currentPassword.value).toBe('s3cret-pass');
        expect(document.activeElement).toBe(currentPassword);
      }
    } finally {
      try {
        view?.unmount();
      } finally {
        vi.useRealTimers();
      }
    }
  });

  it('supports pasting into username, password, and 2FA fields', async () => {
    const user = userEvent.setup();
    await renderLoginPage(true);

    const usernameInput = screen.getByPlaceholderText(enUS.username) as HTMLInputElement;
    const passwordInput = screen.getByPlaceholderText(enUS.password) as HTMLInputElement;
    const twoFactorInput = screen.getByPlaceholderText(enUS.twoFactorCode) as HTMLInputElement;

    expect(usernameInput.getAttribute('autocomplete')).toBe('username');
    expect(passwordInput.getAttribute('autocomplete')).toBe('current-password');
    expect(twoFactorInput.getAttribute('autocomplete')).toBe('one-time-code');

    await user.click(usernameInput);
    await user.paste('pasted-admin');
    await user.click(passwordInput);
    await user.paste('pasted-password-!@#');
    await user.click(twoFactorInput);
    await user.paste('654321');

    expect(usernameInput.value).toBe('pasted-admin');
    expect(passwordInput.value).toBe('pasted-password-!@#');
    expect(twoFactorInput.value).toBe('654321');
  });

  it('renders the 2FA input only when /getTwoFactorEnable returns true', async () => {
    const disabled = await renderLoginPage(false);
    expect(screen.queryByPlaceholderText(enUS.twoFactorCode)).toBeNull();
    disabled.unmount();

    await renderLoginPage(true);
    expect(screen.getByPlaceholderText(enUS.twoFactorCode)).not.toBeNull();
  });

  it('starts device verification without submitting the password form when TOTP is enabled', async () => {
    const support = vi.spyOn(passkeys, 'supportsPasskeys', 'get').mockReturnValue(true);
    const signIn = vi.spyOn(passkeys, 'signInWithPasskey').mockResolvedValue(false);
    try {
      const user = userEvent.setup();
      const { postSpy } = await renderLoginPage(true);
      expect((screen.getByPlaceholderText(enUS.twoFactorCode) as HTMLInputElement).value).toBe('');
      await user.click(screen.getByRole('button', { name: enUS.passkeys.login }));
      expect(signIn).toHaveBeenCalledExactlyOnceWith();
      expect(postSpy.mock.calls.map(([url]) => url)).not.toContain('/login');
    } finally {
      signIn.mockRestore();
      support.mockRestore();
    }
  });

  it('submits the existing login payload with and without 2FA', async () => {
    const user = userEvent.setup();
    const { postSpy, unmount } = await renderLoginPage(false);

    await user.type(screen.getByPlaceholderText(enUS.username), 'alice');
    await user.type(screen.getByPlaceholderText(enUS.password), 'hunter2');
    await user.click(screen.getByRole('button', { name: enUS.login }));

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('/login', {
        username: 'alice',
        password: 'hunter2',
        twoFactorCode: '',
      });
    });
    unmount();

    const with2FA = await renderLoginPage(true);
    await user.type(screen.getByPlaceholderText(enUS.username), 'bob');
    await user.type(screen.getByPlaceholderText(enUS.password), 'correct-horse');
    await user.type(screen.getByPlaceholderText(enUS.twoFactorCode), '123456');
    await user.click(screen.getByRole('button', { name: enUS.login }));

    await waitFor(() => {
      expect(with2FA.postSpy).toHaveBeenCalledWith('/login', {
        username: 'bob',
        password: 'correct-horse',
        twoFactorCode: '123456',
      });
    });
  });

  it.each([
    { outcome: 'reloads the requested page after a successful login', succeeds: true, reloads: 1 },
    { outcome: 'stays on the form after a rejected login', succeeds: false, reloads: 0 },
  ])('$outcome', async ({ succeeds, reloads }) => {
    const originalLocation = Object.getOwnPropertyDescriptor(window, 'location')!;
    const requested = 'http://localhost/secret/panel/settings?tab=1#security';
    const reload = vi.fn();
    const location = { href: requested, reload };
    Object.defineProperty(window, 'location', { configurable: true, value: location });
    try {
      const user = userEvent.setup();
      mockLoginEndpoints(false, succeeds);
      renderWithProviders(<LoginPage />);
      const submit = await screen.findByRole('button', { name: enUS.login });
      await user.type(screen.getByPlaceholderText(enUS.username), 'alice');
      await user.type(screen.getByPlaceholderText(enUS.password), 'hunter2');
      await user.click(submit);

      await waitFor(() => expect(HttpUtil.post).toHaveBeenCalledWith('/login', expect.anything()));
      await waitFor(() => expect(submit.className).not.toContain('loading'));
      expect(reload).toHaveBeenCalledTimes(reloads);
      expect(location.href).toBe(requested);
    } finally {
      Object.defineProperty(window, 'location', originalLocation);
    }
  });

  it('updates the static heading immediately when the language changes without a timer', async () => {
    await renderLoginPage(false);

    const heading = screen.getByRole('heading', { level: 2 });
    expect(heading.textContent).toBe(enUS.pages.login.title);

    await act(async () => {
      await i18next.changeLanguage('ru-RU');
    });
    expect(heading.textContent).toBe(ruRU.pages.login.title);

    await act(async () => {
      await i18next.changeLanguage('fa-IR');
    });
    expect(heading.textContent).toBe(faIR.pages.login.title);
  });

  it('switches themes via the existing ThemeProvider controls', async () => {
    const { container } = await renderLoginPage(false);

    const root = container.querySelector('.login-app') as HTMLElement;
    const themeBtn = document.getElementById('login-theme-cycle') as HTMLButtonElement;
    expect(root).not.toBeNull();
    expect(themeBtn).not.toBeNull();

    // Default ThemeProvider state is dark; cycling steps dark -> ultra-dark -> system -> light -> dark.
    expect(root.classList.contains('is-dark')).toBe(true);
    expect(root.classList.contains('is-ultra')).toBe(false);

    try {
      fireEvent.click(themeBtn);
      expect(root.classList.contains('is-dark')).toBe(true);
      expect(root.classList.contains('is-ultra')).toBe(true);

      fireEvent.click(themeBtn);
      expect(localStorage.getItem('theme-mode')).toBe('system');

      fireEvent.click(themeBtn);
      expect(root.classList.contains('is-dark')).toBe(false);
      expect(root.classList.contains('is-ultra')).toBe(false);

      fireEvent.click(themeBtn);
      expect(root.classList.contains('is-dark')).toBe(true);
      expect(root.classList.contains('is-ultra')).toBe(false);
    } finally {
      fireEvent.mouseLeave(themeBtn);
    }
  });
});
