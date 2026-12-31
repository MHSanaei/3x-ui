import {
  createContext,
  useCallback,
  useContext,
  useLayoutEffect,
  useMemo,
  useState,
  useSyncExternalStore,
} from 'react';
import type { ReactNode } from 'react';
import { theme as antdTheme } from 'antd';
import type { ThemeConfig } from 'antd';

export type ThemeMode = 'light' | 'dark' | 'system';

const STORAGE_MODE = 'theme-mode';
// Written alongside `theme-mode` because older panel builds and third-party
// scripts still read the boolean.
const STORAGE_DARK = 'dark-mode';
const STORAGE_ULTRA = 'isUltraDarkThemeEnabled';
const SCHEME_QUERY = '(prefers-color-scheme: dark)';

function readBool(key: string, fallback: boolean): boolean {
  const raw = localStorage.getItem(key);
  if (raw === null) return fallback;
  return raw === 'true';
}

function systemPrefersDark(): boolean {
  try {
    return window.matchMedia(SCHEME_QUERY).matches;
  } catch {
    return false;
  }
}

function subscribeSystemScheme(onChange: () => void): () => void {
  const mql = window.matchMedia(SCHEME_QUERY);
  mql.addEventListener('change', onChange);
  return () => mql.removeEventListener('change', onChange);
}

/** Reads a stored preference, falling back to the legacy boolean panels wrote. */
function parseStoredMode(raw: string | null, legacyDark: boolean): ThemeMode {
  if (raw === 'light' || raw === 'dark' || raw === 'system') return raw;
  return legacyDark ? 'dark' : 'light';
}

function readMode(): ThemeMode {
  try {
    return parseStoredMode(localStorage.getItem(STORAGE_MODE), readBool(STORAGE_DARK, true));
  } catch {
    return 'dark';
  }
}

function readUltra(): boolean {
  try {
    return readBool(STORAGE_ULTRA, false);
  } catch {
    return false;
  }
}

function resolveDark(mode: ThemeMode, systemDark: boolean): boolean {
  return mode === 'system' ? systemDark : mode === 'dark';
}

/** Ultra dark rides on dark, so leaving system always lands on light. */
function nextTheme(mode: ThemeMode, isUltra: boolean): { mode: ThemeMode; ultra: boolean } {
  if (mode === 'light') return { mode: 'dark', ultra: false };
  if (mode === 'dark') {
    return isUltra ? { mode: 'system', ultra: false } : { mode: 'dark', ultra: true };
  }
  return { mode: 'light', ultra: false };
}

/** i18n key naming the current mode, used for the toggle's label and tooltip. */
export function themeModeKey(mode: ThemeMode, isUltra: boolean): string {
  if (mode === 'system') return 'menu.themeSystem';
  if (mode === 'light') return 'menu.themeLight';
  return isUltra ? 'menu.themeUltraDark' : 'menu.themeDark';
}

function applyDom(isDark: boolean, isUltra: boolean) {
  document.body.classList.remove('dark', 'light');
  document.body.classList.add(isDark ? 'dark' : 'light');
  // Native scrollbars read color-scheme, not the body class.
  document.documentElement.style.colorScheme = isDark ? 'dark' : 'light';
  if (isUltra) {
    document.documentElement.setAttribute('data-theme', 'ultra-dark');
  } else {
    document.documentElement.removeAttribute('data-theme');
  }
  const msg = document.getElementById('message');
  if (msg) {
    msg.classList.remove('dark', 'light');
    msg.classList.add(isDark ? 'dark' : 'light');
  }
}

// module load so the document is in the right theme before React mounts.
const initialMode = readMode();
const initialUltra = readUltra();
const initialDark = resolveDark(initialMode, systemPrefersDark());
applyDom(initialDark, initialUltra && initialDark);

const FONT_FAMILY = "'Vazirmatn Variable', Vazirmatn, system-ui, sans-serif";
const BRAND = '#6366f1';
const RADIUS_TOKENS = {
  borderRadius: 10,
  borderRadiusLG: 16,
  borderRadiusSM: 8,
  borderRadiusXS: 6,
};
const CONTROL_TOKENS = {
  controlHeight: 36,
  controlHeightLG: 42,
  controlHeightSM: 28,
};
const LIGHT_CONTRAST_TOKENS = {
  colorTextDescription: 'rgba(0, 0, 0, 0.58)',
  colorTextTertiary: 'rgba(0, 0, 0, 0.58)',
  colorTextPlaceholder: '#767676',
  colorError: '#cf1322',
  colorErrorText: '#cf1322',
  colorSuccessText: '#237804',
};
// Status tags print these on a pale tint of the same hue, where antd's defaults stay under 4.5:1.
const LIGHT_TAG_TOKENS = {
  colorSuccess: '#237804',
  colorInfo: '#0958d9',
  colorWarning: '#874d00',
};

