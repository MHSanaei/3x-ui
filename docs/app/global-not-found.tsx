import type { Metadata } from 'next';
import Link from 'next/link';
import { appName } from '@/lib/shared';

export const metadata: Metadata = {
  title: `Page not found — ${appName}`,
  icons: {
    icon: '/favicon.png',
    apple: '/icon.png',
  },
};

// Rendered without any layout, so it styles itself and follows the system color scheme.
export default function GlobalNotFound() {
  return (
    <html lang="en" style={{ colorScheme: 'light dark' }}>
      <body
        style={{
          display: 'grid',
          minHeight: '100vh',
          margin: 0,
          placeContent: 'center',
          textAlign: 'center',
          fontFamily: 'system-ui, sans-serif',
        }}
      >
        <h1>404</h1>
        <p>This page could not be found.</p>
        <p>
          <Link href="/">{appName}</Link>
        </p>
      </body>
    </html>
  );
}
