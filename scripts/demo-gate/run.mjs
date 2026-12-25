// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Public demo browser gate.
//
// Baseline (no demo build required):
//   node scripts/demo-gate/run.mjs --self-test
//   Proves the disposable static origin, request allowlist, violation
//   fixtures, two-context isolation and matrix drift check fail closed.
//
// Artifact (a real production demo build):
//   node scripts/demo-gate/run.mjs --artifact <dir> --head <sha> [--target artifact]
//   Serves the build from the same disposable origin and drives first visit,
//   badge, deep links, a real create journey (keyboard submit plus inventory,
//   detail and second-visitor isolation), a representative write, two
//   independent visitors, reset, reserved-path refusal, desktop/narrow and
//   light/dark. The artifact identity group binds the manifest and demo.json
//   stamp to --head before any browser journey.
//
//   node scripts/demo-gate/run.mjs --update-matrix
//
// The gate never starts a Go controller, Docker, a real Panel or a live
// environment. It records its own evidence under tmp/demo-gate-output/.

import { copyFileSync, existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { basename, isAbsolute, join, relative, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

import { launchReviewBrowser } from '../review/browser.mjs';
import {
  captureCursor,
  evaluateCapture,
  openObservedContext,
  settleNetwork,
} from './capture.mjs';
import { evaluateEligibility, formatEligibility, stageIndex } from './eligibility.mjs';
import {
  buildMatrix,
  MATRIX_DOC_PATH,
  MATRIX_PATH,
  readMatrix,
  renderMatrixMarkdown,
  validateMatrix,
  pendingMethods,
} from './inventory.mjs';
import {
  hashArtifact,
  readArtifactManifest,
  readDemoStamp,
  validateManifest,
  validateManifestFiles,
} from './artifact.mjs';
import { startStaticOrigin } from './static-origin.mjs';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));
const GATE_DIR = join(ROOT, 'scripts', 'demo-gate');
const DEFAULT_OUT = join(ROOT, 'tmp', 'demo-gate-output', new Date().toISOString().replace(/[:.]/g, '-'));

const FIXTURES = [
  { name: 'clean', expect: null },
  { name: 'external-fetch', expect: 'external' },
  { name: 'late-external', expect: 'external' },
  { name: 'api-fetch', expect: 'reserved' },
  { name: 'websocket', expect: 'websocket' },
  { name: 'credentials', expect: 'credentials' },
];

const LIMITS = [
  'Baseline fixtures prove the gate rejects a known-bad page; they do not prove a demo build is correct.',
  'Artifact runs serve an existing compiled directory; they do not build, publish or promote it.',
  'The disposable static origin is a host-contract fixture, not the production CDN and not a mock data backend.',
  'Browser coverage is Chromium with the review driver pinned in scripts/manual-review/e2e.',
  'Modelled bytes, provider content and real Minecraft behavior are outside this gate.',
];

/**
 * Exact baseline ids `--self-test` records. Passing this set (instead of
 * weakening the eligibility predicate) keeps a partial self-test ineligible.
 */
export function expectedSelfTestChecks() {
  return [
    'baseline.matrix-drift',
    'baseline.host.reserved-paths',
    'baseline.host.headers',
    ...FIXTURES.map((fixture) => `baseline.fixture.${fixture.name}`),
    'baseline.two-context-isolation',
    'baseline.no-credentials',
  ];
}

/**
 * Exact ids an artifact run must record for `target`, derived from the same
 * matrix configuration the gate consumes. Public rows are only required when
 * the run is evaluated at the public stage; artifact-stage runs record them as
 * context and report them as excluded.
 */
export function expectedArtifactChecks({ matrix = readMatrix(), target = 'artifact' } = {}) {
  const config = matrix?.artifact ?? {};
  const routes = Array.isArray(matrix?.routes) ? matrix.routes : [];
  const viewports = Array.isArray(config.viewports) ? config.viewports : [];
  const themes = Array.isArray(config.themes) ? config.themes : [];
  const ids = [
    'baseline.matrix-drift',
    'artifact.manifest',
    'artifact.manifest-head',
    'artifact.demo-stamp',
    'artifact.first-visit',
    'artifact.badge',
    'artifact.demo-stamp.rendered',
  ];
  for (const route of routes) {
    ids.push(`artifact.deep-link.${route.path}`, `artifact.route-network.${route.path}`);
  }
  ids.push(
    'artifact.isolation.declared-visit',
    'artifact.isolation.two-contexts',
    'artifact.journey.create',
    'artifact.reset',
    'artifact.reserved-paths',
    'artifact.storage',
  );
  for (const viewport of viewports) {
    for (const theme of themes) {
      ids.push(`artifact.responsive.${viewport.name}.${theme}`);
    }
  }
  ids.push('artifact.errors', 'artifact.network');
  if (stageIndex(target) >= stageIndex('public')) {
    ids.push('public.manifest-head', 'public.method-declarations');
  }
  return ids;
}

/**
 * Structural issues that make a matrix unsafe to gate on. The validator can
 * throw on a badly shaped row (for example a null route), so that failure is
 * reported as an issue too: writeReports must surface a malformed matrix as a
 * blocker instead of failing while it derives expected ids.
 */
function matrixReportIssues(matrix) {
  try {
    return validateMatrix(matrix);
  } catch (error) {
    return [
      `matrix could not be validated: ${error instanceof Error ? error.message : String(error)}`,
    ];
  }
}

const ALLOWED_OPTIONS = new Set(['self-test', 'update-matrix', 'artifact', 'out', 'head', 'target']);

export function parseArgs(argv) {
  const args = {};
  for (let i = 0; i < argv.length; i++) {
    const key = argv[i];
    if (!key.startsWith('--')) throw new Error(`unexpected argument ${key}`);
    const name = key.slice(2);
    if (!ALLOWED_OPTIONS.has(name)) throw new Error(`unknown option --${name}`);
    const next = argv[i + 1];
    if (next === undefined || next.startsWith('--')) args[name] = true;
    else {
      args[name] = next;
      i++;
    }
  }
  return args;
}

export function assertManifestHead(manifest, head) {
  assert(head, 'artifact eligibility needs --head <sha>');
  assert(/^[0-9a-f]{40}$/.test(head), '--head must be a 40-character lowercase commit SHA');
  assert(
    manifest?.sourceCommit === head,
    `manifest sourceCommit ${manifest?.sourceCommit ?? 'missing'} does not match head ${head}`,
  );
  return `manifest names head ${head}`;
}

/**
 * Resolve the target stage for a run and reject contradictory CLI
 * combinations. An artifact run can evaluate the artifact stage or, for
 * promotion, the public stage; both require the artifact. Baseline evidence
 * comes from `--self-test`, so pairing `--artifact` with that target is a
 * usage error.
 */
