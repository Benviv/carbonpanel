// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  assertManifestHead,
  assertNoErrorPage,
  assertTargetCompatible,
  demoJourneyName,
  expectedArtifactChecks,
  expectedSelfTestChecks,
  parseArgs,
  redirectTarget,
  renderReport,
  writeReports,
} from './run.mjs';
import { evaluateEligibility } from './eligibility.mjs';
import { readMatrix } from './inventory.mjs';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));
const RUN = resolve(ROOT, 'scripts', 'demo-gate', 'run.mjs');

function fakePage({ headings = [], alerts = [] } = {}) {
  const groups = new Map([
    ['h1', headings],
    ['[role="alert"]', alerts],
  ]);
  return {
    locator(selector) {
      const values = groups.get(selector) ?? [];
      return {
        count: async () => values.length,
        first: () => ({
          count: async () => (values.length > 0 ? 1 : 0),
          innerText: async () => values[0] ?? '',
        }),
        nth: (index) => ({
          innerText: async () => values[index] ?? '',
        }),
      };
    },
  };
}

test('assertNoErrorPage accepts a loaded view with a benign alert', async () => {
  await assertNoErrorPage(
    fakePage({
      headings: ['Studio Sample Pack'],
      alerts: ['Scheduled changes are paused while the server restarts.'],
    }),
  );
});

test('assertNoErrorPage still rejects the SvelteKit error headings', async () => {
  await assert.rejects(
    assertNoErrorPage(fakePage({ headings: ['Page not found'] })),
    /route rendered the error page/,
  );
});

test('assertNoErrorPage rejects an app-level CarbonErrorState over a 200 shell', async () => {
  await assert.rejects(
    assertNoErrorPage(
      fakePage({
        headings: [],
        alerts: ['Failed to load modpack project\nThis modpack is not available in the public demo.'],
      }),
    ),
    /route rendered an app error state/,
  );
});

test('assertNoErrorPage rejects the Studio refusal message on its own', async () => {
  await assert.rejects(
    assertNoErrorPage(
      fakePage({ alerts: ['This modpack is not available in the public demo.'] }),
    ),
    /route rendered an app error state/,
  );
});

const HEAD = 'a'.repeat(40);

test('assertManifestHead binds the manifest source to the supplied head', () => {
  assert.equal(assertManifestHead({ sourceCommit: HEAD }, HEAD), `manifest names head ${HEAD}`);
});

test('assertManifestHead rejects a missing, malformed or mismatched head', () => {
  assert.throws(
    () => assertManifestHead({ sourceCommit: HEAD }, null),
    /artifact eligibility needs --head/,
  );
  assert.throws(
    () => assertManifestHead({ sourceCommit: HEAD }, 'not-a-sha'),
    /40-character lowercase commit SHA/,
  );
  assert.throws(
    () => assertManifestHead({ sourceCommit: HEAD }, 'b'.repeat(40)),
    /does not match head/,
  );
});

test('parseArgs rejects an unknown option instead of silently ignoring it', () => {
  assert.deepEqual(parseArgs(['--artifact', 'tmp/demo-build', '--head', HEAD]), {
    artifact: 'tmp/demo-build',
    head: HEAD,
  });
  assert.throws(() => parseArgs(['--headles', HEAD]), /unknown option --headles/);
});

test('artifact runs target artifact by default and allow the public promotion target', () => {
  assert.equal(assertTargetCompatible({ artifactDir: 'tmp/demo-build' }), 'artifact');
  assert.equal(assertTargetCompatible({ target: 'artifact', artifactDir: 'tmp/demo-build' }), 'artifact');
  assert.equal(assertTargetCompatible({ target: 'public', artifactDir: 'tmp/demo-build' }), 'public');
  assert.equal(assertTargetCompatible({ target: 'baseline' }), 'baseline');
  assert.equal(assertTargetCompatible({ target: 'public' }), 'public');
  assert.equal(assertTargetCompatible(), 'baseline');
  const expected = (target) =>
    `--artifact is incompatible with --target ${target}; an artifact run always evaluates stage artifact`;
  assert.throws(
    () => assertTargetCompatible({ target: 'baseline', artifactDir: 'tmp/demo-build' }),
    { message: expected('baseline') },
  );
  assert.throws(
    () => assertTargetCompatible({ target: 'nightly', artifactDir: 'tmp/demo-build' }),
    { message: expected('nightly') },
  );
  assert.throws(
    () => assertTargetCompatible({ artifactDir: '' }),
    { message: '--artifact requires a non-empty directory path' },
  );
});

