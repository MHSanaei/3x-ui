import { HomeLayout } from 'fumadocs-ui/layouts/home';
import { baseOptions } from '@/lib/layout.shared';
import { HomeLanguageSwitcher } from '@/components/home/language-switcher';

export default async function Layout({ params, children }: LayoutProps<'/[lang]'>) {
  const { lang } = await params;
  const options = baseOptions(lang);
  return (
    <HomeLayout
      {...options}
      // The home navbar has its own anchor-based switcher (HomeLanguageSwitcher), so the
      // built-in popover would be a second one. The docs sidebar keeps the built-in.
      slots={{ ...options.slots, languageSelect: false }}
      links={[
        ...(options.links ?? []),
        {
          type: 'custom',
          secondary: true,
          children: <HomeLanguageSwitcher current={lang} />,
        },
      ]}
    >
      {children}
    </HomeLayout>
  );
}