export function assertTargetCompatible({ target, artifactDir } = {}) {
  if (artifactDir === '') {
    throw new Error('--artifact requires a non-empty directory path');
  }
  const hasArtifact = artifactDir !== undefined;
  const resolved = target ?? (hasArtifact ? 'artifact' : 'baseline');
  if (hasArtifact && resolved !== 'artifact' && resolved !== 'public') {
    throw new Error(
      `--artifact is incompatible with --target ${resolved}; an artifact run always evaluates stage artifact`,
    );
  }
  return resolved;
}

/**
 * Build a deterministic, unique server name for the create journey. Only
 * characters the inventory can render unambiguously survive; the suffix is
 * bounded so the name stays readable in a table row and a detail heading.
 */
export function demoJourneyName(runId) {
  const suffix =
    String(runId ?? '')
      .trim()
      .replace(/[^a-zA-Z0-9._-]+/g, '-')
      .replace(/^-+|-+$/g, '')
      .slice(-24) || 'local';
  return `Gate Created ${suffix}`;
}

async function record(checks, id, stage, fn) {
  try {
    const detail = await fn();
    checks.push({ id, stage, status: 'passed', detail: detail ?? '' });
  } catch (error) {
    checks.push({
      id,
      stage,
      status: 'failed',
      detail: error instanceof Error ? error.message : String(error),
    });
  }
}

function assert(condition, message) {
  if (!condition) throw new Error(message);
}

/**
 * Assert the settled traffic for one navigation. A route passes only when the
 * quiescent capture contains no external request, no socket attempt and no
 * other allowlist violation. Navigation documents and same-origin assets are
 * the expected traffic.
 */
function assertRouteNetwork(capture, label) {
  const external = capture.counts.external ?? 0;
  const sockets = capture.counts.websocket ?? 0;
  assert(
    capture.violations.length === 0,
    `${label} produced ${capture.violations.length} network violation(s): ${capture.violations
      .slice(0, 5)
      .map((item) => `${item.kind} ${item.request.url}`)
      .join('; ')}`,
  );
  assert(external === 0, `${label} made ${external} external request(s)`);
  assert(sockets === 0, `${label} made ${sockets} socket attempt(s)`);
  return `${capture.evaluated.length} same-origin requests; 0 external, 0 socket attempts`;
}

/**
 * Navigate, wait for fonts and a quiescent network window, then classify only
 * the traffic this navigation caused. Used for every route the gate visits.
 */
async function navigateObserved(page, state, origin, path) {
  const since = captureCursor(state);
  const response = await page.goto(`${origin}${path}`, {
    waitUntil: 'domcontentloaded',
    timeout: 30000,
  });
  await settleNetwork(page, state);
  const capture = await evaluateCapture(state, origin, { since });
  return { response, capture };
}

const SVELTE_ERROR_HEADING = /^Page not found$|^Page failed to load$/;
// CarbonErrorState renders `role="alert"`. A 200 route with a valid outer shell
// can still be an app-level failure, so the deep-link check must reject known
// error-state text instead of trusting the SvelteKit headings alone.
const APP_ERROR_ALERT = /^Failed to load\b|This modpack is not available in the public demo\./;

export async function assertNoErrorPage(page) {
  const heading = page.locator('h1').first();
  if ((await heading.count()) > 0) {
    const text = (await heading.innerText().catch(() => '')).trim();
    assert(
      !SVELTE_ERROR_HEADING.test(text),
      `route rendered the error page: ${text || '(empty heading)'}`,
    );
  }
  const alerts = page.locator('[role="alert"]');
  const count = await alerts.count();
  for (let index = 0; index < count; index++) {
    const text = (await alerts.nth(index).innerText().catch(() => '')).trim();
    assert(
      !APP_ERROR_ALERT.test(text),
      `route rendered an app error state: ${text || '(empty alert)'}`,
    );
  }
}

async function assertNoHorizontalOverflow(page) {
  const overflow = await page.evaluate(() => {
    const root = document.documentElement;
    return root.scrollWidth - root.clientWidth;
  });
  assert(overflow <= 1, `page overflows horizontally by ${overflow}px`);
}

async function screenshot(page, file) {
  await page
    .evaluate(() =>
      Promise.race([
        Promise.all(document.getAnimations().map((animation) => animation.finished.catch(() => {}))),
        new Promise((done) => setTimeout(done, 1000)),
      ]),
    )
    .catch(() => {});
  await page.waitForTimeout(80);
  await page.screenshot({ path: file });
}

function assertManifestFiles(matrix) {
  const issues = validateManifestFiles(matrix?.artifact?.manifestFiles);
  assert(issues.length === 0, issues.join('; '));
}

function matrixDrift(matrix) {
  assertManifestFiles(matrix);
  const built = buildMatrix({ root: ROOT, existing: matrix });
  const issues = validateMatrix(built, { root: ROOT });
  assert(issues.length === 0, `matrix is invalid: ${issues.join('; ')}`);
  const committed = readFileSync(MATRIX_PATH, 'utf8');
  assert(
    JSON.stringify(built, null, 2) + '\n' === committed,
    'matrix.json is out of date; run node scripts/demo-gate/run.mjs --update-matrix',
  );
  const doc = readFileSync(MATRIX_DOC_PATH, 'utf8');
  assert(
    renderMatrixMarkdown(built) === doc,
    'matrix.md is out of date; run node scripts/demo-gate/run.mjs --update-matrix',
  );
  return `${built.routes.length} routes, ${built.services.length} services, ${built.methods.length} methods (${pendingMethods(built).length} pending)`;
}

function updateMatrix() {
  const existing = existsSync(MATRIX_PATH) ? readMatrix() : {};
  const matrix = buildMatrix({ root: ROOT, existing });
  const issues = validateMatrix(matrix, { root: ROOT });
  if (issues.length) throw new Error(`refusing to write invalid matrix: ${issues.join('; ')}`);
  writeFileSync(MATRIX_PATH, `${JSON.stringify(matrix, null, 2)}\n`, 'utf8');
  writeFileSync(MATRIX_DOC_PATH, renderMatrixMarkdown(matrix), 'utf8');
  process.stdout.write(
    `Wrote ${MATRIX_PATH} and ${MATRIX_DOC_PATH} (${matrix.routes.length} routes, ${matrix.methods.length} methods).\n`,
  );
}

async function runFixture(browser, name) {
  const origin = await startStaticOrigin({ root: join(GATE_DIR, 'fixtures', name) });
  const { context, page, state } = await openObservedContext(browser, { origin: origin.origin });
  try {
    await page.goto(`${origin.origin}/`, { waitUntil: 'domcontentloaded', timeout: 30000 });
    await settleNetwork(page, state);
    const capture = await evaluateCapture(state, origin.origin);
    const hostLog = [...origin.log];
    return { capture, hostLog };
  } finally {
    await context.close();
    await origin.close();
  }
}