test('demoJourneyName keeps a unique, inventory-safe suffix', () => {
  assert.equal(
    demoJourneyName('2026-12-08T20:00:00.000Z'),
    'Gate Created 2026-12-08T20-00-00.000Z',
  );
  assert.equal(demoJourneyName('run 42/alpha'), 'Gate Created run-42-alpha');
  assert.equal(demoJourneyName(''), 'Gate Created local');
  assert.equal(demoJourneyName(undefined), 'Gate Created local');
  const long = demoJourneyName(`prefix-${'x'.repeat(40)}`);
  assert.ok(long.startsWith('Gate Created '), long);
  assert.ok(long.length <= 'Gate Created '.length + 24, long);
  assert.match(long, /^Gate Created [a-zA-Z0-9._-]+$/);
});

function syntheticCheck(id, status) {
  return { id, stage: 'baseline', status, detail: `${status} detail` };
}

function renderSynthetic(checks, outDir, target = 'baseline') {
  const result = {
    outDir,
    checks,
    artifacts: null,
    observations: [],
    shots: [join(outDir, 'first-visit.png')],
    limits: ['synthetic limit'],
    driver: null,
  };
  const eligibility = evaluateEligibility({ target, checks });
  const text = renderReport(result, { target, head: null, eligibility });
  return { text, eligibility };
}

test('report renders all-pass, skip, fail and skip+fail as distinct outcomes', () => {
  const outDir = resolve('tmp', 'demo-gate-output', 'synthetic-report');
  const cases = [
    {
      name: 'all-pass',
      checks: [syntheticCheck('baseline.one', 'passed'), syntheticCheck('baseline.two', 'passed')],
      eligible: true,
      counts: '2 passed of 2 considered',
      labels: ['| pass |', '| pass |'],
    },
    {
      name: 'one-skip',
      checks: [syntheticCheck('baseline.one', 'passed'), syntheticCheck('baseline.two', 'skipped')],
      eligible: false,
      counts: '1 passed, 0 failed, 1 skipped of 2 considered',
      labels: ['| pass |', '| skipped |'],
    },
    {
      name: 'one-fail',
      checks: [syntheticCheck('baseline.one', 'passed'), syntheticCheck('baseline.two', 'failed')],
      eligible: false,
      counts: '1 passed, 1 failed, 0 skipped of 2 considered',
      labels: ['| pass |', '| fail |'],
    },
    {
      name: 'skip+fail',
      checks: [
        syntheticCheck('baseline.one', 'passed'),
        syntheticCheck('baseline.two', 'skipped'),
        syntheticCheck('baseline.three', 'failed'),
      ],
      eligible: false,
      counts: '1 passed, 1 failed, 1 skipped of 3 considered',
      labels: ['| pass |', '| skipped |', '| fail |'],
    },
  ];

  for (const item of cases) {
    const { text, eligibility } = renderSynthetic(item.checks, outDir);
    assert.equal(eligibility.eligible, item.eligible, item.name);
    assert.ok(text.includes(`**${item.eligible ? 'ELIGIBLE' : 'INELIGIBLE'} for stage baseline**`), item.name);
    assert.ok(text.includes(`Checks: ${item.counts}`), `${item.name}: ${text}`);
    for (const label of item.labels) assert.ok(text.includes(label), `${item.name}: missing ${label}\n${text}`);
    assert.equal((text.match(/\*\*INELIGIBLE for stage/g) ?? []).length, item.eligible ? 0 : 1, item.name);
    assert.ok(!text.includes('**skipped'), item.name);
    assert.ok(!text.includes('**fail**'), item.name);
  }
});

