'use client';

import { useEffect, useId, useRef, useState } from 'react';
import { useResolvedTheme } from '@/lib/use-resolved-theme';

// Client-side, theme-aware Mermaid renderer. Mermaid is imported dynamically so
// it stays out of the initial bundle and only loads on pages that use a diagram.
export function Mermaid({ chart }: { chart: string }) {
  const rawId = useId();
  const id = `mmd-${rawId.replace(/[^a-zA-Z0-9]/g, '')}`;
  const theme = useResolvedTheme();
  const [svg, setSvg] = useState('');
  const container = useRef<HTMLDivElement>(null);

  useEffect(() => {
    let active = true;
    void (async () => {
      const mermaid = (await import('mermaid')).default;
      // Mermaid 13 sizes boxes by measuring text, so it needs the page's real, loaded font.
      // With `inherit` the labels came out wider than their boxes.
      const { fontFamily } = getComputedStyle(container.current ?? document.body);
      await document.fonts.ready;
      if (!active) return;
      mermaid.initialize({
        startOnLoad: false,
        securityLevel: 'strict',
        theme: theme === 'dark' ? 'dark' : 'default',
        fontFamily,
      });
      try {
        const { svg } = await mermaid.render(id, chart.trim());
        if (active) setSvg(svg);
      } catch {
        if (active) setSvg('');
      }
    })();
    return () => {
      active = false;
    };
  }, [chart, theme, id]);

  return (
    <div
      ref={container}
      // Labels such as `VLESS / VMess / ...` come out reordered on RTL pages otherwise.
      dir="ltr"
      className="my-6 flex justify-center overflow-x-auto rounded-xl border bg-fd-card p-4 [&_svg]:max-w-full"
      role="img"
      aria-label="Architecture diagram"
      dangerouslySetInnerHTML={{ __html: svg }}
    />
  );
}