async function assertReservedPaths(originUrl) {
  const request = async (path, init) => {
    const response = await fetch(`${originUrl}${path}`, { redirect: 'manual', ...init });
    return {
      status: response.status,
      contentType: response.headers.get('content-type') ?? '',
      body: await response.text(),
    };
  };
  for (const path of [
    '/api/v1/servers',
    '/ws',
    '/carbonpanel.v1.ServerService/ListServers',
    '/missing-asset.js',
    '/%5Capi/v1',
    '/%5capi',
    '/%5C%5Capi/v1',
    '/%5Cws',
    '//api/health',
    '/API/health',
    '/%2561pi/health',
  ]) {
    const result = await request(path);
    assert(result.status === 404, `${path} returned ${result.status}, want 404`);
    assert(!result.contentType.includes('text/html'), `${path} served HTML`);
    assert(!result.body.includes('<html'), `${path} served an SPA document`);
  }
  const post = await request('/', { method: 'POST' });
  assert(post.status === 405, `POST / returned ${post.status}, want 405`);
  const shell = await request('/servers/seed/deep/link');
  assert(shell.status === 200, `SPA deep link returned ${shell.status}`);
  assert(shell.body.includes('data-gate-fixture="clean"'), 'SPA deep link did not serve the shell');
}

async function assertHostHeaders(originUrl) {
  const response = await fetch(`${originUrl}/`);
  const csp = response.headers.get('content-security-policy') ?? '';
  assert(/connect-src 'self'/.test(csp), 'CSP does not constrain connect-src to self');
  assert(/frame-ancestors 'self'/.test(csp), 'CSP does not constrain frame ancestors');
  assert(response.headers.get('x-content-type-options') === 'nosniff', 'missing nosniff');
  assert(!response.headers.get('access-control-allow-origin'), 'static origin must not enable CORS');
}

async function selfTestTwoContexts(browser) {
  const origin = await startStaticOrigin({ root: join(GATE_DIR, 'fixtures', 'clean') });
  const first = await openObservedContext(browser, { origin: origin.origin });
  try {
    await first.page.goto(`${origin.origin}/`, { waitUntil: 'domcontentloaded' });
    const writes = first.page.locator('[data-gate-writes]');
    await writes.waitFor();
    assert((await writes.innerText()) === '0', 'first context did not start at the seed');
    await first.page.locator('[data-gate-write]').click();
    assert((await writes.innerText()) === '1', 'first context did not apply its write');

    const second = await openObservedContext(browser, { origin: origin.origin });
    try {
      await second.page.goto(`${origin.origin}/`, { waitUntil: 'domcontentloaded' });
      const secondWrites = second.page.locator('[data-gate-writes]');
      await secondWrites.waitFor();
      assert((await secondWrites.innerText()) === '0', 'second context inherited first-context state');
      assert((await writes.innerText()) === '1', 'second context changed first-context state');
      for (const context of [first.context, second.context]) {
        const cookies = await context.cookies();
        assert(cookies.length === 0, `context stored cookies: ${cookies.map((cookie) => cookie.name).join(', ')}`);
      }
    } finally {
      await second.context.close();
    }
  } finally {
    await first.context.close();
    await origin.close();
  }
}

export async function runSelfTest({ outDir, matrix = readMatrix() } = {}) {
  const checks = [];
  await record(checks, 'baseline.matrix-drift', 'baseline', async () => matrixDrift(matrix));

  const server = await startStaticOrigin({ root: join(GATE_DIR, 'fixtures', 'clean') });
  try {
    await record(checks, 'baseline.host.reserved-paths', 'baseline', () =>
      assertReservedPaths(server.origin),
    );
    await record(checks, 'baseline.host.headers', 'baseline', () =>
      assertHostHeaders(server.origin),
    );
  } finally {
    await server.close();
  }

  const { browser, metadata } = await launchReviewBrowser();
  try {
    for (const fixture of FIXTURES) {
      await record(
        checks,
        `baseline.fixture.${fixture.name}`,
        'baseline',
        async () => {
          const { capture } = await runFixture(browser, fixture.name);
          if (fixture.expect === null) {
            assert(
              capture.violations.length === 0,
              `clean fixture produced violations: ${capture.violations
                .map((item) => `${item.kind} ${item.request.url}`)
                .join('; ')}`,
            );
            return 'no requests outside the same-origin static allowlist';
          }
          const found = capture.violations.find((item) => item.kind === fixture.expect);
          assert(
            found,
            `expected a ${fixture.expect} violation, saw ${capture.violations
              .map((item) => item.kind)
              .join(', ') || 'none'}`,
          );
          return `${found.kind}: ${found.detail}`;
        },
      );
    }

    await record(checks, 'baseline.two-context-isolation', 'baseline', () =>
      selfTestTwoContexts(browser),
    );

    const clean = await runFixture(browser, 'clean');
    await record(checks, 'baseline.no-credentials', 'baseline', async () => {
      assert(
        !clean.capture.violations.some((item) => item.kind === 'credentials'),
        'clean fixture sent credentials',
      );
      return `captured ${clean.capture.evaluated.length} same-origin requests without credentials`;
    });
  } finally {
    await browser.close();
  }

  return { checks, driver: metadata, outDir };
}

function countButtons(page, title) {
  return page.locator(`button[title="${title}"]`).count();
}

const SERVER_TABLE_ROWS = 'div[aria-label="Server inventory table"] tbody tr';

async function focusedControl(page) {
  return page.evaluate(() => {
    const element = document.activeElement;
    return {
      tag: element?.tagName ?? '',
      text: (element?.textContent ?? '').replace(/\s+/g, ' ').trim(),
      type: element?.getAttribute('type') ?? '',
    };
  });
}

async function waitForCount(page, title, target, timeout) {
  await page.waitForFunction(
    ({ title, target }) => document.querySelectorAll(`button[title="${title}"]`).length >= target,
    { title, target },
    { timeout },
  );
}

/**
 * The destination a declared redirect route reaches after its client-side
 * load redirect. `href` may be relative (a route sample) or absolute.
 */
export function redirectTarget(route, href) {
  const { pathname } = new URL(href, 'http://demo.invalid');
  // Derive the id position from the route template so a differently shaped
  // redirect route does not read the wrong segment.
  const idIndex = route.path.split('/').indexOf(':id');
  const id = decodeURIComponent(pathname.split('/')[idIndex] ?? '');
  return route.redirect.to.replace(':id', encodeURIComponent(id));
}