test('report notes out-of-target rows only when one is not passed', () => {
  const outDir = resolve('tmp', 'demo-gate-output', 'synthetic-note');
  const baseline = { id: 'baseline.one', stage: 'baseline', status: 'passed' };
  const artifact = { id: 'artifact.one', stage: 'artifact', status: 'passed' };
  const publicFail = { id: 'public.one', stage: 'public', status: 'failed' };
  const publicPass = { id: 'public.two', stage: 'public', status: 'passed' };
  const note = "Rows beyond artifact are recorded for context and do not affect this target's verdict.";

  const failedPublic = renderSynthetic([baseline, artifact, publicFail, publicPass], outDir, 'artifact');
  assert.ok(failedPublic.text.includes(note), failedPublic.text);
  assert.equal(failedPublic.text.split(note).length - 1, 1, 'note must appear once');

  const passedPublic = renderSynthetic([baseline, artifact, publicPass], outDir, 'artifact');
  assert.ok(!passedPublic.text.includes(note), passedPublic.text);

  const publicTarget = renderSynthetic([baseline, artifact, publicFail], outDir, 'public');
  assert.ok(!publicTarget.text.includes(note), publicTarget.text);

  const baselineTarget = renderSynthetic([baseline, { ...artifact, status: 'failed' }], outDir, 'baseline');
  assert.ok(
    baselineTarget.text.includes(
      "Rows beyond baseline are recorded for context and do not affect this target's verdict.",
    ),
    baselineTarget.text,
  );
});

