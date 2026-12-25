// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  buildMatrix,
  declarationEvidencePath,
  defaultArtifactConfig,
  MATRIX_DOC_PATH,
  MATRIX_PATH,
  METHOD_STATUSES,
  pendingMethods,
  readMatrix,
  REDIRECT_ROUTES,
  renderMatrixMarkdown,
  scanProto,
  scanRoutes,
  validateMatrix,
} from './inventory.mjs';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));

test('the committed matrix is reproduced exactly from routes and protobuf contracts', () => {
  const committed = readMatrix();
  const built = buildMatrix({ root: ROOT, existing: committed });
  assert.equal(`${JSON.stringify(built, null, 2)}\n`, readFileSync(MATRIX_PATH, 'utf8'));
  assert.equal(renderMatrixMarkdown(built), readFileSync(MATRIX_DOC_PATH, 'utf8'));
  assert.deepEqual(validateMatrix(built), []);
});

test('every compiled route and generated method is represented once', () => {
  const matrix = readMatrix();
  const routes = scanRoutes(ROOT);
  const { methods } = scanProto(ROOT);
  assert.equal(matrix.routes.length, routes.length);
  assert.deepEqual(
    matrix.routes.map((route) => route.path),
    routes.map((route) => route.path),
  );
  assert.equal(new Set(matrix.routes.map((route) => route.path)).size, matrix.routes.length);
  assert.equal(matrix.methods.length, methods.length);
  assert.equal(new Set(matrix.methods.map((method) => method.key)).size, matrix.methods.length);
  // A new or renamed generated method changes this ordered key set; the matrix
  // cannot silently grow an unclassified method or keep a stale one.
  assert.deepEqual(
    matrix.methods.map((method) => method.key),
    methods.map((method) => method.key),
  );
  assert.ok(matrix.routes.some((route) => route.path === '/'));
  assert.ok(matrix.routes.some((route) => route.dynamic));
  assert.ok(matrix.methods.some((method) => method.key === 'ServerService.ListServers'));
  assert.ok(matrix.methods.every((method) => ['unary', 'server', 'client', 'bidi'].includes(method.stream)));
});

test('no generated method is left pending in the checked-in matrix', () => {
  const matrix = readMatrix();
  const pending = pendingMethods(matrix);
  assert.deepEqual(
    pending.map((method) => method.key),
    [],
    `pending dispositions: ${pending.map((method) => method.key).join(', ')}`,
  );
  assert.equal(matrix.declarations && Object.keys(matrix.declarations).length, matrix.methods.length);
});

test('every declaration has evidence that names an existing repository path', () => {
  const matrix = readMatrix();
  for (const [key, declaration] of Object.entries(matrix.declarations)) {
    assert.ok(['modeled', 'unavailable'].includes(declaration.status), `${key} status`);
    assert.equal(typeof declaration.evidence, 'string', `${key} evidence`);
    assert.ok(declaration.evidence.trim().length > 0, `${key} evidence is empty`);
    const path = declarationEvidencePath(declaration.evidence);
    assert.ok(path, `${key} evidence does not start with a repo path: ${declaration.evidence}`);
    assert.ok(existsSync(join(ROOT, path)), `${key} evidence path does not exist: ${path}`);
  }
  assert.deepEqual(validateMatrix(matrix, { root: ROOT }), []);
  assert.deepEqual(validateMatrix(matrix), []);
});

