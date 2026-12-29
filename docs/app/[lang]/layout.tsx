import type { Metadata } from 'next';
import { RootProvider } from 'fumadocs-ui/provider/next';
import { Inter, Vazirmatn } from 'next/font/google';
import '../global.css';
import { appName, appTagline, siteUrl } from '@/lib/shared';
import { i18n, localeDirection } from '@/lib/i18n';
import { provider } from '@/lib/i18n-ui';
import SearchDialog from '@/components/search-dialog';

const inter = Inter({ subsets: ['latin'], display: 'swap' });
// Persian UI font; covers Arabic + Latin glyphs so mixed content renders well.
const vazirmatn = Vazirmatn({ subsets: ['arabic'], display: 'swap' });

// Global SEO defaults.
export const metadata: Metadata = {
  metadataBase: new URL(siteUrl),
  title: {
    default: `${appName} — ${appTagline}`,
    template: `%s — ${appName}`,
  },
  description: appTagline,
  applicationName: appName,
  openGraph: {
    siteName: appName,
    type: 'website',
  },
  twitter: {
    card: 'summary_large_image',
  },
  icons: {
    icon: '/favicon.png',
    apple: '/icon.png',
  },
};

export function generateStaticParams() {
  return i18n.languages.map((lang) => ({ lang }));
}

// Without this `/favicon.ico` and any other one-segment URL is served as a home page.
export const dynamicParams = false;

// The document shell has to live here: a layout above `[lang]` never receives the
// `lang` param, so every locale would be served as English, left to right.
export default async function RootLayout({ params, children }: LayoutProps<'/[lang]'>) {
  const { lang } = await params;
  const dir = localeDirection(lang);
  const fontClassName = lang === 'fa' ? vazirmatn.className : inter.className;

  return (
    <html lang={lang} dir={dir} className={fontClassName} suppressHydrationWarning>
      <body className="flex min-h-screen flex-col" suppressHydrationWarning>
        <RootProvider
          dir={dir}
          i18n={provider(lang)}
          search={{ SearchDialog }}
          theme={{ enabled: false }}
        >
          {children}
        </RootProvider>
      </body>
    </html>
  );
}
