import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { join, relative, resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

import { listFiles } from './list-files';

const srcRoot = resolve(fileURLToPath(import.meta.url), '../..');
const globalStyles = join(srcRoot, 'styles');
// Styled unscoped only in styles/page-cards.css, which main.tsx loads for every page.
const sharedClasses = [
  'card-toolbar',
  'card-bulk-bar',
  'bulk-count',
  'card-empty',
  'card-head',
  'card-actions',
  'tag-name',
  'row-action-trigger',
];
const pageOwnedCards = ['client-card', 'inbound-card', 'outbound-card'];
const sharedClass = new RegExp(`\\.(?:${sharedClasses.join('|')})(?![\\w-])`);
const pageOwner = new RegExp(`\\.(?:[\\w-]+-page|${pageOwnedCards.join('|')})(?![\\w-])`);

interface StyleRule {
  selector: string;
  conditional: boolean;
}

function splitTopLevel(list: string): string[] {
  const parts: string[] = [];
  let depth = 0;
  let start = 0;
  for (let i = 0; i < list.length; i++) {
    if ('(['.includes(list[i])) depth++;
    else if (')]'.includes(list[i])) depth--;
    else if (list[i] === ',' && depth === 0) {
      parts.push(list.slice(start, i));
      start = i + 1;
    }
  }
  parts.push(list.slice(start));
  return parts.map((part) => part.trim()).filter(Boolean);
}

function expandMatchesAny(selector: string): string[] {
  const pseudo = /:(?:is|where)\(/.exec(selector);
  if (!pseudo) return [selector];
  const argsStart = pseudo.index + pseudo[0].length;
  let argsEnd = argsStart;
  for (let depth = 1; argsEnd < selector.length; argsEnd++) {
    if (selector[argsEnd] === '(') depth++;
    else if (selector[argsEnd] === ')' && --depth === 0) break;
  }
  const before = selector.slice(0, pseudo.index);
  const after = selector.slice(argsEnd + 1);
  return splitTopLevel(selector.slice(argsStart, argsEnd)).flatMap((alternative) =>
    expandMatchesAny(before + alternative + after),
  );
}

function nestUnder(outer: string, inner: string): string {
  return inner.includes('&') ? inner.replaceAll('&', outer) : `${outer} ${inner}`;
}

// Nested rules resolve against their parent, and an at-rule passes its parent's selectors on.
function styleRules(css: string): StyleRule[] {
  const rules: StyleRule[] = [];
  const open: { selectors: string[]; conditional: boolean }[] = [];
  let prelude = '';
  for (const char of css.replace(/\/\*[\s\S]*?\*\//g, '')) {
    if (char === '{') {
      const parent = open.at(-1);
      const text = prelude.trim();
      if (text.startsWith('@')) {
        open.push({ selectors: parent?.selectors ?? [], conditional: true });
      } else {
        const own = splitTopLevel(text).flatMap(expandMatchesAny);
        const selectors = parent?.selectors.length
          ? parent.selectors.flatMap((outer) => own.map((inner) => nestUnder(outer, inner)))
          : own;
        const conditional = parent?.conditional ?? false;
        rules.push(...selectors.map((selector) => ({ selector, conditional })));
        open.push({ selectors, conditional });
      }
      prelude = '';
    } else if (char === '}') {
      open.pop();
      prelude = '';
    } else if (char === ';') {
      prelude = '';
    } else {
      prelude += char;
    }
  }
  return rules;
}

function unownedSelectors(css: string): string[] {
  return styleRules(css)
    .map((rule) => rule.selector)
    .filter((selector) => {
      const shared = selector.search(sharedClass);
      return shared !== -1 && !pageOwner.test(selector.slice(0, shared));
    });
}

function unconditionalSelectors(css: string): string[] {
  return styleRules(css)
    .filter((rule) => !rule.conditional)
    .map((rule) => rule.selector);
}

// A lazily loaded page stylesheet stays in the document after navigation, so its rule
// on a shared class restyles the cards of every page opened after it.
describe('shared card classes', () => {
  it('are restyled by page stylesheets only under a page-owned ancestor', () => {
    const pageStylesheets = listFiles(srcRoot, {
      extensions: ['.css'],
      skipDir: (dir) => dir === globalStyles,
    });
    const offenders = pageStylesheets.flatMap((file) =>
      unownedSelectors(readFileSync(file, 'utf8')).map(
        (selector) => `${relative(srcRoot, file)}: ${selector}`,
      ),
    );
    expect(offenders).toEqual([]);
  });

  it('each keep an unconditional rule in styles/page-cards.css', () => {
    const owned = unconditionalSelectors(
      readFileSync(join(globalStyles, 'page-cards.css'), 'utf8'),
    );
    expect(sharedClasses.filter((name) => !owned.includes(`.${name}`))).toEqual([]);
  });
});

// useTheme puts dark/light on body and html carries data-theme: document theme state,
// not a class a stylesheet owns.
const documentState = /^(?:(?:(?:html|body)(?![\w-])[^\s>+~]*|\.(?:dark|light))[\s>+~]+)+/;

// Checks the leading-class ownership convention. Browser tests cover actual cascade effects.
function leadingClass(selector: string): string | undefined {
  const scoped = selector.replace(documentState, '');
  const name = /^[^\s>+~]*?\.([\w-]+)/.exec(scoped)?.[1];
  return name === undefined || pageOwner.test(`.${name}`) ? undefined : name;
}

// Two lazily loaded stylesheets styling one class make its look depend on which page or
// modal was opened first; shared rules belong to one owner that every user imports.
describe('page stylesheet classes', () => {
  it('are each led by one stylesheet unless scoped under a page owner', () => {
    const owners = new Map<string, Set<string>>();
    for (const file of listFiles(srcRoot, {
      extensions: ['.css'],
      skipDir: (dir) => dir === globalStyles,
    })) {
      for (const { selector } of styleRules(readFileSync(file, 'utf8'))) {
        const name = leadingClass(selector);
        if (name) owners.set(name, (owners.get(name) ?? new Set()).add(relative(srcRoot, file)));
      }
    }
    const shared = [...owners].filter(([, files]) => files.size > 1);
    expect(shared.map(([name, files]) => `${name}: ${[...files].join(', ')}`)).toEqual([]);
  });
});

describe('leadingClass', () => {
  it.each([
    ['.log-card:last-child', 'log-card'],
    ['body.dark .log-container', 'log-container'],
    ["html[data-theme='ultra-dark'] body.dark .log-container", 'log-container'],
    ['.dark .node-summary-online', 'node-summary-online'],
    ['.dark-mode .x', 'dark-mode'],
    ['.info-table td:first-child', 'info-table'],
    ['.xray-page .tag-name', undefined],
    ['.inbound-card .row-action-trigger', undefined],
    ['td', undefined],
  ])('reads %s as %s', (selector, name) => {
    expect(leadingClass(selector)).toBe(name);
  });
});

describe('unownedSelectors', () => {
  it.each([
    [
      'an ancestor no page owns',
      '.ant-card .card-head { cursor: pointer; }',
      ['.ant-card .card-head'],
    ],
    [
      'a class that only starts like an owner',
      '.client-card-comment .tag-name { flex: 1; }',
      ['.client-card-comment .tag-name'],
    ],
    [
      'one unowned alternative of :is()',
      ':is(.clients-page, .ant-table) .card-empty { padding: 0; }',
      ['.ant-table .card-empty'],
    ],
    [
      'a rule nested in a parent no page owns',
      '.ant-table { color: red; .card-empty { padding: 0; } }',
      ['.ant-table .card-empty'],
    ],
    [
      'only the shared parent when & puts the owner first',
      '.card-actions { .client-card & { gap: 10px; } }',
      ['.card-actions'],
    ],
  ])('reports %s', (_name, css, offenders) => {
    expect(unownedSelectors(css)).toEqual(offenders);
  });

  it.each([
    ['a selector list inside :is()', '.clients-page :is(.card-head, .card-actions) { gap: 4px; }'],
    [
      'a rule nested in a page owner',
      '.inbound-card { gap: 8px; .card-head { cursor: pointer; } }',
    ],
    [
      'a media query nested in a page owner',
      '.clients-page { @media (max-width: 768px) { .card-toolbar { gap: 0; } } }',
    ],
  ])('accepts %s', (_name, css) => {
    expect(unownedSelectors(css)).toEqual([]);
  });
});

describe('unconditionalSelectors', () => {
  it('leaves out a rule that only applies inside a media query', () => {
    const css =
      '@media (max-width: 920px) { .card-toolbar { gap: 6px; } } .card-head { gap: 8px; }';
    expect(unconditionalSelectors(css)).toEqual(['.card-head']);
  });
});
