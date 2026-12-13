import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import react from '@vitejs/plugin-react';
import { chromium } from 'playwright';
import { build, createServer, preview, version as viteVersion } from 'vite';

const [payloadDir, buildMode = 'development', rawSamples = '5'] = process.argv.slice(2);
assert.ok(
  payloadDir && ['development', 'production'].includes(buildMode),
  'Usage: node frontend/tools/inbounds-summary-browser.mjs <payload-dir> [development|production] [samples]',
);
const samples = Number(rawSamples);
assert.ok(Number.isSafeInteger(samples) && samples > 0, 'Samples must be a positive integer');
const root = fileURLToPath(new URL('../', import.meta.url));
const fixture = '/tools/inbounds-summary-fixture.html';
const variants = [
  { name: 'legacy', endpoint: '/panel/api/inbounds/list/slim', file: 'list-slim.json' },
  { name: 'summary', endpoint: '/panel/api/inbounds/summary', file: 'summary.json' },
];
for (const variant of variants) {
  variant.body = await readFile(join(payloadDir, variant.file));
  variant.rows = JSON.parse(variant.body).obj;
  assert.ok(Array.isArray(variant.rows));
}
const legacy = variants[0].rows.find(({ remark }) => remark === 'Scale 5');
const summary = variants[1].rows.find(({ id }) => id === legacy?.id);
assert.ok(legacy?.enable && summary?.enable, 'Expected a shared enabled fixture row');
const roster = (typeof legacy.settings === 'string' ? JSON.parse(legacy.settings) : legacy.settings)
  .clients;
assert.ok(roster.length > 50, 'Fixture needs two active badge pages');
assert.equal(legacy.clientStats.length, roster.length);
assert.equal(summary.counts.total, roster.length);
assert.equal(summary.counts.active, roster.length);

const scenarios = [
  {
    name: 'desktop-en-dark',
    viewport: { width: 1440, height: 900 },
    locale: 'en-US',
    ultra: false,
  },
  {
    name: 'mobile-fa-ultra',
    viewport: { width: 390, height: 844 },
    locale: 'fa-IR',
    mobile: true,
    ultra: true,
  },
];
const hostsDelayMs = 5000;
const nodeDelayMs = 600;
const badgeRevision = 'a'.repeat(64);
const common = new Map([
  ['POST /panel/api/setting/defaultSettings', { pageSize: 20, expireDiff: 1, trafficDiff: 1 }],
  ['POST /panel/api/setting/all', {}],
  ['GET /panel/csrf-token', 'local-fixture-csrf'],
  ['GET /panel/api/inbounds/options', []],
]);
const legacyStartup = new Map([
  ['POST /panel/api/clients/onlines', []],
  ['POST /panel/api/clients/onlinesByGuid', {}],
  ['POST /panel/api/clients/activeInbounds', {}],
  ['POST /panel/api/clients/lastOnline', {}],
]);
const output =
  buildMode === 'production'
    ? await mkdtemp(join(tmpdir(), 'inbounds-summary-replay-'))
    : undefined;