async function deepLinkTarget(page, state, origin, route, staticPaths, routeSamples = {}) {
  if (Object.hasOwn(routeSamples, route.path)) return routeSamples[route.path];
  if (!route.dynamic) return route.path;
  const segments = route.path.split('/').filter(Boolean);
  const firstDynamic = segments.findIndex((segment) => segment.startsWith(':') || segment.startsWith('*'));
  const parent = `/${segments.slice(0, firstDynamic).join('/')}`;
  const { capture } = await navigateObserved(page, state, origin, parent);
  assertRouteNetwork(capture, `link discovery for ${route.path}`);
  const links = page.locator(`a[href^="${route.linkPrefix}"]`);
  const total = await links.count();
  for (let index = 0; index < total; index++) {
    const href = await links.nth(index).getAttribute('href');
    if (!href || href.startsWith('http')) continue;
    const path = href.split('?')[0];
    if (staticPaths.has(path)) continue;
    return href;
  }
  throw new Error(`no rendered link under ${route.linkPrefix}; add artifact.routeSamples.${route.path} or a link`);
}

export async function runArtifactGate({
  artifactDir,
  outDir,
  head = null,
  matrix = readMatrix(),
} = {}) {
  const checks = [];
  const shots = [];
  const limits = [...LIMITS];
  const root = resolve(artifactDir);
  assert(existsSync(join(root, 'index.html')), `no index.html in ${root}`);
  const config = matrix.artifact;
  // The metadata exclusions are an explicit matrix contract, never a fallback
  // or something inferred from directory contents.
  assertManifestFiles(matrix);
  const metadataFiles = config.manifestFiles;
  const digest = hashArtifact(root, { manifestFile: config.manifestFile, manifestFiles: metadataFiles });
  const read = readArtifactManifest(root, { manifestFile: config.manifestFile });

  await record(checks, 'baseline.matrix-drift', 'baseline', async () => matrixDrift(matrix));
  const manifestIssues = read.manifest
    ? validateManifest({ manifest: read.manifest, digest, buildProfiles: config.buildProfiles })
    : [read.error];
  await record(checks, 'artifact.manifest', 'artifact', async () => {
    assert(manifestIssues.length === 0, manifestIssues.join('; '));
    return `sourceCommit ${read.manifest.sourceCommit}, profile ${read.manifest.buildProfile}, digest ${digest}`;
  });

  const headIssues = [];
  try {
    assertManifestHead(read.manifest, head);
  } catch (error) {
    headIssues.push(error instanceof Error ? error.message : String(error));
  }
  await record(checks, 'artifact.manifest-head', 'artifact', async () => {
    assert(headIssues.length === 0, headIssues.join('; '));
    return `manifest names head ${head}`;
  });

  const demoStamp = readDemoStamp(root, { manifest: read.manifest, head });
  await record(checks, 'artifact.demo-stamp', 'artifact', async () => {
    assert(demoStamp.issues.length === 0, demoStamp.issues.join('; '));
    return `demo.json sourceRevision ${demoStamp.stamp.sourceRevision}, profile ${demoStamp.stamp.profile}, version ${demoStamp.stamp.version} matches head, manifest and version.json`;
  });

  if (manifestIssues.length > 0 || headIssues.length > 0 || demoStamp.issues.length > 0) {
    // Do not spend a full browser journey on an artifact whose identity is
    // already invalid: report the refusal, keep every artifact check
    // unpassed, and let the same atomic predicate reject the stage.
    checks.push({
      id: 'artifact.exercise',
      stage: 'artifact',
      status: 'skipped',
      detail: `artifact identity or head invalid; browser exercise skipped: ${[
        ...manifestIssues,
        ...headIssues,
        ...demoStamp.issues,
      ]
        .slice(0, 3)
        .join('; ')}`,
    });
    return {
      checks: checks.map((check) =>
        check.stage === 'baseline' ? check : { ...check, artifactDigest: digest },
      ),
      artifacts: { root, digest, manifest: read.manifest, manifestPath: read.path },
      observations: [],
      shots: [],
      limits,
      driver: null,
      outDir,
    };
  }

  const server = await startStaticOrigin({ root });
  const { browser, metadata } = await launchReviewBrowser();
  const captures = [];
  const contextState = [];
  try {
    const observed = await openObservedContext(browser, { origin: server.origin });
    const { context, page, state } = observed;
    contextState.push({ name: 'primary', state, context });
    const origin = server.origin;

    await record(checks, 'artifact.first-visit', 'artifact', async () => {
      const { response, capture } = await navigateObserved(page, state, origin, '/');
      assert(response?.status() === 200, `first visit returned ${response?.status()}`);
      await page.locator(config.badge.selector).first().waitFor({ timeout: 20000 });
      await page.locator('#carbon-main, main').first().waitFor({ timeout: 20000 });
      await page
        .locator('a[href="/servers"], a[href^="/servers/"], [data-server]')
        .first()
        .waitFor({ timeout: 20000 });
      await assertNoErrorPage(page);
      const network = assertRouteNetwork(capture, '/ first visit');
      shots.push(join(outDir, 'first-visit.png'));
      await screenshot(page, shots.at(-1));
      return `rendered without credentials; ${network}`;
    });

    await record(checks, 'artifact.badge', 'artifact', async () => {
      const badge = page.locator(config.badge.selector).first();
      const text = (await badge.innerText()).trim();
      for (const expected of config.badge.text) {
        assert(text.includes(expected), `badge text ${JSON.stringify(text)} lacks ${expected}`);
      }
      return `visible badge: ${text}`;
    });

    // The badge text cannot prove the build published the source commit the
    // gate verified: the banner renders a compile-time constant, so a restamped
    // demo.json/version.json pair can pass JSON identity while the SPA shows a
    // different revision. Read the provenance paragraph the user actually sees
    // at the desktop viewport and bind it to --head.
    await record(checks, 'artifact.demo-stamp.rendered', 'artifact', async () => {
      const expected = `Source ${head.slice(0, 12)}`;
      const banner = page.locator('[data-demo-banner]').first();
      await banner.waitFor({ state: 'visible', timeout: 20000 });
      const provenance = await page.evaluate(() => {
        const root = document.querySelector('[data-demo-banner]');
        if (!root) return { found: false, visible: false, text: '' };
        const paragraph = [...root.querySelectorAll('p')].find((node) =>
          (node.textContent ?? '').trim().startsWith('Source '),
        );
        if (!paragraph) {
          return {
            found: false,
            visible: false,
            text: (root.textContent ?? '').replace(/\s+/g, ' ').trim(),
          };
        }
        const style = getComputedStyle(paragraph);
        const rect = paragraph.getBoundingClientRect();
        return {
          found: true,
          visible:
            style.display !== 'none' &&
            style.visibility !== 'hidden' &&
            rect.width > 0 &&
            rect.height > 0,
          text: (paragraph.textContent ?? '').replace(/\s+/g, ' ').trim(),
        };
      });
      assert(
        provenance.found,
        `[data-demo-banner] has no provenance paragraph; rendered banner text ${JSON.stringify(provenance.text)}`,
      );
      assert(
        provenance.visible,
        `[data-demo-banner] provenance paragraph is hidden at the primary viewport (width must be at least 640); expected ${JSON.stringify(expected)} but the rendered source is not observable (${JSON.stringify(provenance.text)})`,
      );
      assert(
        provenance.text === expected,
        `[data-demo-banner] provenance ${JSON.stringify(provenance.text)} does not match expected ${JSON.stringify(expected)}`,
      );
      return `rendered banner shows ${JSON.stringify(provenance.text)}`;
    });

    const staticPaths = new Set(matrix.routes.filter((route) => !route.dynamic).map((route) => route.path));
    for (const route of matrix.routes) {
      let routeCapture = null;
      await record(checks, `artifact.deep-link.${route.path}`, 'artifact', async () => {
        const href = await deepLinkTarget(
          page,
          state,
          origin,
          route,
          staticPaths,
          config.routeSamples ?? {},
        );
        const { response, capture } = await navigateObserved(page, state, origin, href);
        routeCapture = capture;
        assert(response?.status() === 200, `${route.path} returned ${response?.status()}`);
        await page.locator('#carbon-main, main').first().waitFor({ timeout: 20000 });
        await assertNoErrorPage(page);
        if (route.redirect) {
          // adapter-static answers the deep link with the SPA shell (HTTP 200);
          // the redirect happens in the client router via replaceState, so poll
          // the location instead of waiting for a navigation event.
          const target = new URL(redirectTarget(route, href), origin);
          // A redirect must change the URL. If the sample already points at the
          // destination, waiting would pass without visiting the redirect route.
          const visited = new URL(href, origin);
          assert(
            visited.pathname !== target.pathname,
            `${route.path} visited ${visited.pathname}, which is already the redirect destination ${target.pathname}; the sample must visit the redirect route itself`,
          );
          const expectedSearch = Object.fromEntries(target.searchParams);
          await page.waitForFunction(
            ({ pathname, search }) => {
              if (location.pathname !== pathname) return false;
              const params = new URLSearchParams(location.search);
              return Object.entries(search).every(([key, value]) => params.get(key) === value);
            },
            { pathname: target.pathname, search: expectedSearch },
            { timeout: 20000 },
          );
          const finalUrl = new URL(page.url());
          assert(
            finalUrl.pathname === target.pathname,
            `${route.path} ended at ${finalUrl.pathname}, expected ${target.pathname}`,
          );
          for (const [key, value] of Object.entries(expectedSearch)) {
            assert(
              finalUrl.searchParams.get(key) === value,
              `${route.path} final URL ${finalUrl.pathname}${finalUrl.search} is missing ${key}=${value}`,
            );
          }
        }
        if (route.probe) {
          await page.locator(route.probe).first().waitFor({ state: 'visible', timeout: 20000 });
        }
        return route.probe ? `${href} rendered with ${route.probe}` : `${href} rendered`;
      });
      await record(checks, `artifact.route-network.${route.path}`, 'artifact', async () => {
        assert(routeCapture, `${route.path} navigation did not complete, so no settled traffic was captured`);
        return assertRouteNetwork(routeCapture, route.path);
      });
    }

    let seedStop = 0;
    await record(checks, 'artifact.isolation.declared-visit', 'artifact', async () => {
      const { capture } = await navigateObserved(page, state, origin, config.mutation.path);
      await page.locator(config.mutation.startSelector).first().waitFor({ timeout: 20000 });
      seedStop = await countButtons(page, 'Stop');
      await page.locator(config.mutation.stopSelector).first().waitFor({ timeout: 20000 });
      const network = assertRouteNetwork(capture, config.mutation.path);
      shots.push(join(outDir, 'isolation-a-seed.png'));
      await screenshot(page, shots.at(-1));
      return `seed shows ${seedStop} running server actions; ${network}`;
    });

    const second = await openObservedContext(browser, { origin });
    contextState.push({ name: 'second', state: second.state, context: second.context });
    let firstStop = 0;
    let secondStop = 0;
    await record(checks, 'artifact.isolation.two-contexts', 'artifact', async () => {
      const secondVisit = await navigateObserved(second.page, second.state, origin, config.mutation.path);
      assertRouteNetwork(secondVisit.capture, `visitor B ${config.mutation.path}`);
      await second.page.locator(config.mutation.startSelector).first().waitFor({ timeout: 20000 });
      assert((await countButtons(second.page, 'Stop')) === seedStop, 'second context did not start at the seed');

      await page.locator(config.mutation.startSelector).first().click();
      await waitForCount(page, 'Stop', seedStop + 1, config.mutation.settleMs);
      firstStop = await countButtons(page, 'Stop');
      shots.push(join(outDir, 'isolation-a-mutated.png'));
      await screenshot(page, shots.at(-1));

      // Two independent writes in the second visitor: if state leaked, the
      // first visitor would also show them after a reload.
      await second.page.locator(config.mutation.startSelector).first().click();
      await waitForCount(second.page, 'Stop', seedStop + 1, config.mutation.settleMs);
      await second.page.locator(config.mutation.startSelector).first().click();
      await waitForCount(second.page, 'Stop', seedStop + 2, config.mutation.settleMs);
      secondStop = await countButtons(second.page, 'Stop');
      shots.push(join(outDir, 'isolation-b-mutated.png'));
      await screenshot(second.page, shots.at(-1));

      const reloadSince = captureCursor(state);
      await page.reload({ waitUntil: 'domcontentloaded' });
      await settleNetwork(page, state);
      assertRouteNetwork(
        await evaluateCapture(state, origin, { since: reloadSince }),
        `visitor A reload ${config.mutation.path}`,
      );
      await page.locator(config.mutation.startSelector).first().waitFor({ timeout: 20000 });
      const reloaded = await countButtons(page, 'Stop');
      // The demo is per-tab in-memory state: reload starts a fresh visitor and
      // must not surface the second visitor's writes.
      assert(
        reloaded === seedStop,
        `first visitor reloaded to ${reloaded} running servers, want fresh seed ${seedStop}`,
      );
      return `seed ${seedStop}; visitor A ${firstStop}; visitor A reload ${reloaded}; visitor B ${secondStop}`;
    });

    let createdServerName = '';
    let seedServerRows = 0;
    await record(checks, 'artifact.journey.create', 'artifact', async () => {
      seedServerRows = await page.locator(SERVER_TABLE_ROWS).count();
      assert(
        seedServerRows > 0,
        `seed inventory shows ${seedServerRows} rows, want at least one before the create journey`,
      );
      createdServerName = demoJourneyName(new Date().toISOString());

      const visit = await navigateObserved(page, state, origin, '/servers/new');
      assertRouteNetwork(visit.capture, '/servers/new');
      await page.locator('#name').waitFor({ timeout: 20000 });
      await page.locator('#name').fill(createdServerName);
      for (let step = 1; step <= 4; step++) {
        await page.getByRole('button', { name: 'Next Step', exact: true }).click();
        await page.waitForFunction(
          (label) => (document.body.innerText ?? '').includes(label),
          `Step ${step + 1}:`,
          { timeout: 20000 },
        );
      }

      const submit = page.getByRole('button', { name: 'Create Server', exact: true });
      await submit.waitFor({ state: 'visible', timeout: 20000 });
      await page.waitForFunction(
        () =>
          [...document.querySelectorAll('button')].some(
            (button) => (button.textContent ?? '').includes('Create Server') && !button.disabled,
          ),
        undefined,
        { timeout: 30000 },
      );

      // Keyboard path: the footer Previous button is the documented landmark
      // immediately before the submit in DOM order. Tab once, require focus on
      // the submit, then activate it with Enter rather than a mouse click.
      const landmark = page.getByRole('button', { name: 'Previous', exact: true });
      await landmark.focus();
      const landmarkFocus = await focusedControl(page);
      assert(
        landmarkFocus.text.includes('Previous'),
        `landmark focus landed on ${JSON.stringify(landmarkFocus.text || landmarkFocus.tag)}`,
      );
      await page.keyboard.press('Tab');
      const submitFocus = await focusedControl(page);
      assert(
        submitFocus.text === 'Create Server' && submitFocus.type === 'submit',
        `Tab from Previous focused ${JSON.stringify(submitFocus.text)} (${submitFocus.tag}${submitFocus.type ? ` type=${submitFocus.type}` : ''}), not the Create Server submit button`,
      );
      await page.keyboard.press('Enter');

      await page.waitForURL(
        (url) => /^\/servers\/demo-server-created-\d+$/.test(url.pathname),
        { timeout: 30000 },
      );
      await page
        .locator('h1')
        .filter({ hasText: createdServerName })
        .first()
        .waitFor({ timeout: 20000 });
      await assertNoErrorPage(page);
      shots.push(join(outDir, 'journey-created-detail.png'));
      await screenshot(page, shots.at(-1));

      const back = page.getByRole('link', { name: 'Back to servers' }).first();
      await back.waitFor({ timeout: 20000 });
      await back.click();
      await page.waitForURL((url) => url.pathname === '/servers', { timeout: 20000 });
      await page.locator(SERVER_TABLE_ROWS).first().waitFor({ timeout: 20000 });

      const createdRow = page.locator(SERVER_TABLE_ROWS).filter({ hasText: createdServerName }).first();
      await createdRow.waitFor({ timeout: 20000 });
      const rowText = (await createdRow.innerText()).replace(/\s+/g, ' ').trim();
      assert(
        /STOPPED/i.test(rowText),
        `created row for ${createdServerName} lacks a STOPPED status indicator: ${rowText}`,
      );
      const listedRows = await page.locator(SERVER_TABLE_ROWS).count();
      assert(
        listedRows === seedServerRows + 1,
        `primary inventory shows ${listedRows} rows after create, want ${seedServerRows + 1}`,
      );
      await assertNoErrorPage(page);
      shots.push(join(outDir, 'journey-created-list.png'));
      await screenshot(page, shots.at(-1));

      const visitor = await openObservedContext(browser, { origin });
      let secondRows = 0;
      try {
        const secondVisit = await navigateObserved(visitor.page, visitor.state, origin, '/servers');
        assertRouteNetwork(secondVisit.capture, `journey visitor B /servers`);
        await visitor.page.locator(SERVER_TABLE_ROWS).first().waitFor({ timeout: 20000 });
        secondRows = await visitor.page.locator(SERVER_TABLE_ROWS).count();
        assert(
          secondRows === seedServerRows,
          `fresh context shows ${secondRows} servers, want seed ${seedServerRows}`,
        );
        assert(
          (await visitor.page.getByText(createdServerName, { exact: true }).count()) === 0,
          `fresh context shows the created server ${createdServerName}`,
        );
        assert(
          (await page.getByText(createdServerName, { exact: true }).count()) > 0,
          `primary context lost the created server ${createdServerName} after visitor B visited`,
        );
        for (const [name, ctx] of [
          ['primary', context],
          ['journey-second', visitor.context],
        ]) {
          const cookies = await ctx.cookies();
          assert(cookies.length === 0, `${name} context stored cookies`);
        }
        shots.push(join(outDir, 'journey-second-context.png'));
        await screenshot(visitor.page, shots.at(-1));
      } finally {
        await visitor.context.close();
      }

      return `created ${createdServerName} through #name, Next Step x4, focus Previous -> Tab -> Enter on Create Server (type=submit); detail h1 rendered; /servers row shows STOPPED and ${listedRows} rows; fresh context ${secondRows} rows without the name; no cookies`;
    });

    let beforeReset = 0;
    let resetStop = 0;
    await record(checks, 'artifact.reset', 'artifact', async () => {
      // The preceding reload already restored the seed, so clicking reset there
      // would pass even if it did nothing. Mutate this visitor first and require
      // reset to undo that write.
      const reset = page.locator(config.reset.selector).first();
      await reset.waitFor({ timeout: 20000 });
      await page.locator(config.mutation.startSelector).first().click();
      await waitForCount(page, 'Stop', seedStop + 1, config.mutation.settleMs);
      beforeReset = await countButtons(page, 'Stop');
      assert(
        beforeReset === seedStop + 1,
        `visitor A shows ${beforeReset} running servers before reset, want a write at ${seedStop + 1}`,
      );
      await reset.click();
      await page.waitForFunction(
        (target) => document.querySelectorAll('button[title="Stop"]').length === target,
        seedStop,
        { timeout: config.mutation.settleMs },
      );
      resetStop = await countButtons(page, 'Stop');
      assert(resetStop === seedStop, `reset left ${resetStop} running servers, want ${seedStop}`);
      if (createdServerName) {
        // Reset may land on the dashboard; read the inventory explicitly so the
        // created row cannot hide outside the current view.
        const restoredVisit = await navigateObserved(page, state, origin, '/servers');
        assertRouteNetwork(restoredVisit.capture, '/servers after reset');
        await page.locator(SERVER_TABLE_ROWS).first().waitFor({ timeout: 20000 });
        assert(
          (await page.getByText(createdServerName, { exact: true }).count()) === 0,
          `reset left the created server ${createdServerName} in the inventory`,
        );
        if (seedServerRows > 0) {
          const restoredRows = await page.locator(SERVER_TABLE_ROWS).count();
          assert(
            restoredRows === seedServerRows,
            `reset left ${restoredRows} server rows, want seed ${seedServerRows}`,
          );
        }
      }
      await page.locator(config.badge.selector).first().waitFor({ timeout: 10000 });
      shots.push(join(outDir, 'reset.png'));
      await screenshot(page, shots.at(-1));
      return `visitor A showed ${beforeReset} running servers before reset; reset restored ${resetStop}, want seed ${seedStop}`;
    });

    await record(checks, 'artifact.reserved-paths', 'artifact', async () => {
      for (const path of [
        '/api/v1/servers',
        '/ws',
        '/carbonpanel.v1.ServerService/ListServers',
        '/missing-asset.js',
      ]) {
        const response = await context.request.get(`${origin}${path}`, { failOnStatusCode: false });
        const type = response.headers()['content-type'] ?? '';
        const body = await response.text();
        assert(response.status() === 404, `${path} returned ${response.status()}`);
        assert(!type.includes('text/html'), `${path} served HTML`);
        assert(!body.includes('<html'), `${path} served the SPA shell`);
      }
      return 'reserved prefixes and missing assets fail closed';
    });

    await record(checks, 'artifact.storage', 'artifact', async () => {
      for (const { name, context } of contextState) {
        const cookies = await context.cookies();
        assert(cookies.length === 0, `${name} context stored cookies`);
      }
      const storage = await page.evaluate(() => {
        const dump = (store) => JSON.stringify(Object.fromEntries(Object.entries(store)));
        return { local: dump(localStorage), session: dump(sessionStorage) };
      });
      const credential = /(auth[_-]?token|access[_-]?token|cp_session|bearer)/i;
      assert(!credential.test(storage.local), 'localStorage holds an authentication token');
      assert(!credential.test(storage.session), 'sessionStorage holds an authentication token');
      return 'no cookies and no authentication token in page storage';
    });

    for (const viewport of config.viewports) {
      for (const theme of config.themes) {
        await record(checks, `artifact.responsive.${viewport.name}.${theme}`, 'artifact', async () => {
          const view = await openObservedContext(browser, { origin, viewport, colorScheme: theme });
          contextState.push({ name: `${viewport.name}-${theme}`, state: view.state, context: view.context });
          try {
            const { capture } = await navigateObserved(view.page, view.state, origin, '/');
            await view.page.locator(config.badge.selector).first().waitFor({ timeout: 20000 });
            await view.page.locator(`html[data-carbon-theme="${theme}"]`).waitFor({ timeout: 20000 });
            assertRouteNetwork(capture, `${viewport.name}-${theme} /`);
            await assertNoHorizontalOverflow(view.page);
            const file = join(outDir, `home-${viewport.name}-${theme}.png`);
            shots.push(file);
            await screenshot(view.page, file);
            return `${viewport.width}x${viewport.height} ${theme}, no horizontal overflow`;
          } finally {
            await view.context.close();
          }
        });
      }
    }

    await record(checks, 'artifact.errors', 'artifact', async () => {
      const errors = contextState.flatMap(({ name, state }) =>
        state.pageErrors.map((error) => `${name}: ${error}`),
      );
      assert(errors.length === 0, `uncaught page errors: ${errors.slice(0, 3).join('; ')}`);
      return 'no uncaught page errors';
    });

    await record(checks, 'artifact.network', 'artifact', async () => {
      let violations = [];
      let requests = 0;
      for (const { name, state } of contextState) {
        const capture = await evaluateCapture(state, origin);
        captures.push({ name, capture });
        violations.push(...capture.violations.map((item) => ({ context: name, ...item })));
        requests += capture.evaluated.length;
      }
      const earlier = captures.filter(({ capture }) => capture.serviceWorkerRequests > 0);
      if (earlier.length) limits.push('service worker traffic was observed and classified like any other request');
      assert(
        violations.length === 0,
        violations
          .slice(0, 5)
          .map((item) => `${item.context} ${item.kind} ${item.request.url}`)
          .join('; '),
      );
      return `${requests} requests and ${captures.reduce((sum, { capture }) => sum + (capture.counts.websocket ?? 0), 0)} socket attempts stayed on the static allowlist`;
    });

    await record(checks, 'public.manifest-head', 'public', async () => {
      assert(head, 'public eligibility needs --head <sha>');
      assert(read.manifest?.sourceCommit === head, `manifest sourceCommit does not match head ${head}`);
      return `manifest names head ${head}`;
    });

    await record(checks, 'public.method-declarations', 'public', async () => {
      const pending = pendingMethods(matrix);
      assert(pending.length === 0, `${pending.length} methods pending; first ${pending[0]?.key}`);
      return 'every generated method is modeled or explicitly unavailable';
    });

    await context.close();
  } finally {
    await browser.close();
    await server.close();
  }

  const observations = captures.flatMap(({ name, capture }) =>
    capture.violations.map((item) => ({
      context: name,
      kind: item.kind,
      detail: item.detail,
      url: item.request.url,
      method: item.request.method,
      resourceType: item.request.resourceType,
    })),
  );

  return {
    checks: checks.map((check) =>
      check.stage === 'baseline' ? check : { ...check, artifactDigest: digest },
    ),
    artifacts: { root, digest, manifest: read.manifest, manifestPath: read.path },
    observations,
    shots,
    limits,
    driver: metadata,
    outDir,
  };
}

