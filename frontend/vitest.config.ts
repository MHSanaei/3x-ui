import os from 'node:os';
import path from 'node:path';

import react from '@vitejs/plugin-react';
import { storybookTest } from '@storybook/addon-vitest/vitest-plugin';
import { playwright } from '@vitest/browser-playwright';
import { defineConfig } from 'vitest/config';

const dirname = import.meta.dirname;

// The fork pool and the Chromium story pool each take maxWorkers slots, so half the cores fills the CPU.
const cpuBoundWorkers = Math.floor(os.availableParallelism() / 2);
// One slot of each peaks near 1.7 GB together; 3 GB per slot leaves the rest of the machine room.
const memoryBoundWorkers = Math.floor(os.totalmem() / 1024 ** 3 / 3);
const maxWorkers = Math.max(2, Math.min(cpuBoundWorkers, memoryBoundWorkers));

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': path.resolve(dirname, 'src'),
    },
  },
  test: {
    globals: false,
    maxWorkers,
    projects: [
      {
        extends: true,
        test: {
          name: 'unit',
          include: ['src/test/**/*.test.ts'],
          environment: 'node',
          // msw probes localStorage on load; Node 25+'s file-less one warns per worker.
          execArgv: ['--no-experimental-webstorage'],
          setupFiles: ['./src/test/setup.ts', './src/test/setup.msw.ts'],
        },
      },
      {
        extends: true,
        test: {
          name: 'components',
          include: ['src/test/**/*.test.tsx'],
          environment: 'jsdom',
          setupFiles: ['./src/test/setup.ts', './src/test/setup.components.ts'],
        },
      },
      {
        extends: true,
        optimizeDeps: {
          // Lazy-loaded stories must not trigger an optimizer reload mid-test.
          include: [
            'aria-query',
            'lz-string',
            'pretty-format',
            'dom-accessibility-api',
            '@tanstack/react-query-devtools',
            'react-router',
            'react-router/dom',
          ],
        },
        plugins: [storybookTest({ configDir: path.join(dirname, '.storybook') })],
        test: {
          name: 'storybook',
          browser: {
            enabled: true,
            headless: true,
            provider: playwright({}),
            instances: [{ browser: 'chromium' }],
          },
        },
      },
    ],
  },
});
