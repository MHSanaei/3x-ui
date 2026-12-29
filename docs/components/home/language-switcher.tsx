import Link from 'next/link';
import { Languages } from 'lucide-react';
import { i18n, locales } from '@/lib/i18n';
import { cn } from '@/lib/cn';

// Home-navbar switcher: a native `<details>` with real links to each locale's home.
// Fumadocs 16's popover lost its clicks in this navbar; 17's works and could replace it.
export function HomeLanguageSwitcher({ current }: { current: string }) {
  return (
    <details className="group relative [&>summary::-webkit-details-marker]:hidden">
      <summary
        aria-label="Choose a language"
        className="flex cursor-pointer list-none items-center rounded-lg p-1.5 text-fd-muted-foreground transition-colors hover:bg-fd-accent hover:text-fd-accent-foreground group-open:bg-fd-accent"
      >
        <Languages className="size-5" />
      </summary>
      <div className="absolute end-0 z-50 mt-1.5 flex min-w-40 flex-col gap-0.5 rounded-lg border bg-fd-popover p-1 text-fd-popover-foreground shadow-lg">
        <p className="p-2 text-xs font-medium text-fd-muted-foreground">Choose a language</p>
        {locales.map(({ locale, name }) => (
          <Link
            key={locale}
            href={locale === i18n.defaultLanguage ? '/' : `/${locale}`}
            className={cn(
              'rounded-md px-2 py-1.5 text-start text-sm transition-colors',
              locale === current
                ? 'bg-fd-primary/10 text-fd-primary'
                : 'text-fd-muted-foreground hover:bg-fd-accent hover:text-fd-accent-foreground',
            )}
          >
            {name}
          </Link>
        ))}
      </div>
    </details>
  );
}
