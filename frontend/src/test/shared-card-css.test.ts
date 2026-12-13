import { readFileSync, readdirSync, statSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { join, relative, resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

const srcRoot = resolve(fileURLToPath(import.meta.url), '../..');
// Styled bare only in styles/page-cards.css, which main.tsx loads for every page.
const sharedClasses = [
  'card-toolbar',
  'card-bulk-bar',
  'bulk-count',
  'card-empty',
  'card-head',
  'card-actions',
  'tag-name',
];
const leadsWithShared = new RegExp(`^[^\\s>+~]*\\.(${sharedClasses.join('|')})(?![\\w-])`);

function pageStylesheets(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    if (statSync(path).isDirectory()) return name === 'styles' ? [] : pageStylesheets(path);
    return name.endsWith('.css') ? [path] : [];
  });
}

// A lazily loaded page stylesheet stays in the document after navigation, so its bare
// rule on a shared class restyles the cards of every page opened after it.
describe('shared card classes', () => {
  it('never lead a selector in a page stylesheet', () => {
    const offenders = pageStylesheets(srcRoot).flatMap((file) => {
      const css = readFileSync(file, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
      return [...css.matchAll(/([^{};]+)\{/g)].flatMap(([, selectors]) =>
        selectors
          .split(',')
          .map((selector) => selector.trim())
          .filter((selector) => leadsWithShared.test(selector))
          .map((selector) => `${relative(srcRoot, file)}: ${selector}`),
      );
    });
    expect(offenders).toEqual([]);
  });
});
