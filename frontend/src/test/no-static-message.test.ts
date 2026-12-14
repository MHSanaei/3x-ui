import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { basename, relative, resolve } from 'node:path';

import { describe, expect, it } from 'vitest';

import { listFiles } from './list-files';

const srcRoot = resolve(fileURLToPath(import.meta.url), '../..');
const staticCall = /(?<![\w.$])message\.(success|error|warning|info|loading|open)\(/;

// antd's static message renders outside React: it ignores the theme and its
// timers outlive the component, which broke CI after the Happ tests tore down.
describe('antd message', () => {
  it('is only used through message.useMessage()', () => {
    const sources = listFiles(srcRoot, {
      extensions: ['.ts', '.tsx'],
      skipDir: (dir) => basename(dir) === 'test',
    });
    const offenders = sources.flatMap((file) =>
      readFileSync(file, 'utf8')
        .split('\n')
        .flatMap((line, i) =>
          staticCall.test(line) ? [`${relative(srcRoot, file)}:${i + 1}: ${line.trim()}`] : [],
        ),
    );
    expect(offenders).toEqual([]);
  });
});
