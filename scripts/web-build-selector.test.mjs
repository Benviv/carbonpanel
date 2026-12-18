// SPDX-License-Identifier: MPL-2.0
// Regression for the retired public-demo selector. Only the build profile may
// select demo aliases or demo output; an inherited legacy value must never
// compile demo modules into the ordinary build tree.

import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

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