export function formatCheckResult(status) {
  if (status === 'passed') return 'pass';
  if (status === 'failed') return 'fail';
  if (status === 'skipped') return 'skipped';
  return 'unknown';
}

/**
 * Render a path for the human-readable report without leaking the machine's
 * absolute layout. Files under the report directory stay outDir-relative; other
 * absolute paths fall back to their basename.
 */
export function portablePath(target, outDir) {
  if (!isAbsolute(target)) return target;
  const rel = relative(resolve(outDir), resolve(target));
  if (rel && !rel.startsWith('..') && !isAbsolute(rel)) return rel.split(sep).join('/');
  return basename(target);
}

/**
 * Screenshots live in the report directory in normal runs. A screenshot from
 * anywhere else is copied into <outDir>/evidence when it exists, so the report
 * never depends on an absolute host path (and stays portable as an artifact).
 * A basename collision with different content gets a deterministic numbered
 * name rather than silently overwriting the earlier evidence.
 */
function reportEvidencePath(file, outDir) {
  const absolute = resolve(file);
  const rel = relative(resolve(outDir), absolute);
  if (rel && !rel.startsWith('..') && !isAbsolute(rel)) return rel.split(sep).join('/');

  const name = basename(absolute);
  const evidenceDir = join(outDir, 'evidence');
  if (existsSync(absolute)) {
    mkdirSync(evidenceDir, { recursive: true });
    const source = readFileSync(absolute);
    const dot = name.lastIndexOf('.');
    const stem = dot > 0 ? name.slice(0, dot) : name;
    const suffix = dot > 0 ? name.slice(dot) : '';
    let target = join(evidenceDir, name);
    for (let index = 1; existsSync(target) && !readFileSync(target).equals(source); index += 1) {
      target = join(evidenceDir, `${stem}-${index}${suffix}`);
    }
    copyFileSync(absolute, target);
    return `evidence/${basename(target)}`;
  }

  const repoRel = relative(resolve(ROOT), absolute);
  if (repoRel && !repoRel.startsWith('..') && !isAbsolute(repoRel)) return repoRel.split(sep).join('/');
  return name;
}

