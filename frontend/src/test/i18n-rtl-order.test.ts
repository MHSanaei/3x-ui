import { readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

import { LanguageManager } from '@/utils';

const translationDir = join(resolve(process.cwd(), '..'), 'internal', 'web', 'translation');

function flattenStrings(obj: Record<string, unknown>, prefix = ''): [string, string][] {
  return Object.entries(obj).flatMap(([k, v]) =>
    v !== null && typeof v === 'object'
      ? flattenStrings(v as Record<string, unknown>, `${prefix}${k}.`)
      : [[`${prefix}${k}`, String(v)] as [string, string]],
  );
}

function preMirrored(text: string): boolean {
  let depth = 0;
  for (const ch of text) {
    if (ch === '(') depth++;
    else if (ch === ')' && --depth < 0) return true;
  }
  return depth !== 0 || /^\s*[.:!?؟،,]/.test(text);
}

// These pages render right to left, so strings are stored in reading order; text typed
// pre-mirrored for the old LTR layout ("(… (unit: minute", "...loading") now shows reversed.
describe('right-to-left translations', () => {
  const rtl = LanguageManager.supportedLanguages.filter((l) => l.direction === 'rtl');

  it.each(rtl.map((l) => l.value))('%s keeps every string in reading order', (code) => {
    const strings = flattenStrings(
      JSON.parse(readFileSync(join(translationDir, `${code}.json`), 'utf8')),
    );
    const mirrored = strings.filter(([, text]) => preMirrored(text)).map(([key]) => key);
    expect(mirrored, `pre-mirrored strings in ${code}.json:\n  ${mirrored.join('\n  ')}`).toEqual(
      [],
    );
  });

  it.each([
    ['(واحد: دقیقه) بیشینه', false],
    ['بیشینه. (واحد: دقیقه)', false],
    ['(بدون تغيير) مثل 1.1.1.1', false],
    ['(بیشینه زمانی. (واحد: دقیقه', true],
    ['ورودی‌ها.(0 = غیرفعال', true],
    ['...در حال بارگذاری', true],
    ['a) b (c', true],
  ])('flags %j as pre-mirrored: %s', (text, flagged) => {
    expect(preMirrored(text)).toBe(flagged);
  });
});
