// SPDX-License-Identifier: MPL-2.0
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { DEMO_MANIFEST_SCHEMA, hashArtifact } from './artifact.mjs';
import { verifyBuildContract } from './build-contract.mjs';

const head = 'a'.repeat(40);
const version = 'fixture-version';
const writeJson = (path, value) => writeFileSync(path, JSON.stringify(value));

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'carbon-demo-build-contract-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const demo = join(root, 'demo-build');
  const ordinary = join(root, 'build');
  mkdirSync(join(demo, 'demo/maps'), { recursive: true });
  mkdirSync(ordinary);
  writeFileSync(join(demo, 'index.html'), '<main>demo fixture</main>');
  writeFileSync(join(ordinary, 'index.html'), '<main>ordinary fixture</main>');
  writeFileSync(join(demo, 'demo/maps/demo-world.svg'), '<svg></svg>');
  writeJson(join(demo, 'demo.json'), { sourceRevision: head, profile: 'public-demo', version });
  for (const output of [demo, ordinary]) writeJson(join(output, 'version.json'), { version });
  writeJson(join(demo, 'demo-manifest.json'), {
    schema: DEMO_MANIFEST_SCHEMA,
    sourceCommit: head,
    buildProfile: 'public-demo',
    assetDigest: hashArtifact(demo)
  });
  return { demo, ordinary, head };
}

test('reports the exact public-demo build revision, version and digest', (t) => {
  const input = fixture(t);
  assert.deepEqual(verifyBuildContract(input), {
    schema: 'carbon-panel-public-demo-build-contract/v2',
    sourceCommit: head,
    buildProfile: 'public-demo',
    version,
    assetDigest: hashArtifact(input.demo)
  });
});

test('hashes length and content digest under the declared binary asset schema', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'carbon-demo-digest-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const bytes = Buffer.from([0, 1, 255, 0, 2]);
  writeFileSync(join(root, 'binary.dat'), bytes);
  const digest = createHash('sha256').update(bytes).digest('hex');
  const record = JSON.stringify(['binary.dat', bytes.length, digest]);
  const expected = createHash('sha256').update(DEMO_MANIFEST_SCHEMA + '\n' + record + '\n').digest('hex');
  assert.equal(hashArtifact(root), expected);
});

test('rejects the old manifest schema as a current build identity', (t) => {
  const input = fixture(t);
  writeJson(join(input.demo, 'demo-manifest.json'), {
    schema: 'carbon-panel-demo-gate/v1',
    sourceCommit: head,
    buildProfile: 'public-demo',
    assetDigest: hashArtifact(input.demo)
  });
  assert.throws(() => verifyBuildContract(input), /manifest schema must be carbon-panel-demo-gate\/v2/);
});

test('rejects a different expected commit and changed demo bytes', (t) => {
  const input = fixture(t);
  assert.throws(() => verifyBuildContract({ ...input, head: 'b'.repeat(40) }), /does not match --head/);
  writeFileSync(join(input.demo, 'index.html'), '<main>changed</main>');
  assert.throws(() => verifyBuildContract(input), /does not match artifact/);
});

test('rejects demo files in ordinary output and publication metadata in raw output', (t) => {
  const input = fixture(t);
  const strayStamp = join(input.ordinary, 'demo.json');
  writeJson(strayStamp, {});
  assert.throws(() => verifyBuildContract(input), /Ordinary output contains demo.json/);
  rmSync(strayStamp);
  writeJson(join(input.demo, 'public-demo-manifest.json'), {});
  assert.throws(() => verifyBuildContract(input), /already carries a publication manifest/);
});

test('rejects mismatched version stamps even after recomputing the digest', (t) => {
  const input = fixture(t);
  writeJson(join(input.demo, 'version.json'), { version: 'different-version' });
  writeJson(join(input.demo, 'demo-manifest.json'), {
    schema: DEMO_MANIFEST_SCHEMA,
    sourceCommit: head,
    buildProfile: 'public-demo',
    assetDigest: hashArtifact(input.demo)
  });
  assert.throws(() => verifyBuildContract(input), /does not match version.json.version/);
});