function evidencePaths(shots, outDir) {
  return shots.map((shot) => reportEvidencePath(shot, outDir));
}

/**
 * Render the human report from a gate result. Evidence paths are shown relative
 * to the output directory so the report never leaks an absolute temp path.
 */
export function renderReport(
  result,
  { target, head, eligibility, screenshots = evidencePaths(result.shots ?? [], result.outDir) },
) {
  const checks = result.checks ?? [];
  const exerciseSkipped = checks.some(
    (check) => check.id === 'artifact.exercise' && check.status === 'skipped',
  );
  const [verdict, ...eligibilityDetail] = formatEligibility(eligibility).split('\n');
  const expectedChecks = Array.isArray(eligibility?.expectedChecks)
    ? eligibility.expectedChecks
    : [];
  const lines = [
    '# Public demo browser gate',
    '',
    `Target stage: \`${target}\``,
    result.artifacts
      ? `Artifact: \`${portablePath(result.artifacts.root, result.outDir)}\``
      : 'Artifact: none (baseline self-test)',
    result.artifacts ? `Digest: \`${result.artifacts.digest}\`` : null,
    head ? `Head: \`${head}\`` : null,
    '',
    `**${verdict}**`,
    '',
    ...eligibilityDetail,
    '',
    ...(expectedChecks.length > 0
      ? ['## Expected checks', '', ...expectedChecks.map((id) => `- \`${id}\``), '']
      : []),
    '| Check | Stage | Result | Detail |',
    '| --- | --- | --- | --- |',
    ...checks.map(
      (check) =>
        `| ${check.id} | ${check.stage} | ${formatCheckResult(check.status)} | ${(check.detail ?? '').replace(/\|/g, '\\|')} |`,
    ),
  ].filter((line) => line !== null);
  const targetIndex = stageIndex(target);
  const outOfTarget = checks.filter(
    (check) => stageIndex(check.stage) > targetIndex && check.status !== 'passed',
  );
  if (outOfTarget.length > 0) {
    lines.push(
      '',
      `Rows beyond ${target} are recorded for context and do not affect this target's verdict.`,
    );
  }
  if ((result.observations ?? []).length > 0) {
    lines.push('', '## Observed violations', '', '```', ...result.observations.map((item) => JSON.stringify(item)), '```');
  }
  lines.push(
    '',
    '## Screenshots',
    '',
    'All paths are relative to this report\'s output directory.',
    '',
    screenshots.length
      ? screenshots.map((shot) => `- \`${shot}\``).join('\n')
      : exerciseSkipped
        ? '- none (browser exercise skipped)'
        : '- none in this stage',
    '',
    '## Limits',
    '',
    (result.limits ?? LIMITS).map((limit) => `- ${limit}`).join('\n'),
    '',
  );
  return lines.join('\n');
}