test('modeled evidence names a handler that still appears in the referenced file', () => {
  const matrix = readMatrix();
  for (const method of matrix.methods.filter((entry) => entry.status === 'modeled')) {
    const separator = method.evidence.indexOf('#');
    assert.ok(separator > 0, `${method.key} modeled evidence has no handler anchor`);
    const path = declarationEvidencePath(method.evidence);
    const anchor = method.evidence.slice(separator + 1).split(/[\s—(]/)[0];
    const identifier = anchor.split('.').at(-1);
    assert.ok(identifier, `${method.key} modeled evidence has no handler name`);
    const source = readFileSync(join(ROOT, path), 'utf8');
    assert.ok(source.includes(identifier), `${method.key} handler ${anchor} is missing from ${path}`);
  }
});

test('a non-pending evidence path that does not exist is rejected when a root is supplied', () => {
  const matrix = readMatrix();
  const copy = structuredClone(matrix);
  const key = copy.methods[0].key;
  copy.methods[0] = { ...copy.methods[0], status: 'unavailable', evidence: 'web/does/not/exist.ts — missing' };
  copy.declarations[key] = { status: 'unavailable', evidence: 'web/does/not/exist.ts — missing' };
  const issues = validateMatrix(copy, { root: ROOT });
  assert.ok(issues.some((issue) => issue.includes(key) && issue.includes('does not exist')));
});

test('dynamic routes expose a static link prefix, not a parameterised one', () => {
  for (const route of readMatrix().routes.filter((item) => item.dynamic)) {
    assert.match(route.linkPrefix, /^\/[\w\-/]*\/$/, route.path);
    assert.doesNotMatch(route.linkPrefix, /[:*]/, route.path);
  }
});

test('deep-link probes are stable selectors and cover the routes the shell used to hide', () => {
  const matrix = readMatrix();
  const probes = new Map(matrix.routes.map((route) => [route.path, route.probe]));
  for (const path of [
    '/players',
    '/modpacks/studio',
    '/worlds',
    '/worlds/:server/:world',
    '/settings',
    '/library',
    '/docs/api',
  ]) {
    assert.ok(probes.get(path), `${path} has no content probe`);
    assert.match(probes.get(path), /^\[data-/, `${path} probe must be a data hook`);
  }
  // Copy text such as "Server Overview" is not a route contract.
  for (const [path, probe] of probes) {
    if (!probe) continue;
    assert.doesNotMatch(probe, /[A-Z][a-z]+ [A-Z]/, `${path} probe looks like copy text`);
  }
});

test('static routes that used to have no probe now name a data hook', () => {
  const probes = new Map(readMatrix().routes.map((route) => [route.path, route.probe]));
  const expected = {
    '/changelog': '[data-testid="changelog-page"]',
    '/library/import': '[data-testid="library-import-page"]',
    '/library/new': '[data-testid="library-new-page"]',
    '/login': '[data-testid="showcase-dashboard-content"]',
    '/servers/new': '[data-testid="server-new-page"]',
  };
  for (const [path, probe] of Object.entries(expected)) {
    assert.equal(probes.get(path), probe, `${path} probe`);
  }
});

test('every route must name a non-empty string probe', () => {
  const matrix = readMatrix();
  assert.deepEqual(
    matrix.routes
      .filter((route) => typeof route.probe !== 'string' || route.probe.trim() === '')
      .map((route) => route.path),
    [],
  );
  for (const probe of [null, undefined, '   ']) {
    const copy = structuredClone(matrix);
    const path = copy.routes[0].path;
    if (probe === undefined) delete copy.routes[0].probe;
    else copy.routes[0].probe = probe;
    const issues = validateMatrix(copy);
    assert.ok(
      issues.includes(`route ${path} has no probe`),
      `${String(probe)} probe should be rejected: ${issues.join('; ')}`,
    );
  }
});

test('dynamic deep-link samples point at real fixtures, including an opaque world key', () => {
  const samples = readMatrix().artifact.routeSamples;
  const world = samples['/worlds/:server/:world'];
  assert.ok(world, 'world sample is configured');
  const match = /^\/worlds\/([^/]+)\/w1\.([A-Za-z0-9_-]+)$/.exec(world);
  assert.ok(match, `world sample is an opaque w1 key: ${world}`);
  const packed = JSON.parse(Buffer.from(match[2], 'base64url').toString('utf8'));
  assert.deepEqual(packed.slice(0, 3), [2, match[1], 'world']);
  assert.equal(samples['/modpacks/studio/:id'], '/modpacks/studio/sample');
});

test('every artifact input the gate consumes is validated at its matrix field', () => {
  const matrix = readMatrix();
  assert.deepEqual(validateMatrix(matrix), []);

  const empty = structuredClone(matrix);
  empty.artifact.viewports = [];
  empty.artifact.themes = [];
  const emptyIssues = validateMatrix(empty);
  assert.ok(
    emptyIssues.includes('artifact.viewports must be a non-empty array of viewport objects'),
    emptyIssues.join('; '),
  );
  assert.ok(
    emptyIssues.includes('artifact.themes must be a non-empty array of unique non-empty strings'),
    emptyIssues.join('; '),
  );

  const viewport = structuredClone(matrix);
  viewport.artifact.viewports = [
    { name: 'desktop', width: 0, height: 900.5 },
    { name: 'desktop', width: 390, height: 844 },
    { name: '  ', width: 1, height: 1 },
    null,
  ];
  const viewportIssues = validateMatrix(viewport);
  assert.ok(viewportIssues.includes('artifact.viewports[0].width must be a positive integer'));
  assert.ok(viewportIssues.includes('artifact.viewports[0].height must be a positive integer'));
  assert.ok(
    viewportIssues.includes('artifact.viewports[1].name duplicates viewport name "desktop"'),
  );
  assert.ok(viewportIssues.includes('artifact.viewports[2].name must be a non-empty string'));
  assert.ok(viewportIssues.includes('artifact.viewports[3] must be an object'));

  const theme = structuredClone(matrix);
  theme.artifact.themes = ['light', 'light', '  '];
  const themeIssues = validateMatrix(theme);
  assert.ok(themeIssues.includes('artifact.themes[1] duplicates theme "light"'));
  assert.ok(themeIssues.includes('artifact.themes[2] must be a non-empty string'));

  const surfaces = structuredClone(matrix);
  surfaces.artifact.badge.selector = ' ';
  surfaces.artifact.badge.text = [];
  surfaces.artifact.reset.selector = '';
  surfaces.artifact.buildProfiles = ['demo', ''];
  surfaces.artifact.manifestFile = '';
  surfaces.artifact.manifestFiles = ['demo-manifest.json'];
  const surfaceIssues = validateMatrix(surfaces);
  for (const issue of [
    'artifact.badge.selector must be a non-empty string',
    'artifact.badge.text must be a non-empty array of non-empty strings',
    'artifact.reset.selector must be a non-empty string',
    'artifact.buildProfiles[1] must be a non-empty string',
    'artifact.manifestFile must be a non-empty string',
    'artifact.manifestFiles is missing: public-demo-manifest.json',
  ]) {
    assert.ok(surfaceIssues.includes(issue), `${issue}: ${surfaceIssues.join('; ')}`);
  }

  const missing = structuredClone(matrix);
  delete missing.artifact;
  assert.ok(validateMatrix(missing).includes('artifact must be an object'));
});

test('routeSamples must name declared routes with non-empty values', () => {
  const matrix = readMatrix();
  assert.deepEqual(validateMatrix(matrix), []);

  const unknown = structuredClone(matrix);
  unknown.artifact.routeSamples['/not-a-route'] = '/whatever';
  assert.ok(
    validateMatrix(unknown).includes(
      'artifact.routeSamples./not-a-route does not name a declared route',
    ),
  );

  const emptyValue = structuredClone(matrix);
  emptyValue.artifact.routeSamples['/library/:id'] = '';
  assert.ok(
    validateMatrix(emptyValue).includes(
      'artifact.routeSamples./library/:id must be a non-empty string',
    ),
  );

  // Redirect-specific template matching is unchanged.
  const redirect = structuredClone(matrix);
  redirect.artifact.routeSamples['/servers/:id/players'] =
    '/servers/demo-server-vanilla?tab=players';
  assert.ok(
    validateMatrix(redirect).some((issue) =>
      issue.includes('must match the route path template'),
    ),
  );
});

test('mutation configs must name a declared route and be safe to drive', () => {
  const matrix = readMatrix();
  assert.deepEqual(validateMatrix(matrix), []);

  const missing = structuredClone(matrix);
  delete missing.artifact.mutation;
  assert.ok(validateMatrix(missing).includes('artifact.mutation must be an object'));

  for (const field of ['name', 'path', 'click', 'startSelector', 'stopSelector']) {
    const blank = structuredClone(matrix);
    blank.artifact.mutation[field] = '  ';
    assert.ok(
      validateMatrix(blank).includes(`artifact.mutation.${field} must be a non-empty string`),
      field,
    );
  }

  for (const settleMs of [0, -1, 1.5]) {
    const settle = structuredClone(matrix);
    settle.artifact.mutation.settleMs = settleMs;
    assert.ok(
      validateMatrix(settle).includes('artifact.mutation.settleMs must be a positive integer'),
      `settleMs ${settleMs}`,
    );
  }

  const undeclared = structuredClone(matrix);
  undeclared.artifact.mutation.path = '/not-a-route';
  assert.ok(
    validateMatrix(undeclared).some(
      (issue) =>
        issue.includes('artifact.mutation.path') &&
        issue.includes('does not match a declared route template'),
    ),
  );

  // A concrete sample is accepted when it matches a declared route template.
  const sample = structuredClone(matrix);
  sample.artifact.mutation.path = sample.artifact.routeSamples['/servers/:id/players'];
  assert.deepEqual(validateMatrix(sample), []);
});

test('artifact.manifestFile must be a member of artifact.manifestFiles', () => {
  const matrix = readMatrix();
  assert.deepEqual(validateMatrix(matrix), []);

  const unlisted = structuredClone(matrix);
  unlisted.artifact.manifestFile = 'other-manifest.json';
  assert.ok(
    validateMatrix(unlisted).includes('artifact.manifestFile must be one of artifact.manifestFiles'),
  );
});

test('the Studio probe requires loaded pack content, not just the workspace shell', () => {
  const route = readMatrix().routes.find((item) => item.path === '/modpacks/studio/:id');
  assert.ok(route?.probe, 'Studio detail has a content probe');
  assert.match(route.probe, /\[data-testid="showcase-studio-workspace"\]/);
  assert.match(route.probe, /\bh1\b/, 'probe must wait for the seeded pack heading');
});

test('status vocabulary is enforced and non-pending entries need evidence', () => {
  const matrix = readMatrix();
  const method = matrix.methods[0];
  const copy = structuredClone(matrix);
  copy.methods[0] = { ...method, status: 'maybe' };
  assert.ok(validateMatrix(copy).some((issue) => issue.includes('unknown status')));
  const modeled = structuredClone(matrix);
  modeled.methods[0] = { ...method, status: 'modeled', evidence: '' };
  assert.ok(validateMatrix(modeled).some((issue) => issue.includes('without evidence')));
  assert.deepEqual(METHOD_STATUSES, ['pending', 'modeled', 'unavailable']);
});

test('a declaration that does not match a generated method is rejected', () => {
  const matrix = readMatrix();
  const copy = structuredClone(matrix);
  copy.declarations = { 'ServerService.MadeUpMethod': { status: 'unavailable', evidence: 'x' } };
  assert.ok(validateMatrix(copy).some((issue) => issue.includes('does not match a generated method')));
});

test('the players redirect route is inventoried once with its declared contract', () => {
  assert.deepEqual(REDIRECT_ROUTES['/servers/:id/players'], {
    status: 307,
    to: '/servers/:id?tab=players',
  });
  const routes = scanRoutes(ROOT).filter((route) => route.path === '/servers/:id/players');
  assert.equal(routes.length, 1);
  assert.deepEqual(routes[0], {
    path: '/servers/:id/players',
    dynamic: true,
    linkPrefix: '/servers/',
    stage: 'artifact',
    probe: '[data-testid="showcase-server-detail"] #server-detail-tabs-panel-players',
    evidence: 'artifact.deep-link.redirect',
    redirect: { status: 307, to: '/servers/:id?tab=players' },
  });
  assert.deepEqual(validateMatrix(readMatrix()), []);
});

test('load-only page files are routes and a component plus load file is emitted once', () => {
  const root = mkdtempSync(join(tmpdir(), 'demo-gate-routes-'));
  const routesDir = join(root, 'web', 'carbon-panel', 'src', 'routes');
  try {
    mkdirSync(join(routesDir, 'a'), { recursive: true });
    writeFileSync(join(routesDir, 'a', '+page.svelte'), '<!-- component -->');
    writeFileSync(join(routesDir, 'a', '+page.ts'), 'export const load = () => ({});');
    mkdirSync(join(routesDir, 'b'), { recursive: true });
    writeFileSync(join(routesDir, 'b', '+page.ts'), 'export const load = () => ({});');
    mkdirSync(join(routesDir, 'c'), { recursive: true });
    writeFileSync(join(routesDir, 'c', '+page.js'), 'export const load = () => ({});');
    // /d has both leaves with +page.js sorting first, so the load row is set
    // before the component overwrites it. This exercises the overwrite branch
    // that the /a ordering never reaches.
    mkdirSync(join(routesDir, 'd'), { recursive: true });
    writeFileSync(join(routesDir, 'd', '+page.js'), 'export const load = () => ({});');
    writeFileSync(join(routesDir, 'd', '+page.svelte'), '<!-- component -->');
    const routes = scanRoutes(root).filter((route) => !route.redirect);
    // /a and /d have both leaves: the component wins and each appears once.
    assert.deepEqual(
      routes.map((route) => route.path),
      ['/a', '/b', '/c', '/d'],
    );
    for (const route of routes) {
      assert.equal(route.dynamic, false, route.path);
      assert.equal(route.evidence, 'artifact.deep-link', route.path);
      assert.equal('redirect' in route, false, route.path);
    }
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('a redirect route with a missing or blank route sample is rejected', () => {
  const matrix = readMatrix();
  assert.deepEqual(validateMatrix(matrix), []);
  for (const sample of [undefined, null, '', '   ']) {
    const copy = structuredClone(matrix);
    if (sample === undefined) delete copy.artifact.routeSamples['/servers/:id/players'];
    else copy.artifact.routeSamples['/servers/:id/players'] = sample;
    const issues = validateMatrix(copy);
    assert.ok(
      issues.some(
        (issue) =>
          issue.includes('/servers/:id/players') &&
          issue.includes('needs a non-empty artifact.routeSamples.'),
      ),
      `${String(sample)} sample should be rejected: ${issues.join('; ')}`,
    );
  }
});

test('a redirect route sample must visit the redirect route, not its destination', () => {
  const matrix = readMatrix();
  const committed = matrix.artifact.routeSamples['/servers/:id/players'];
  assert.equal(committed, '/servers/demo-server-vanilla/players');
  assert.deepEqual(validateMatrix(matrix), []);
  const copy = structuredClone(matrix);
  copy.artifact.routeSamples['/servers/:id/players'] =
    '/servers/demo-server-vanilla?tab=players';
  assert.ok(
    validateMatrix(copy).some(
      (issue) =>
        issue.includes('/servers/:id/players') &&
        issue.includes('/servers/demo-server-vanilla?tab=players') &&
        issue.includes('route path template'),
    ),
  );
});

test('a redirect route sample must stay on the demo origin', () => {
  const matrix = readMatrix();
  const key = '/servers/:id/players';
  assert.equal(matrix.artifact.routeSamples[key], '/servers/demo-server-vanilla/players');
  assert.deepEqual(validateMatrix(matrix), []);
  for (const sample of [
    'https://evil.example/servers/demo-server-vanilla/players',
    '//evil.example/servers/demo-server-vanilla/players',
    '/\\evil.example/servers/demo-server-vanilla/players',
  ]) {
    const copy = structuredClone(matrix);
    copy.artifact.routeSamples[key] = sample;
    const issues = validateMatrix(copy);
    assert.ok(
      issues.some((issue) => issue.includes(key) && issue.includes(JSON.stringify(sample))),
      `${sample} sample should be rejected: ${issues.join('; ')}`,
    );
  }
});

test('bootstrap config includes the redirect sample so regeneration validates', () => {
  const committed = readMatrix().artifact.routeSamples['/servers/:id/players'];
  assert.equal(defaultArtifactConfig().routeSamples['/servers/:id/players'], committed);
});

test('a redirect declaration must name a supported status and an absolute target', () => {
  const matrix = readMatrix();
  const index = matrix.routes.findIndex((route) => route.path === '/servers/:id/players');
  assert.ok(index >= 0, 'redirect route exists');
  const badStatus = structuredClone(matrix);
  badStatus.routes[index].redirect = { status: 200, to: '/servers/:id?tab=players' };
  assert.ok(
    validateMatrix(badStatus).some((issue) => issue.includes('unsupported redirect status 200')),
  );
  const badTarget = structuredClone(matrix);
  badTarget.routes[index].redirect = { status: 307, to: 'servers/:id?tab=players' };
  assert.ok(
    validateMatrix(badTarget).some((issue) =>
      issue.includes('redirect target must start with /'),
    ),
  );
  const protocolRelative = structuredClone(matrix);
  protocolRelative.routes[index].redirect = { status: 307, to: '//evil.example/servers/:id' };
  assert.ok(
    validateMatrix(protocolRelative).some((issue) =>
      issue.includes('must not be protocol-relative'),
    ),
  );
  const backslash = structuredClone(matrix);
  backslash.routes[index].redirect = { status: 307, to: '/\\evil.example/servers/:id' };
  assert.ok(
    validateMatrix(backslash).some(
      (issue) => issue.includes('/servers/:id/players') && issue.includes('backslash'),
    ),
  );
  const accepted = structuredClone(matrix);
  accepted.routes[index].redirect = { status: 307, to: '/servers/:id?tab=players' };
  assert.deepEqual(validateMatrix(accepted), []);
});

test('the demo login route redirects to the dashboard', () => {
  const matrix = readMatrix();
  const route = matrix.routes.find((entry) => entry.path === '/login');
  assert.deepEqual(route.redirect, { kind: 'client', to: '/' });
  assert.equal(route.probe, '[data-testid="showcase-dashboard-content"]');
  assert.equal(matrix.artifact.routeSamples['/login'], '/login');
  const invalid = structuredClone(matrix);
  invalid.routes.find((entry) => entry.path === '/login').redirect.kind = 'unknown';
  assert.ok(validateMatrix(invalid).some((issue) => issue.includes('unsupported redirect status')));
});

test('the matrix reports current route, service, and method totals', () => {
  const matrix = readMatrix();
  const built = buildMatrix({ root: ROOT, existing: matrix });
  assert.equal(
    `${built.routes.length} routes, ${built.services.length} services, ${built.methods.length} methods`,
    '22 routes, 28 services, 264 methods',
  );
  assert.ok(
    readFileSync(MATRIX_DOC_PATH, 'utf8').includes('- Routes: 22'),
    'matrix.md route count',
  );
});
