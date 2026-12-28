import { afterEach, describe, expect, it, vi } from 'vitest';

// The panel lays out left-to-right in Persian and Arabic, so each text block takes its
// direction from its first letter: "Xray متوقف شود؟" was ordered as an English sentence.
describe('direction of RTL translations', () => {
  afterEach(() => {
    document.cookie = 'lang=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/';
    document.documentElement.lang = 'en';
  });

  async function translator(locale: string) {
    vi.resetModules();
    document.cookie = `lang=${locale}; path=/`;
    const { readyI18n } = await import('@/i18n/react');
    return (await readyI18n('panel')).t;
  }

  it.each([
    ['fa-IR', 'pages.index.stopXrayConfirmTitle', '\u200fXray متوقف شود؟'],
    ['ar-EG', 'pages.index.stopXrayDisabledHint', '\u200fXray غير قيد التشغيل'],
  ])('marks a %s sentence that opens with a Latin word', async (locale, key, expected) => {
    expect((await translator(locale))(key)).toBe(expected);
  });

  it('marks a sentence that opens with a value, which may be Latin', async () => {
    const t = await translator('fa-IR');

    expect(t('pages.clients.hostRuleDisabled', { label: 'cdn' })).toBe('\u200fcdn (غیرفعال)');
  });

  // Between Persian words a leading @ or / jumped to the far side: "BotFather@", "etc/x-ui/".
  it('keeps a handle, command, path or chat ID in its own order', async () => {
    const t = await translator('fa-IR');

    expect(t('pages.settings.telegramTokenDesc')).toBe(
      'توکن را می‌توانید از \u2066@BotFather\u2069 دریافت کنید.',
    );
    expect(t('pages.settings.subThemeDirDesc')).toContain(
      '(مثلاً \u2066/etc/3x-ui/sub_templates/my-theme/\u2069)',
    );
    expect(t('pages.settings.telegramChatIdDesc')).toContain(
      "'\u2066:topicId\u2069' را اضافه کنید، مثلاً \u2066-1001234567890:42\u2069",
    );
  });

  it('leaves text alone when its own first letter already gives the direction', async () => {
    const t = await translator('fa-IR');

    expect(t('menu.apiDocs')).toBe('مستندات API');
    expect(t('pages.xray.outboundForm.udpOverTcp')).toBe('UDP over TCP');
  });
});