const LIGHT_TOKENS = {
  fontFamily: FONT_FAMILY,
  colorPrimary: BRAND,
  colorPrimaryHover: '#7c80f7',
  colorPrimaryActive: '#4f46e5',
  colorInfo: BRAND,
  colorLink: '#4f46e5',
  colorLinkHover: '#8b5cf6',
  colorBgLayout: '#f4f5fb',
  colorBgContainer: '#ffffff',
  colorBgElevated: '#ffffff',
  colorBorder: '#dfe3f0',
  colorBorderSecondary: '#e9ecf6',
  colorText: '#101322',
  colorTextSecondary: '#4b5268',
  boxShadowSecondary: '0 8px 18px -8px rgb(15 23 42 / 12%)',
  ...RADIUS_TOKENS,
  ...CONTROL_TOKENS,
  ...LIGHT_CONTRAST_TOKENS,
};
const DARK_TOKENS = {
  fontFamily: FONT_FAMILY,
  colorPrimary: '#818cf8',
  colorPrimaryHover: '#a5b4fc',
  colorPrimaryActive: '#6366f1',
  colorInfo: '#818cf8',
  colorLink: '#a5b4fc',
  colorBgBase: '#0e1018',
  colorBgLayout: '#0e1018',
  colorBgContainer: '#151827',
  colorBgElevated: '#1b1f33',
  colorBorder: '#2a3049',
  colorBorderSecondary: '#222640',
  boxShadowSecondary: '0 8px 20px -8px rgb(0 0 0 / 45%)',
  ...RADIUS_TOKENS,
  ...CONTROL_TOKENS,
};
const ULTRA_DARK_TOKENS = {
  ...DARK_TOKENS,
  colorBgBase: '#05060b',
  colorBgLayout: '#05060b',
  colorBgContainer: '#0c0e18',
  colorBgElevated: '#11131f',
  colorBorder: '#1f2438',
  colorBorderSecondary: '#181c2e',
};
const LIGHT_LAYOUT_TOKENS = {
  bodyBg: '#f4f5fb',
  headerBg: '#f4f5fb',
  headerColor: '#101322',
  footerBg: '#f4f5fb',
  siderBg: '#ffffff',
  triggerBg: '#eef0fb',
  triggerColor: '#4f46e5',
};
const DARK_LAYOUT_TOKENS = {
  bodyBg: '#0e1018',
  headerBg: '#0e1018',
  headerColor: '#eef1ff',
  footerBg: '#0e1018',
  siderBg: '#111422',
  triggerBg: '#1b1f33',
  triggerColor: '#c7d2fe',
};
const ULTRA_DARK_LAYOUT_TOKENS = {
  bodyBg: '#05060b',
  headerBg: '#05060b',
  headerColor: '#eef1ff',
  footerBg: '#05060b',
  siderBg: '#070812',
  triggerBg: '#11131f',
  triggerColor: '#c7d2fe',
};
const LIGHT_MENU_TOKENS = {
  itemBg: 'transparent',
  itemColor: '#4b5268',
  itemHoverBg: 'rgb(99 102 241 / 8%)',
  itemHoverColor: '#4f46e5',
  itemSelectedBg: 'rgb(99 102 241 / 12%)',
  itemSelectedColor: '#4f46e5',
  itemBorderRadius: 10,
  itemHeight: 40,
  subMenuItemBg: 'transparent',
};
const DARK_MENU_TOKENS = {
  itemBg: 'transparent',
  itemColor: '#a8b1d4',
  itemHoverBg: 'rgb(129 140 248 / 10%)',
  itemHoverColor: '#c7d2fe',
  itemSelectedBg: 'rgb(129 140 248 / 16%)',
  itemSelectedColor: '#c7d2fe',
  itemBorderRadius: 10,
  itemHeight: 40,
  subMenuItemBg: 'transparent',
  darkItemBg: '#111422',
  darkSubMenuItemBg: '#0e1018',
  darkPopupBg: '#1b1f33',
};
const ULTRA_DARK_MENU_TOKENS = {
  ...DARK_MENU_TOKENS,
  darkItemBg: '#070812',
  darkSubMenuItemBg: '#05060b',
  darkPopupBg: '#0c0e18',
};
const LIGHT_TABLE_TOKENS = {
  headerBg: '#f7f8fd',
  headerColor: '#5b6178',
  borderColor: '#e9ecf6',
  headerSplitColor: 'transparent',
  rowHoverBg: 'rgb(99 102 241 / 5%)',
};
const DARK_TABLE_TOKENS = {
  headerBg: '#1a1e31',
  headerColor: '#9aa3c7',
  borderColor: '#222640',
  headerSplitColor: 'transparent',
  rowHoverBg: 'rgb(129 140 248 / 8%)',
};
const STATISTIC_TOKENS = {
  contentFontSize: 17,
  titleFontSize: 11,
};
const BUTTON_TOKENS = {
  borderRadius: 10,
  borderRadiusSM: 8,
  borderRadiusLG: 12,
};
// hashed:false drops the `:where(.css-<hash>)` wrapper antd puts around every
// rule. It costs nothing in specificity — `:where()` contributes zero, so the
// panel's own `.ant-*` overrides still win — and it removes roughly 5,700
// wrappers, 16% of the generated stylesheet, from what the browser has to parse.
//
// cssVar.key pins the CSS-variable scope. Every panel page mounts its own
// ConfigProvider (there is no root one), and without a fixed key each mints a
// fresh useId-derived scope, so navigating re-serialises and re-injects the whole
// token block under a new class instead of reusing the one already in the head.
const SHARED_STYLE_CONFIG = {
  hashed: false,
  cssVar: { key: 'xui' },
} as const;