test('rejected CLI invocations exit 2 without creating the output directory', () => {
  const root = mkdtempSync(join(tmpdir(), 'demo-gate-cli-'));
  const artifact = join(root, 'empty-artifact');
  mkdirSync(artifact);
  const cases = [
    {
      name: 'artifact+baseline',
      args: ['--artifact', artifact, '--target', 'baseline'],
      message: /--artifact is incompatible with --target baseline/,
      createsNothing: true,
    },
    {
      name: 'empty-artifact',
      args: ['--artifact', ''],
      message: /--artifact requires a non-empty directory path/,
      createsNothing: true,
    },
    {
      name: 'default-target-hermetic',
      args: ['--artifact', artifact],
      message: /no index\.html/,
      createsNothing: false,
    },
  ];
  try {
    for (const item of cases) {
      const out = join(root, `out-${item.name}`);
      const result = spawnSync(process.execPath, [RUN, ...item.args, '--out', out], {
        cwd: ROOT,
        encoding: 'utf8',
      });
      assert.equal(result.status, 2, `${item.name}: ${result.stdout}\n${result.stderr}`);
      assert.match(result.stderr, item.message, item.name);
      if (item.createsNothing) {
        assert.equal(existsSync(out), false, `${item.name} created ${out}`);
      }
    }
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('report shows evidence paths relative to the output directory, never absolute', () => {
  const outDir = resolve('tmp', 'demo-gate-output', 'synthetic-paths');
  const { text } = renderSynthetic([syntheticCheck('baseline.one', 'passed')], outDir);
  assert.ok(text.includes("- `first-visit.png`"), text);
  assert.ok(text.includes("All paths are relative to this report's output directory."), text);
  assert.ok(!text.includes(outDir), text);
  assert.doesNotMatch(text, /[A-Za-z]:[\\/]/);
});

test('screenshots outside the output directory are copied to portable evidence paths', () => {
  const root = mkdtempSync(join(tmpdir(), 'demo-gate-evidence-'));
  const outDir = join(root, 'out');
  const sourceDir = join(root, 'elsewhere');
  const shot = join(sourceDir, 'outside-shot.png');
  mkdirSync(sourceDir, { recursive: true });
  writeFileSync(shot, 'synthetic-image-bytes');
  try {
    const checks = [syntheticCheck('baseline.one', 'passed')];
    const result = {
      outDir,
      checks,
      artifacts: null,
      observations: [],
      shots: [shot],
      limits: ['synthetic limit'],
      driver: null,
    };
    writeReports(result, { target: 'baseline', head: null });

    const markdown = readFileSync(join(outDir, 'report.md'), 'utf8');
    const gate = JSON.parse(readFileSync(join(outDir, 'gate.json'), 'utf8'));
    assert.deepEqual(gate.screenshots, ['evidence/outside-shot.png']);
    assert.ok(markdown.includes('- `evidence/outside-shot.png`'), markdown);
    const copied = join(outDir, 'evidence', 'outside-shot.png');
    assert.equal(existsSync(copied), true);
    assert.equal(readFileSync(copied, 'utf8'), 'synthetic-image-bytes');

    for (const text of [markdown, JSON.stringify(gate)]) {
      assert.doesNotMatch(text, /[A-Za-z]:[\\/]/, text);
      assert.doesNotMatch(text, /(^|[\\/])\.\.([\\/]|$)/m, text);
      assert.ok(!text.includes('file://'), text);
      assert.ok(!text.includes(root), text);
    }
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test('report renders an unrecognised check status as unknown', () => {
  const outDir = resolve('tmp', 'demo-gate-output', 'synthetic-unknown-status');
  const checks = [
    { id: 'baseline.no-status', stage: 'baseline', status: undefined, detail: 'missing status' },
    { id: 'baseline.mystery', stage: 'baseline', status: 'mystery', detail: 'odd status' },
  ];
  const result = {
    outDir,
    checks,
    artifacts: null,
    observations: [],
    shots: [],
    limits: ['synthetic limit'],
    driver: null,
  };
  const eligibility = {
    eligible: false,
    target: 'baseline',
    blockers: [],
    counts: { passed: 0, failed: 0, skipped: 0 },
  };
  const text = renderReport(result, { target: 'baseline', head: null, eligibility });
  assert.ok(text.includes('| baseline.no-status | baseline | unknown | missing status |'), text);
  assert.ok(text.includes('| baseline.mystery | baseline | unknown | odd status |'), text);
  assert.ok(!text.includes('| undefined |'), text);
  assert.ok(!text.includes('| null |'), text);
});

test('expected check sets come from the matrix and are exposed in gate.json and the report', () => {
  const self = expectedSelfTestChecks();
  assert.equal(self.length, 11);
  assert.equal(new Set(self).size, self.length);
  const artifact = expectedArtifactChecks();
  assert.equal(artifact.length, 63);
  assert.equal(new Set(artifact).size, 63);
  const publicSet = expectedArtifactChecks({ target: 'public' });
  assert.equal(publicSet.length, 65);
  assert.deepEqual(publicSet.slice(-2), [
    'public.manifest-head',
    'public.method-declarations',
  ]);
  assert.ok(!artifact.includes('public.manifest-head'));

  const outDir = resolve('tmp', 'demo-gate-output', 'synthetic-expected');
  const digest = 'a'.repeat(64);
  const checks = [
    { id: 'baseline.one', stage: 'baseline', status: 'passed' },
    { id: 'artifact.one', stage: 'artifact', status: 'passed', artifactDigest: digest },
  ];
  const result = {
    outDir,
    checks,
    artifacts: {
      root: join(outDir, 'artifact'),
      digest,
      manifest: {
        sourceCommit: 'b'.repeat(40),
        buildProfile: 'public-demo',
        assetDigest: digest,
      },
      manifestPath: join(outDir, 'artifact', 'demo-manifest.json'),
    },
    observations: [],
    shots: [],
    limits: ['synthetic limit'],
    driver: null,
  };
  writeReports(result, {
    target: 'artifact',
    head: null,
    expectedChecks: ['baseline.one', 'artifact.one'],
  });
  const gate = JSON.parse(readFileSync(join(outDir, 'gate.json'), 'utf8'));
  const canonical = expectedArtifactChecks();
  // A caller-supplied subset cannot narrow an artifact run: the report carries
  // the canonical ids derived from the matrix.
  assert.deepEqual(gate.expectedChecks, canonical);
  assert.deepEqual(gate.eligibility.expectedChecks, canonical);
  const markdown = readFileSync(join(outDir, 'report.md'), 'utf8');
  assert.ok(markdown.includes('## Expected checks'), markdown);
  assert.ok(markdown.includes('- `artifact.manifest`'), markdown);
});

test('artifact reports reject a caller-supplied subset and name the missing expected ids', () => {
  const root = resolve('tmp', 'demo-gate-output', 'synthetic-subset');
  const canonical = expectedArtifactChecks();
  const digest = 'c'.repeat(64);
  const artifact = {
    root: join(root, 'artifact'),
    digest,
    manifest: {
      schema: 'carbon-panel-demo-gate/v2',
      sourceCommit: 'd'.repeat(40),
      buildProfile: 'public-demo',
      assetDigest: digest,
    },
    manifestPath: join(root, 'artifact', 'demo-manifest.json'),
  };
  const checkFor = (id) => ({
    id,
    stage: id.startsWith('baseline.')
      ? 'baseline'
      : id.startsWith('public.')
        ? 'public'
        : 'artifact',
    status: 'passed',
    ...(id.startsWith('baseline.') ? {} : { artifactDigest: digest }),
  });
  const partialIds = ['baseline.matrix-drift', 'artifact.manifest'];
  const partial = {
    outDir: join(root, 'partial'),
    checks: partialIds.map(checkFor),
    artifacts: artifact,
    observations: [],
    shots: [],
    limits: ['synthetic limit'],
    driver: null,
  };
  const eligibility = writeReports(partial, {
    target: 'artifact',
    head: null,
    expectedChecks: partialIds,
  });
  assert.equal(eligibility.eligible, false);
  assert.deepEqual(eligibility.expectedChecks, canonical);
  const missing = canonical.filter((id) => !partialIds.includes(id));
  assert.ok(
    eligibility.blockers.includes(`missing expected check ${missing[0]}`),
    `${missing[0]}: ${eligibility.blockers.join('; ')}`,
  );
  const gate = JSON.parse(readFileSync(join(partial.outDir, 'gate.json'), 'utf8'));
  assert.deepEqual(gate.expectedChecks, canonical);
  assert.deepEqual(gate.eligibility.expectedChecks, canonical);
  const markdown = readFileSync(join(partial.outDir, 'report.md'), 'utf8');
  assert.ok(markdown.includes(`- \`${missing[0]}\``), markdown);

  const full = {
    ...partial,
    outDir: join(root, 'full'),
    checks: canonical.map(checkFor),
  };
  const fullEligibility = writeReports(full, {
    target: 'artifact',
    head: null,
    expectedChecks: partialIds,
  });
  assert.equal(fullEligibility.eligible, true, fullEligibility.blockers.join('; '));
  assert.deepEqual(fullEligibility.expectedChecks, canonical);
});

test('a malformed matrix is validated before reports render and blocks instead of throwing', () => {
  const root = resolve('tmp', 'demo-gate-output', 'synthetic-malformed-matrix');
  const matrix = readMatrix();
  const digest = 'e'.repeat(64);
  const artifact = {
    root: join(root, 'artifact'),
    digest,
    manifest: {
      schema: 'carbon-panel-demo-gate/v2',
      sourceCommit: 'f'.repeat(40),
      buildProfile: 'public-demo',
      assetDigest: digest,
    },
    manifestPath: join(root, 'artifact', 'demo-manifest.json'),
  };
  const cases = [
    {
      name: 'null-viewport',
      matrix: { ...matrix, artifact: { ...matrix.artifact, viewports: [null] } },
      issue: 'matrix: artifact.viewports[0] must be an object',
      reportText: 'artifact.viewports[0] must be an object',
    },
    {
      name: 'null-route',
      matrix: { ...matrix, routes: [null] },
      issue: 'matrix: matrix could not be validated',
      reportText: 'matrix could not be validated',
    },
  ];
  for (const item of cases) {
    const result = {
      outDir: join(root, item.name),
      checks: [{ id: 'baseline.matrix-drift', stage: 'baseline', status: 'passed' }],
      artifacts: artifact,
      observations: [],
      shots: [],
      limits: ['synthetic limit'],
      driver: null,
    };
    const eligibility = writeReports(result, {
      target: 'artifact',
      head: null,
      matrix: item.matrix,
    });
    assert.equal(eligibility.eligible, false, item.name);
    assert.ok(
      eligibility.blockers.some((blocker) => blocker.startsWith(item.issue)),
      `${item.name}: ${eligibility.blockers.join('; ')}`,
    );
    const markdown = readFileSync(join(result.outDir, 'report.md'), 'utf8');
    assert.ok(markdown.includes(`**INELIGIBLE for stage artifact**`), `${item.name}: ${markdown}`);
    assert.ok(markdown.includes(item.reportText), `${item.name}: ${markdown}`);
  }
});

test('redirectTarget substitutes and encodes the visited id', () => {
  const route = {
    path: '/servers/:id/players',
    redirect: { status: 307, to: '/servers/:id?tab=players' },
  };
  assert.equal(
    redirectTarget(route, '/servers/demo-server-vanilla/players'),
    '/servers/demo-server-vanilla?tab=players',
  );
  assert.equal(
    redirectTarget(route, '/servers/team%20alpha/players'),
    '/servers/team%20alpha?tab=players',
  );
  assert.equal(
    redirectTarget(route, 'http://127.0.0.1:4321/servers/team%20alpha/players'),
    '/servers/team%20alpha?tab=players',
  );
  // The id index follows the route template, not a fixed position.
  assert.equal(
    redirectTarget(
      { path: '/:id/players', redirect: { status: 307, to: '/:id?tab=players' } },
      '/team%20one/players',
    ),
    '/team%20one?tab=players',
  );
});

