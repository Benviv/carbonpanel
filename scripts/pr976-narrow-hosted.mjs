import assert from 'node:assert/strict';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { launchReviewBrowser } from '../review/browser.mjs';
import { startStaticOrigin } from './static-origin.mjs';

const root = resolve(process.argv[2] ?? 'web/carbon-panel/demo-build');
const output = resolve(process.argv[3] ?? 'tmp/pr976-narrow-hosted');
const viewport = { width: 390, height: 844 };
const timeout = 15_000;
const studioPath = '/modpacks/studio/sample';
const playersPath = '/servers/demo-server-vanilla?tab=players';
const result = { artifact: root, viewport, studio: {}, players: {}, errors: [], blocked: [], failures: [] };
await mkdir(output, { recursive: true });

// Hold only the app's real in-browser fixture responses, so a fast CI machine
// cannot skip either loading screenshot. Never replace a response body.
function installStudioHolds() {
  let activeFetch = globalThis.fetch;
  const releases = {};
  const holds = Object.fromEntries(['pack', 'versions'].map((stage) => [
    stage, new Promise((done) => { releases[stage] = () => done(); })
  ]));
  globalThis.releaseStudioFixture = (stage) => releases[stage]();
  Object.defineProperty(globalThis, 'fetch', {
    configurable: true,
    get: () => activeFetch,
    set(handler) {
      activeFetch = async function (input, options) {
        const response = await handler.call(this, input, options);
        const url = new URL(input instanceof Request ? input.url : String(input), location.href);
        const method = options?.method ?? (input instanceof Request ? input.method : 'GET');
        if (!response.ok || method !== 'GET' || url.origin !== location.origin) return response;
        if (url.pathname === '/api/v1/packwiz/packs/sample') await holds.pack;
        if (/^\/api\/v1\/packwiz\/loaders\/[^/]+\/versions$/.test(url.pathname)) await holds.versions;
        return response;
      };
    }
  });
}

async function geometry(target) {
  return target.evaluate((element) => {
    const box = (node) => {
      const { left, top, right, bottom, width, height } = node.getBoundingClientRect();
      return { left, top, right, bottom, width, height };
    };
    const rect = box(element);
    const banner = box(document.querySelector('[data-demo-banner]'));
    const inViewport = rect.left >= 0 && rect.top >= 0 &&
      rect.right <= innerWidth && rect.bottom <= innerHeight;
    const center = document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2);
    return {
      rect, banner, inViewport, centerHitsTarget: element.contains(center),
      clearancePx: banner.top - rect.bottom,
      viewport: { width: innerWidth, height: innerHeight },
      horizontalOverflow: document.documentElement.scrollWidth > innerWidth
    };
  });
}

function assertClear(measured, label) {
  assert.deepEqual(measured.viewport, viewport, `${label} viewport`);
  assert.ok(measured.banner.height > 0, `${label} demo banner has no height`);
  assert.ok(measured.inViewport, `${label} lies outside the viewport`);
  assert.ok(measured.clearancePx > 0, `${label} touches or sits under the demo banner`);
  assert.ok(measured.centerHitsTarget, `${label} is covered at its center`);
  assert.equal(measured.horizontalOverflow, false, `${label} page overflows horizontally`);
}

async function checkpoint(page, target, screenshot, record, label) {
  await target.waitFor({ state: 'visible' });
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  record.geometry = await geometry(target);
  record.screenshot = screenshot;
  await page.screenshot({ path: join(output, screenshot), animations: 'disabled' });
  assertClear(record.geometry, label);
}

async function navigate(page, origin, pathname) {
  const response = await page.goto(`${origin}${pathname}`, { waitUntil: 'domcontentloaded' });
  assert.equal(response?.status(), 200, `${pathname} document response`);
}

