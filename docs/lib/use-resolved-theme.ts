import { useSyncExternalStore } from 'react';

type ResolvedTheme = 'light' | 'dark';

function subscribe(onChange: () => void) {
  const observer = new MutationObserver(onChange);
  observer.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] });
  return () => observer.disconnect();
}

const getSnapshot = (): ResolvedTheme =>
  document.documentElement.classList.contains('dark') ? 'dark' : 'light';
const getServerSnapshot = (): ResolvedTheme => 'light';

// Reads the `dark` class DocsThemeSwitch puts on <html>, the same signal the CSS follows.
// next-themes' `useTheme` knows nothing here: its provider is off in app/[lang]/layout.tsx.
export function useResolvedTheme(): ResolvedTheme {
  return useSyncExternalStore(subscribe, getSnapshot, getServerSnapshot);
}
