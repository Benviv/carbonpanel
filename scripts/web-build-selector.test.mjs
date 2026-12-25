// SPDX-License-Identifier: MPL-2.0
// Regression for the retired public-demo selector. Only the build profile may
// select demo aliases or demo output; an inherited legacy value must never
// compile demo modules into the ordinary build tree.

import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { hashArtifact, readDemoStamp, validateManifest } from './demo-gate/artifact.mjs';

const ROOT = fileURLToPath(new URL('../', import.meta.url));
const CONFIGS = [
  'web/carbon-panel/sveltekit.config.js',
  'web/carbon-panel/vite.config.ts',
];

function read(path) {
  return readFileSync(join(ROOT, path), 'utf8');
}

const bashProbe = spawnSync('bash', ['-c', 'exit 0'], {
  cwd: ROOT,
  encoding: 'utf8',
  timeout: 5000,
});
const BASH_AVAILABLE = !bashProbe.error && bashProbe.status === 0;

function runBash(script, environment) {
  return spawnSync('bash', [script], {
    cwd: ROOT,
    encoding: 'utf8',
    timeout: 30000,
    env: { ...process.env, ...environment },
  });
}

function skipWithoutBash(t) {
  if (BASH_AVAILABLE) return false;
  t.skip('a usable bash is not available in this environment');
  return true;
}

test('the retired public-demo selector is not read by web config', () => {
  for (const path of CONFIGS) {
    assert.doesNotMatch(
      read(path),
      /CARBONPANEL_PUBLIC_DEMO/,
      `${path} must not read the retired public-demo selector`,
    );
  }
});

test('web config selects demo aliases and output only from the demo profile', () => {
  const sveltekit = read('web/carbon-panel/sveltekit.config.js');
  assert.match(
    sveltekit,
    /const demoProfile = process\.env\.CARBONPANEL_BUILD_PROFILE === 'demo'/,
  );
  assert.match(sveltekit, /demoProfile \? publicDemoAliases : \{\}/);
  assert.match(sveltekit, /demoOutput\s*\?\s*\{[^}]*pages: 'demo-build'/s);

  const vite = read('web/carbon-panel/vite.config.ts');
  assert.match(
    vite,
    /const publicDemo = process\.env\.CARBONPANEL_BUILD_PROFILE === 'demo'/,
  );
});

test('the ordinary build unsets the legacy selector and checks for demo markers', () => {
  const source = read('scripts/web-build.sh');
  assert.match(source, /^\s*unset CARBONPANEL_PUBLIC_DEMO\s*$/m);
  assert.match(source, /error: ordinary build contains demo markers/);
  assert.match(source, /-e '__CARBON_PUBLIC_DEMO__' -e 'data-demo-badge'/);
});

test('the ordinary build refuses an inherited demo profile before invoking Vite', (t) => {
  if (skipWithoutBash(t)) return;
  const result = runBash('scripts/web-build.sh', {
    CARBONPANEL_BUILD_PROFILE: 'demo',
    CARBONPANEL_PUBLIC_DEMO: '1',
  });
  assert.equal(result.status, 2, result.stderr);
  assert.match(result.stderr, /not allowed for the ordinary build/);
});

test('the demo build requires the demo profile and ignores the legacy selector', (t) => {
  const source = read('scripts/web-demo-build.sh');
  assert.match(source, /CARBONPANEL_BUILD_PROFILE:-demo/);
  assert.match(source, /^\s*unset CARBONPANEL_PUBLIC_DEMO\s*$/m);

  if (skipWithoutBash(t)) return;
  const result = runBash('scripts/web-demo-build.sh', {
    CARBONPANEL_BUILD_PROFILE: 'release',
    CARBONPANEL_PUBLIC_DEMO: '1',
  });
  assert.equal(result.status, 2, result.stderr);
  assert.match(result.stderr, /requires CARBONPANEL_BUILD_PROFILE=demo/);
});

