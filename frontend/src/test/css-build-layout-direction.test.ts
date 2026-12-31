import { globSync } from 'node:fs';
import path from 'node:path';

import { build, loadConfigFromFile } from 'vite';
import type { Rolldown } from 'vite';
import { expect, it } from 'vitest';

const root = path.resolve(import.meta.dirname, '../..');

// For a browser without logical properties the minifier guesses the direction from the language
// (`:lang(fa)` is right-to-left), but the panel lays out left-to-right in every language.
it('does not mirror a stylesheet for a Persian or Arabic panel', { timeout: 30_000 }, async () => {
  const loaded = await loadConfigFromFile(
    { command: 'build', mode: 'production' },
    undefined,
    root,
  );
  const { css, build: options } = loaded!.config;
  const result = (await build({
    configFile: false,
    root,
    logLevel: 'silent',
    css,
    build: {
      target: options!.target,
      cssTarget: options!.cssTarget,
      write: false,
      rolldownOptions: { input: globSync('src/**/*.css', { cwd: root }) },
    },
  })) as Rolldown.RolldownOutput;

  const styles = result.output.flatMap((file) =>
    file.type === 'asset' && file.fileName.endsWith('.css') ? [String(file.source)] : [],
  );
  const mirrored = styles.join('').match(/[^{}]*:lang\(he\)[^{}]*\{[^}]*\}/g) ?? [];
  expect(styles.join('')).toContain('.col-resize-handle');
  expect(mirrored).toEqual([]);
});