let server;
let browser;
try {
  const manifest = JSON.parse(await readFile(join(root, 'demo.json'), 'utf8'));
  assert.equal(manifest.profile, 'public-demo');
  assert.match(manifest.sourceRevision ?? '', /^[a-f0-9]{40}$/);
  if (process.env.EXPECTED_SOURCE_SHA) assert.equal(manifest.sourceRevision, process.env.EXPECTED_SOURCE_SHA);
  result.sourceRevision = manifest.sourceRevision;

  server = await startStaticOrigin({ root });
  const launched = await launchReviewBrowser();
  browser = launched.browser;
  result.browser = launched.metadata;
  const context = await browser.newContext({ viewport, colorScheme: 'light', serviceWorkers: 'block' });
  context.setDefaultTimeout(timeout);
  context.setDefaultNavigationTimeout(timeout);
  await context.route('**/*', (route) => {
    const url = new URL(route.request().url());
    if (url.origin === server.origin || ['data:', 'blob:'].includes(url.protocol)) return route.continue();
    result.blocked.push(url.href);
    return route.abort('blockedbyclient');
  });
  context.on('page', (page) => {
    page.on('pageerror', (error) => result.errors.push({ page: page.url(), error: error.message }));
    page.on('console', (event) => {
      if (event.type() === 'error') result.errors.push({ page: page.url(), error: event.text() });
    });
  });

  async function runScene(name, scene) {
    try {
      await scene();
    } catch (error) {
      result.failures.push({ scene: name, error: error.stack });
    }
  }

  for (const theme of ['light', 'dark']) {
    const evidence = {};
    result.studio[theme] = evidence;
    const image = (name) => `${name}-${theme}.png`;
    await runScene(`Studio ${theme}`, async () => {
      const studio = await context.newPage();
      try {
        await studio.emulateMedia({ colorScheme: theme });
        await studio.addInitScript(installStudioHolds);
        await navigate(studio, server.origin, studioPath);
        const workspace = studio.getByTestId('showcase-studio-workspace');
        const loading = workspace.getByText('Loading studio workspace...', { exact: true });
        const versions = workspace.getByText('Fetching versions...', { exact: true });
        const save = workspace.getByRole('button', { name: 'Save Settings', exact: true });
        await studio.locator('[data-demo-banner]').waitFor({ state: 'visible' });
        await loading.waitFor({ state: 'visible' });
        assert.equal(await save.isVisible(), false, 'Save appears before the workspace loads');
        evidence.workspaceLoading = image('studio-workspace-loading');
        await studio.screenshot({ path: join(output, evidence.workspaceLoading), animations: 'disabled' });

        await studio.evaluate(() => globalThis.releaseStudioFixture('pack'));
        await runScene(`Studio ${theme} loader geometry`, async () => {
          await versions.waitFor({ state: 'visible' });
          evidence.loaderLoading = {};
          await checkpoint(studio, save, image('studio-versions-loading'), evidence.loaderLoading, 'Loading Save Settings');
        });
        await studio.evaluate(() => globalThis.releaseStudioFixture('versions'));
        await versions.waitFor({ state: 'hidden' });
        await save.waitFor({ state: 'visible' });
        assert.ok(await save.isEnabled(), 'Settled Save Settings must be enabled');
        evidence.settled = {};
        await checkpoint(studio, save, image('studio-settled'), evidence.settled, 'Settled Save Settings');
        const { rect } = evidence.settled.geometry;
        await studio.mouse.click(rect.left + rect.width / 2, rect.top + rect.height / 2);
        await studio.getByText(/Saved for this demo session/).waitFor({ state: 'visible' });
        evidence.settled.pointerSave = 'Saved for this demo session';
      } finally {
        await studio.close();
      }
    });
  }
  await runScene('Players', async () => {
    const players = await context.newPage();
    await navigate(players, server.origin, playersPath);
    const rows = players.locator('tr[data-player-row]');
    const first = rows.first();
    await first.getByText('Alex', { exact: true }).waitFor({ state: 'visible' });
    await players.waitForFunction(() => {
      const row = document.querySelector('tr[data-player-row="0"]');
      const banner = document.querySelector('[data-demo-banner]');
      if (!row || !banner) return false;
      const rect = row.getBoundingClientRect();
      return rect.top >= 0 && rect.bottom < banner.getBoundingClientRect().top;
    });
    result.players = { finalUrl: players.url(), rows: await rows.count(), firstPlayer: 'Alex' };
    assert.equal(new URL(players.url()).searchParams.get('tab'), 'players');
    assert.equal(result.players.rows, 5, 'Seeded Players first page');
    await checkpoint(players, first, 'players-first-page.png', result.players, 'First seeded Players row');
  });
  assert.deepEqual(result.errors, [], 'Unexpected browser errors');
  assert.deepEqual(result.failures, [], 'Demo scenes failed');
  result.status = 'passed';
} catch (error) {
  result.status = 'failed';
  result.failure = error.stack;
  process.exitCode = 1;
} finally {
  const cleanups = await Promise.allSettled([browser?.close(), server?.close()]);
  for (const outcome of cleanups) {
    if (outcome.status === 'rejected') {
      result.status = 'failed';
      (result.cleanupErrors ??= []).push(String(outcome.reason));
      process.exitCode = 1;
    }
  }
  await writeFile(join(output, 'result.json'), `${JSON.stringify(result, null, 2)}\n`);
  console.log(`Narrow demo acceptance ${result.status}. Evidence: ${output}`);
}
