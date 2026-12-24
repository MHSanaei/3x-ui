import { useLayoutEffect, useRef } from 'react';
import type { ReactNode } from 'react';
import { ConfigProvider } from 'antd';

export const MOBILE_VIEWPORTS = {
  mobile320: { name: 'Mobile 320', styles: { width: '320px', height: '720px' } },
  mobile390: { name: 'Mobile 390', styles: { width: '390px', height: '844px' } },
  mobile768: { name: 'Mobile 768', styles: { width: '768px', height: '900px' } },
  desktop769: { name: 'Desktop 769', styles: { width: '769px', height: '900px' } },
} as const;

// Strips Storybook's outer 24px padding so real viewport geometry matches the panel.
export function FullbleedHost({ rtl = false, children }: { rtl?: boolean; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const parent = ref.current?.parentElement;
    if (!parent) return;
    const prevPadding = parent.style.padding;
    const prevMinWidth = parent.style.minWidth;
    parent.style.padding = '0';
    parent.style.minWidth = '0';
    return () => {
      parent.style.padding = prevPadding;
      parent.style.minWidth = prevMinWidth;
    };
  }, []);
  return (
    <div ref={ref} dir={rtl ? 'rtl' : 'ltr'} style={{ width: '100%' }}>
      {rtl ? <ConfigProvider direction="rtl">{children}</ConfigProvider> : children}
    </div>
  );
}