// Run the real wrappers with fixture Git metadata, a tiny Vite substitute and
// a controllable scanner error. Neither wrapper touches the working checkout.
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'panel-web-selector-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  function put(path, value) {
    mkdirSync(dirname(join(root, path)), { recursive: true });
    writeFileSync(join(root, path), value);
  }
  for (const file of ['web-build.sh', 'web-demo-build.sh', 'demo-gate/write-manifest.mjs', 'demo-gate/artifact.mjs']) {
    put('scripts/' + file, read('scripts/' + file));
  }
  put('web/carbon-panel/src/lib/public-demo/content/assets/demo-world-map.svg', '<svg/>');
  put('web/carbon-panel/node_modules/vite/bin/vite.js', `
    const fs = require('node:fs');
    const demo = process.env.CARBONPANEL_BUILD_PROFILE === 'demo';
    const out = demo ? 'demo-build/' : 'build/';
    fs.mkdirSync(out, {recursive:true});
    fs.writeFileSync(out + 'index.html', process.env.APP_VERSION || 'ordinary');
    fs.writeFileSync(out + 'app.js', process.env.FIXTURE_MARKER || '');
    if (demo) fs.writeFileSync(out + 'ts.worker-fixture.js', 'node:test');
  `);
  const head = 'a'.repeat(40);
  const run = (script, extra = {}) => {
    const env = { ...process.env, APP_VERSION: '', CARBONPANEL_BUILD_PROFILE: '', FAIL_SCAN: '' };
    delete env.CARBONPANEL_DEMO_SOURCE;
    const helpers = `
      git() { case "$1" in rev-parse) echo ${head} ;; describe) echo v1-fixture ;; esac; }
      systemd-run() { return 1; }
      grep() { if [[ -n "$FAIL_SCAN" ]]; then return 2; fi; command grep "$@"; }
      source "$0"
    `;
    return spawnSync('bash', ['-c', helpers, 'scripts/' + script], {
      cwd: root, encoding: 'utf8', timeout: 30000, env: { ...env, ...extra },
    });
  };
  return { run, head, root: join(root, 'web/carbon-panel/demo-build') };
}

test('demo build binds its stamp, manifest and compiled version to one checkout', (t) => {
  if (skipWithoutBash(t)) return;
  const { run, head, root } = fixture(t);
  for (const source of ['', 'unknown', 'b'.repeat(40)]) {
    const result = run('web-demo-build.sh', { CARBONPANEL_DEMO_SOURCE: source });
    assert.equal(result.status, 2, result.stderr);
    assert.match(result.stderr, /must match Git HEAD/);
  }
  const result = run('web-demo-build.sh');
  assert.equal(result.status, 0, result.stderr);
  const manifest = JSON.parse(readFileSync(join(root, 'demo-manifest.json'), 'utf8'));
  assert.equal(manifest.assetDigest, hashArtifact(root));
  assert.equal(manifest.sourceCommit, head);
  const { stamp, issues } = readDemoStamp(root, { manifest, head });
  assert.deepEqual(issues, []);
  assert.equal(stamp.version, 'v1-fixture');
  assert.equal(stamp.version, readFileSync(join(root, 'index.html'), 'utf8'));
  const stale = { ...manifest, sourceCommit: 'b'.repeat(40) };
  const expected = { head, digest: manifest.assetDigest, buildProfiles: ['public-demo'] };
  assert.deepEqual(validateManifest({ manifest, ...expected }), []);
  assert.match(validateManifest({ manifest: stale, ...expected }).join(' '), /sourceCommit/);
  assert.match(readDemoStamp(root, { manifest: stale, head }).issues.join(' '), /sourceCommit/);
  const repack = spawnSync(process.execPath,
    [join(ROOT, 'scripts/demo-gate/write-manifest.mjs'), root, stale.sourceCommit], { encoding: 'utf8' });
  assert.equal(repack.status, 2, repack.stderr);
  assert.match(repack.stderr, /sourceCommit/);
  assert.deepEqual(JSON.parse(readFileSync(join(root, 'demo-manifest.json'), 'utf8')), manifest);
});

test('both builds reject scan failures and forbidden markers', (t) => {
  if (skipWithoutBash(t)) return;
  const { run } = fixture(t);
  const clean = run('web-build.sh', { CARBONPANEL_PUBLIC_DEMO: '1' });
  assert.equal(clean.status, 0, clean.stderr);
  for (const [script, marker] of [['web-build.sh', 'data-demo-badge'], ['web-demo-build.sh', 'node:test']]) {
    const failure = run(script, { FAIL_SCAN: '1' });
    assert.equal(failure.status, 2, failure.stderr);
    assert.match(failure.stderr, /scan failed/);
    const match = run(script, { FIXTURE_MARKER: marker });
    assert.equal(match.status, 1, match.stderr);
    assert.match(match.stderr, /app\.js/);
  }
});