export function writeReports(
  result,
  { target, head, extra = {}, expectedChecks = null, matrix = readMatrix() },
) {
  const { outDir } = result;
  mkdirSync(outDir, { recursive: true });
  // Artifact and public reports must be judged against the canonical set derived
  // from the same matrix the run consumed. A caller-supplied subset would let a
  // partial run pass, so it is ignored here instead of trusted at the boundary.
  // Baseline keeps the exact self-test set the caller supplies: those ids are
  // not artifact ids and cannot be derived from the matrix.
  //
  // Validate before deriving or rendering: a malformed matrix must surface as a
  // blocker in the report, never as an incidental throw from id derivation.
  const matrixIssues = target === 'baseline' ? [] : matrixReportIssues(matrix);
  const requiredChecks =
    target === 'baseline'
      ? expectedChecks
      : matrixIssues.length === 0
        ? expectedArtifactChecks({ matrix, target })
        : [];
  const eligibility = evaluateEligibility({
    target,
    checks: result.checks,
    artifact: result.artifacts ?? null,
    head,
    matrix: matrixIssues.length === 0 ? matrix : null,
    expectedChecks: requiredChecks,
  });
  if (matrixIssues.length > 0) {
    eligibility.blockers.unshift(...matrixIssues.map((issue) => `matrix: ${issue}`));
    eligibility.eligible = eligibility.blockers.length === 0;
  }
  const screenshots = evidencePaths(result.shots ?? [], outDir);
  const report = {
    schemaVersion: 1,
    scope: 'public-demo-browser-gate',
    target,
    head,
    ...extra,
    driver: result.driver,
    artifact: result.artifacts ?? null,
    expectedChecks: eligibility.expectedChecks,
    checks: result.checks,
    observations: result.observations ?? [],
    screenshots,
    eligibility,
    limits: result.limits ?? LIMITS,
  };
  writeFileSync(join(outDir, 'gate.json'), `${JSON.stringify(report, null, 2)}\n`, 'utf8');
  if (result.driver) {
    writeFileSync(join(outDir, 'browser.json'), `${JSON.stringify(result.driver, null, 2)}\n`, 'utf8');
  }

  const output = renderReport(result, { target, head, eligibility, screenshots });
  writeFileSync(join(outDir, 'report.md'), `${output}\n`, 'utf8');
  process.stdout.write(`${output}\n`);
  return eligibility;
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  if (args['update-matrix']) return updateMatrix();
  const outDir = resolve(args.out ?? DEFAULT_OUT);
  const head = typeof args.head === 'string' ? args.head : null;

  if (args['self-test']) {
    mkdirSync(outDir, { recursive: true });
    const result = await runSelfTest({ outDir });
    const eligibility = writeReports(result, {
      target: 'baseline',
      head,
      extra: { mode: 'self-test' },
      expectedChecks: expectedSelfTestChecks(),
    });
    process.exitCode = eligibility.eligible ? 0 : 1;
    return;
  }
  if (typeof args.artifact === 'string') {
    // Validate before runArtifactGate: a contradictory target must be a usage
    // error, never a browser run with a mislabelled verdict.
    const target = assertTargetCompatible({
      target: typeof args.target === 'string' ? args.target : undefined,
      artifactDir: args.artifact,
    });
    // A rejected invocation must not leave an empty directory behind, so the
    // output directory is created only after the target guard has passed.
    mkdirSync(outDir, { recursive: true });
    const matrix = readMatrix();
    const result = await runArtifactGate({
      artifactDir: args.artifact,
      outDir,
      head,
      matrix,
    });
    const eligibility = writeReports(result, {
      target,
      head,
      extra: { mode: 'artifact' },
      expectedChecks: expectedArtifactChecks({ matrix, target }),
      matrix,
    });
    process.exitCode = eligibility.eligible ? 0 : 1;
    return;
  }
  throw new Error(
    'usage: node scripts/demo-gate/run.mjs --self-test | --artifact <dir> --head <sha> [--target artifact|public] | --update-matrix',
  );
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((error) => {
    console.error(error instanceof Error ? error.message : error);
    process.exitCode = 2;
  });
}
