import { readFileSync, readdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { basename, join, resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

import { listFiles } from './list-files';

/*
 * Guards the 14-locale translation set: every key in en-US must be
 * referenced somewhere in the frontend or Go sources (dead keys accumulate
 * silently — this test deleted over two hundred of them when it was
 * introduced), and every locale must carry exactly the en-US key set
 * (missing keys fall back to en-US at runtime, so nothing else fails the
 * build when a translation is forgotten).
 *
 * References are matched as whole dotted tokens, not substrings, so a dead
 * key cannot hide behind a longer live sibling. Dynamically built keys are
 * covered by harvesting the string-literal prefixes that appear next to
 * concatenation or template-literal interpolation; the prefix needs at
 * least one dot but need not end on one, so a literal that stops mid-leaf
 * right before the interpolation still keeps its subtree alive. This file
 * excludes itself from the scan so the prose above cannot whitelist
 * anything.
 */

const repoRoot = resolve(process.cwd(), '..');
const translationDir = join(repoRoot, 'internal', 'web', 'translation');
const selfPath = fileURLToPath(import.meta.url);

function flattenKeys(obj: Record<string, unknown>, prefix = ''): string[] {
  const keys: string[] = [];
  for (const [k, v] of Object.entries(obj)) {
    const key = `${prefix}${k}`;
    if (v !== null && typeof v === 'object') {
      keys.push(...flattenKeys(v as Record<string, unknown>, `${key}.`));
    } else {
      keys.push(key);
    }
  }
  return keys;
}

const skippedDirs = ['node_modules', 'dist', 'generated', '.git', '.local', 'storybook-static'];

function readSources(dir: string, extensions: string[]): string[] {
  return listFiles(dir, { extensions, skipDir: (path) => skippedDirs.includes(basename(path)) })
    .filter((file) => resolve(file) !== selfPath)
    .map((file) => readFileSync(file, 'utf8'));
}

describe('i18n keys', () => {
  const enUS = JSON.parse(readFileSync(join(translationDir, 'en-US.json'), 'utf8'));
  const enKeys = flattenKeys(enUS);

  const blob = [
    ...readSources(join(repoRoot, 'frontend', 'src'), ['.ts', '.tsx']),
    ...readSources(join(repoRoot, 'internal'), ['.go']),
  ].join('\n');

  const tokens = new Set(blob.match(/[A-Za-z][A-Za-z0-9_.]*/g) ?? []);

  const prefixes: string[] = [];
  for (const match of blob.matchAll(
    /['"`]([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)+\.?)['"`]\s*\+/g,
  )) {
    prefixes.push(match[1]);
  }
  for (const match of blob.matchAll(/[`']([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)+\.?)\$\{/g)) {
    prefixes.push(match[1]);
  }

  it('every en-US key is referenced by the frontend or Go sources', () => {
    const dead = enKeys.filter(
      (key) => !tokens.has(key) && !prefixes.some((p) => key.startsWith(p)),
    );
    expect(dead, `dead i18n keys (delete from all 14 locales):\n  ${dead.join('\n  ')}`).toEqual(
      [],
    );
  });

  it('every literal t() key is an en-US string', () => {
    const leaves = new Set(enKeys);
    const literalKeys = new Set(
      Array.from(blob.matchAll(/\bt\(\s*(['"`])([\w.-]+)\1\s*[,)]/g), (m) => m[2]),
    );
    const unresolved = [...literalKeys].filter((key) => !leaves.has(key));
    expect(
      unresolved,
      `t() keys that are not an en-US string (a missing key renders raw, a group renders "key '…' returned an object instead of string."):\n  ${unresolved.join('\n  ')}`,
    ).toEqual([]);
  });

  // The frontend fills {name}; {{name}} reaches the screen with its outer braces. An
  // upper-case {{NAME}} is a subscription token the operator types, shown as it is.
  it('no string asks the frontend for a double-braced placeholder', () => {
    for (const file of readdirSync(translationDir).filter((name) => name.endsWith('.json'))) {
      const text = readFileSync(join(translationDir, file), 'utf8');
      expect(text.match(/\{\{[a-z]\w*\}\}/g) ?? [], file).toEqual([]);
    }
  });

  it('every locale carries exactly the en-US key set', () => {
    const enSet = new Set(enKeys);
    for (const file of readdirSync(translationDir)) {
      if (!file.endsWith('.json') || file === 'en-US.json') continue;
      const keys = new Set(
        flattenKeys(JSON.parse(readFileSync(join(translationDir, file), 'utf8'))),
      );
      const missing = enKeys.filter((k) => !keys.has(k));
      const orphans = [...keys].filter((k) => !enSet.has(k));
      expect(missing, `${file} is missing keys:\n  ${missing.join('\n  ')}`).toEqual([]);
      expect(orphans, `${file} has keys absent from en-US:\n  ${orphans.join('\n  ')}`).toEqual([]);
    }
  });

  it('translates the PostgreSQL maintenance controls in every non-English locale', () => {
    const keyPaths = [
      'pages.settings.postgresMaintenance.title',
      'pages.settings.postgresMaintenance.descriptionText',
      'pages.settings.postgresMaintenance.setupHint',
      'pages.settings.postgresMaintenance.time',
      'pages.settings.postgresMaintenance.timeDesc',
      'pages.settings.postgresMaintenance.status.disabled',
      'pages.settings.postgresMaintenance.status.ready',
      'pages.settings.postgresMaintenance.status.not_configured',
      'pages.settings.postgresMaintenance.status.unsupported',
      'pages.settings.postgresMaintenance.status.running',
      'pages.settings.postgresMaintenance.status.skipped',
      'pages.settings.postgresMaintenance.status.last_run_successful',
      'pages.settings.postgresMaintenance.status.recovery_required',
      'pages.settings.postgresMaintenanceInvalidTime',
    ];
    const valueAt = (doc: Record<string, unknown>, key: string): unknown =>
      key
        .split('.')
        .reduce<unknown>(
          (node, part) => (node as Record<string, unknown> | undefined)?.[part],
          doc,
        );

    for (const file of readdirSync(translationDir)) {
      if (!file.endsWith('.json') || file === 'en-US.json') continue;
      const doc = JSON.parse(readFileSync(join(translationDir, file), 'utf8')) as Record<
        string,
        unknown
      >;
      for (const key of keyPaths) {
        const value = valueAt(doc, key);
        expect(typeof value, `${file}: ${key} must be a string`).toBe('string');
        expect((value as string).trim(), `${file}: ${key} must be translated`).not.toBe('');
        expect((value as string).trim(), `${file}: ${key} still matches en-US`).not.toBe(
          (valueAt(enUS, key) as string).trim(),
        );
      }
    }
  });

  it('every {placeholder} is a name i18next can fill, not text it would print raw', () => {
    const raw = readdirSync(translationDir)
      .filter((file) => file.endsWith('.json'))
      .flatMap((file) =>
        Array.from(
          readFileSync(join(translationDir, file), 'utf8').matchAll(/(?<!\{)\{([^{}\n]*)\}(?!\})/g),
          (m) => m[1],
        )
          .filter((name) => !/^\w+$/.test(name))
          .map((name) => `${file}: {${name}}`),
      );
    expect(raw).toEqual([]);
  });
});