let server;
let browser;
try {
  const config = {
    configFile: false,
    root,
    plugins: [react()],
    resolve: { alias: { '@': join(root, 'src') } },
    logLevel: 'error',
    server: { host: '127.0.0.1', port: 0, hmr: false },
    preview: { host: '127.0.0.1', port: 0 },
    build: { outDir: output, rollupOptions: { input: join(root, fixture) } },
  };
  if (output) await build(config);
  server = output ? await preview(config) : await (await createServer(config)).listen();
  const address = server.httpServer.address();
  assert.ok(address && typeof address !== 'string');
  const base = new URL('http://127.0.0.1:' + address.port);
  browser = await chromium.launch({
    channel: process.env.XUI_SUMMARY_CHROME_CHANNEL || 'chrome',
    headless: true,
    args: ['--disable-background-networking'],
  });
  const git = (...args) => execFileSync('git', args, { cwd: root, encoding: 'utf8' }).trim();
  console.log(
    JSON.stringify({
      type: 'metadata',
      revision: git('rev-parse', 'HEAD'),
      trackedChanges: git('status', '--porcelain', '--untracked-files=no') !== '',
      node: process.version,
      vite: viteVersion,
      chrome: browser.version(),
      build: buildMode,
      hostsDelayMs,
      nodeDelayMs,
      samples,
      warmups: 1,
      payloads: variants.map(({ file, body }) => ({
        file,
        bytes: body.length,
        sha256: createHash('sha256').update(body).digest('hex'),
      })),
    }),
  );
  for (const scenario of scenarios) {
    for (const variant of variants) await run(base, scenario, variant);
    for (let sample = 1; sample <= samples; sample++) {
      const order = sample % 2 === 1 ? variants : [...variants].reverse();
      for (const variant of order) {
        const result = await run(base, scenario, variant);
        console.log(
          JSON.stringify({
            type: 'sample',
            scenario: scenario.name,
            variant: variant.name,
            sample,
            ...result,
          }),
        );
      }
    }
  }
  for (const variant of variants) {
    await run(base, scenarios[0], variant, true);
    console.log(
      JSON.stringify({
        type: 'parity',
        variant: variant.name,
        scenario: 'nodes-failure-badge-edit',
      }),
    );
  }
} catch (error) {
  console.log(JSON.stringify({ type: 'error', message: error.message }));
  throw error;
} finally {
  await browser?.close();
  await server?.close();
  if (output) await rm(output, { recursive: true, force: true });
}

