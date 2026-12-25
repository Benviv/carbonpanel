// SPDX-License-Identifier: MPL-2.0
// End-to-end baseline: the gate must pass on a clean static fixture and must
// reject each seeded violation. This is the evidence that the gate itself is
// fail-closed, not a claim about a demo build.

import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));
const RUN = resolve(ROOT, 'scripts', 'demo-gate', 'run.mjs');

function runGate(args) {
  return new Promise((resolveRun, reject) => {
    const child = spawn(process.execPath, [RUN, ...args], {
      cwd: ROOT,
      env: process.env,
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (chunk) => {
      stdout += chunk;
    });
    child.stderr.on('data', (chunk) => {
      stderr += chunk;
    });
    child.on('error', reject);
    child.on('close', (code) => resolveRun({ code, stdout, stderr }));
  });
}

test('self-test passes only because every seeded violation is rejected', { timeout: 240000 }, async () => {
  const out = mkdtempSync(join(tmpdir(), 'demo-gate-selftest-'));
  try {
    const result = await runGate(['--self-test', '--out', out]);
    assert.equal(result.code, 0, `${result.stdout}\n${result.stderr}`);
    const gate = JSON.parse(readFileSync(join(out, 'gate.json'), 'utf8'));
    assert.equal(gate.scope, 'public-demo-browser-gate');
    assert.equal(gate.eligibility.eligible, true);
    assert.equal(gate.eligibility.target, 'baseline');
    const checks = new Map(gate.checks.map((check) => [check.id, check]));
    for (const id of [
      'baseline.matrix-drift',
      'baseline.host.reserved-paths',
      'baseline.host.headers',
      'baseline.fixture.clean',
      'baseline.fixture.external-fetch',
      'baseline.fixture.late-external',
      'baseline.fixture.api-fetch',
      'baseline.fixture.websocket',
      'baseline.fixture.credentials',
      'baseline.two-context-isolation',
      'baseline.no-credentials',
    ]) {
      assert.equal(checks.get(id)?.status, 'passed', id);
    }
    assert.ok(gate.limits.some((limit) => /fixture/i.test(limit)));
    assert.ok(readFileSync(join(out, 'report.md'), 'utf8').includes('ELIGIBLE for stage baseline'));
  } finally {
    rmSync(out, { recursive: true, force: true });
  }
});

test('an artifact without a valid manifest is refused before a browser journey', { timeout: 60000 }, async () => {
  const out = mkdtempSync(join(tmpdir(), 'demo-gate-artifact-'));
  const artifact = mkdtempSync(join(tmpdir(), 'demo-gate-build-'));
  try {
    writeFileSync(join(artifact, 'index.html'), '<!doctype html><html><body>not a demo</body></html>');
    const result = await runGate(['--artifact', artifact, '--out', out]);
    assert.equal(result.code, 1, `${result.stdout}\n${result.stderr}`);
    const gate = JSON.parse(readFileSync(join(out, 'gate.json'), 'utf8'));
    assert.equal(gate.eligibility.eligible, false);
    const ids = gate.checks.map((check) => check.id);
    assert.ok(ids.includes('artifact.manifest'));
    assert.ok(ids.includes('artifact.exercise'));
    assert.match(gate.eligibility.blockers.join(' '), /manifest/);
    const report = readFileSync(join(out, 'report.md'), 'utf8');
    assert.ok(report.includes('**INELIGIBLE for stage artifact**'), report);
    assert.ok(report.includes('| artifact.exercise | artifact | skipped |'), report);
    assert.ok(!/\| artifact\.exercise \| artifact \| fail \|/.test(report), report);
    assert.ok(report.includes('Checks: 1 passed, 3 failed, 1 skipped'), report);
    assert.ok(report.includes('- none (browser exercise skipped)'), report);
  } finally {
    rmSync(out, { recursive: true, force: true });
    rmSync(artifact, { recursive: true, force: true });
  }
});

test('an artifact directory without an index.html is a setup error, not a pass', { timeout: 30000 }, async () => {
  const out = mkdtempSync(join(tmpdir(), 'demo-gate-noindex-'));
  const artifact = mkdtempSync(join(tmpdir(), 'demo-gate-empty-'));
  try {
    const result = await runGate(['--artifact', artifact, '--out', out]);
    assert.equal(result.code, 2, `${result.stdout}\n${result.stderr}`);
    assert.match(result.stderr, /no index\.html/);
  } finally {
    rmSync(out, { recursive: true, force: true });
    rmSync(artifact, { recursive: true, force: true });
  }
});