export function buildAntdThemeConfig(isDark: boolean, isUltra: boolean): ThemeConfig {
  if (!isDark) {
    return {
      ...SHARED_STYLE_CONFIG,
      algorithm: antdTheme.defaultAlgorithm,
      token: LIGHT_TOKENS,
      components: {
        Layout: LIGHT_LAYOUT_TOKENS,
        Menu: LIGHT_MENU_TOKENS,
        Table: LIGHT_TABLE_TOKENS,
        Card: { headerBg: 'transparent' },
        Statistic: STATISTIC_TOKENS,
        Button: BUTTON_TOKENS,
        Tag: LIGHT_TAG_TOKENS,
        Modal: { borderRadiusLG: 20 },
        Segmented: { itemSelectedBg: '#ffffff', trackBg: '#eef0fb' },
      },
    };
  }
  return {
    ...SHARED_STYLE_CONFIG,
    algorithm: antdTheme.darkAlgorithm,
    token: isUltra ? ULTRA_DARK_TOKENS : DARK_TOKENS,
    components: {
      Layout: isUltra ? ULTRA_DARK_LAYOUT_TOKENS : DARK_LAYOUT_TOKENS,
      Menu: isUltra ? ULTRA_DARK_MENU_TOKENS : DARK_MENU_TOKENS,
      Table: DARK_TABLE_TOKENS,
      Card: {
        headerBg: 'transparent',
        colorBorderSecondary: isUltra ? 'rgba(255, 255, 255, 0.04)' : 'rgba(255, 255, 255, 0.07)',
      },
      Statistic: STATISTIC_TOKENS,
      Button: BUTTON_TOKENS,
      Modal: { borderRadiusLG: 20 },
      Segmented: { itemSelectedBg: '#232a48', trackBg: '#111422' },
    },
  };
}

export function pauseAnimationsUntilLeave(elementId: string): void {
  document.documentElement.setAttribute('data-theme-animations', 'off');
  const el = document.getElementById(elementId);
  if (!el) return;
  const restore = () => {
    document.documentElement.removeAttribute('data-theme-animations');
    el.removeEventListener('mouseleave', restore);
    el.removeEventListener('touchend', restore);
  };
  el.addEventListener('mouseleave', restore);
  el.addEventListener('touchend', restore);
}

interface ThemeContextValue {
  /** The stored preference: light, dark, or follow the OS. */
  mode: ThemeMode;
  /** Resolved appearance — `system` collapsed against the OS scheme. */
  isDark: boolean;
  /** Ultra dark is a variant of dark and never applies to light. */
  isUltra: boolean;
  /** Walks light → dark → ultra dark → system → light. */
  cycleTheme: () => void;
  antdThemeConfig: ThemeConfig;
}

const ThemeContext = createContext<ThemeContextValue | null>(null);

export function ThemeProvider({ children }: { children: ReactNode }) {
  // Read at mount so a preference written by another tab or a test is honoured.
  const [mode, setModeState] = useState<ThemeMode>(readMode);
  const [ultraRequested, setUltraRequested] = useState<boolean>(readUltra);
  // Tracks the OS scheme live so `system` mode follows the user flipping their
  // desktop appearance without a reload.
  const systemDark = useSyncExternalStore(subscribeSystemScheme, systemPrefersDark, () => false);

  const isDark = resolveDark(mode, systemDark);
  const isUltra = ultraRequested && isDark;

  useLayoutEffect(() => {
    applyDom(isDark, isUltra);
    localStorage.setItem(STORAGE_MODE, mode);
    localStorage.setItem(STORAGE_DARK, String(isDark));
    localStorage.setItem(STORAGE_ULTRA, String(isUltra));
  }, [mode, isDark, isUltra]);

  const cycleTheme = useCallback(() => {
    const next = nextTheme(mode, isUltra);
    setModeState(next.mode);
    setUltraRequested(next.ultra);
  }, [mode, isUltra]);

  const antdThemeConfig = useMemo(() => buildAntdThemeConfig(isDark, isUltra), [isDark, isUltra]);

  const value = useMemo<ThemeContextValue>(
    () => ({
      mode,
      isDark,
      isUltra,
      cycleTheme,
      antdThemeConfig,
    }),
    [mode, isDark, isUltra, cycleTheme, antdThemeConfig],
  );

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>;
}

export function useTheme(): ThemeContextValue {
  const ctx = useContext(ThemeContext);
  if (!ctx) throw new Error('useTheme must be used inside <ThemeProvider>');
  return ctx;
}