async function run(base, scenario, variant, checkActions = false) {
  const context = await browser.newContext({
    viewport: scenario.viewport,
    locale: scenario.locale,
    serviceWorkers: 'block',
  });
  try {
    const page = await context.newPage();
    await page.addInitScript(
      ({ ultra }) => {
        localStorage.setItem('theme-mode', 'dark');
        localStorage.setItem('isUltraDarkThemeEnabled', String(ultra));
        const setDirection = () => {
          document.documentElement.dir = ultra ? 'rtl' : 'ltr';
        };
        if (document.documentElement) setDirection();
        else document.addEventListener('DOMContentLoaded', setDirection, { once: true });
        window.longTasks = [];
        new PerformanceObserver((list) => {
          window.longTasks.push(...list.getEntries().map(({ duration }) => duration));
        }).observe({ type: 'longtask', buffered: true });
      },
      { ultra: scenario.ultra },
    );
    let hostsReady = false;
    const apiCalls = [];
    const unexpected = [];
    const badgePages = [];
    const json = (route, obj) => route.fulfill({ json: { success: true, obj } });
    await page.routeWebSocket('**/ws', () => {});
    await page.route(
      (url) => url.origin !== base.origin,
      (route) => route.abort(),
    );
    await page.route(/\/(panel\/api\/|panel\/csrf-token)/, async (route) => {
      const { pathname, searchParams, origin } = new URL(route.request().url());
      const method = route.request().method();
      if (origin !== base.origin) return route.abort();
      const key = method + ' ' + pathname;
      apiCalls.push(key);
      if (key === 'GET ' + variant.endpoint) {
        return route.fulfill({ contentType: 'application/json', body: variant.body });
      }
      if (key === 'GET /panel/api/hosts/list') {
        await delay(checkActions ? 20 : hostsDelayMs);
        // Mark response readiness at the fixture boundary.
        hostsReady = true;
        return json(route, []);
      }
      if (key === 'GET /panel/api/nodes/list') {
        if (!checkActions) return json(route, []);
        await delay(nodeDelayMs);
        return route.fulfill({ json: { success: false, msg: 'Replay Nodes unavailable' } });
      }
      if (common.has(key)) return json(route, common.get(key));
      if (variant.name === 'legacy' && legacyStartup.has(key)) {
        return json(route, legacyStartup.get(key));
      }
      if (checkActions && key === 'GET /panel/api/inbounds/get/' + legacy.id) {
        return json(route, legacy);
      }
      if (checkActions && key === 'GET /panel/api/inbounds/' + legacy.id + '/fallbacks') {
        return json(route, []);
      }
      if (
        checkActions &&
        variant.name === 'summary' &&
        key === 'GET /panel/api/inbounds/' + legacy.id + '/clients'
      ) {
        const number = Number(searchParams.get('page'));
        const revision = searchParams.get('revision');
        const category = searchParams.get('category');
        badgePages.push({ number, revision, category });
        const offset = (number - 1) * 50;
        return json(route, {
          available: true,
          page: number,
          pageSize: 50,
          total: roster.length,
          hasMore: offset + 50 < roster.length,
          observedAt: 1,
          revision: badgeRevision,
          stale: false,
          items: roster.slice(offset, offset + 50).map(({ email }) => ({ email, comment: '' })),
        });
      }
      unexpected.push(key);
      return route.abort();
    });
    const url = new URL(fixture, base);
    url.searchParams.set('mode', variant.name);
    await page.goto(url.href, { waitUntil: 'commit' });
    const row = (scenario.mobile ? page.locator('.inbound-card') : page.getByRole('row')).filter({
      has: page.getByText('Scale 5', { exact: true }),
    });
    await row.waitFor({ state: 'visible', timeout: 30_000 });
    const firstVisibleMs = await page.evaluate(() => performance.now());
    if (scenario.mobile) {
      await row.locator('.card-actions .anticon-info-circle').click();
    }
    const countSurface = scenario.mobile ? page.getByRole('dialog') : row;
    const badges = countSurface
      .locator('.client-count-tag')
      .filter({ hasText: new RegExp('^\\s*' + roster.length + '\\s*$') });
    await badges
      .nth(scenario.mobile ? 0 : 1)
      .waitFor({ state: 'visible', timeout: 60_000 })
      .catch((error) => {
        throw new Error(
          'Count readiness ' +
            variant.name +
            '; unexpected routes: ' +
            unexpected.join(', ') +
            '; seen routes: ' +
            apiCalls.join(', '),
          { cause: error },
        );
      });
    assert.equal(await badges.count(), scenario.mobile ? 1 : 2);
    const measurement = await page.evaluate(() => ({
      readyMs: performance.now(),
      longTasks: window.longTasks.length,
      longTaskMs: window.longTasks.reduce((sum, duration) => sum + duration, 0),
      jsHeapAtReadiness: performance.memory?.usedJSHeapSize,
      language: document.documentElement.lang,
      direction: getComputedStyle(document.querySelector('.inbounds-page')).direction,
      ultra: document.querySelector('.inbounds-page').classList.contains('is-ultra'),
    }));
    const initialAPI = [...apiCalls];
    const beforeHosts = !hostsReady;
    assert.equal(measurement.language, scenario.locale);
    assert.equal(measurement.direction, scenario.ultra ? 'rtl' : 'ltr');
    assert.equal(measurement.ultra, scenario.ultra);
    assert.ok(initialAPI.includes('GET ' + variant.endpoint));
    if (variant.name === 'summary') {
      assert.ok(!initialAPI.some((key) => key.includes('/clients/') || key.endsWith('/list/slim')));
    } else {
      assert.ok(!initialAPI.some((key) => key.endsWith('/summary')));
    }
    if (checkActions) {
      if (variant.name === 'summary') {
        await badges.nth(1).click();
        await page.getByText(roster[0].email, { exact: true }).waitFor();
        await page.locator('[title="2"]').getByRole('button').click();
        await page.getByText(roster[50].email, { exact: true }).waitFor();
        assert.deepEqual(badgePages, [
          { number: 1, revision: null, category: 'active' },
          { number: 2, revision: badgeRevision, category: 'active' },
        ]);
        await badges.nth(1).click();
      } else {
        await badges.nth(1).hover();
        await page.getByText(roster[0].email, { exact: true }).waitFor();
        assert.equal(badgePages.length, 0);
      }
      await page.getByText(/Replay Nodes unavailable/).waitFor();
      await row.getByRole('button', { name: 'Edit', exact: true }).click();
      await page
        .getByRole('dialog', { name: 'Modify Inbound' })
        .waitFor({ timeout: 10_000 })
        .catch((cause) => {
          throw new Error('Edit replay ' + variant.name + '; API calls: ' + apiCalls.join(', '), {
            cause,
          });
        });
      assert.ok(apiCalls.includes('GET /panel/api/inbounds/get/' + legacy.id));
    }
    assert.deepEqual(unexpected, []);
    await page.unrouteAll({ behavior: 'ignoreErrors' });
    return { ...measurement, firstVisibleMs, beforeHosts, apiCalls: initialAPI, errors: 0 };
  } finally {
    await context.close();
  }
}
