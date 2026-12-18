// SPDX-License-Identifier: MPL-2.0
import assert from 'node:assert/strict';
import { existsSync, lstatSync, readdirSync, statSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import {
  DEMO_MANIFEST_FILE,
  DEMO_STAMP_FILE,
  DEMO_VERSION_FILE,
  PUBLICATION_MANIFEST_FILE,
  hashArtifact,
  readArtifactManifest,
  readDemoStamp,
  validateManifest
} from './artifact.mjs';

const demoProfile = 'public-demo';
const mapAsset = 'demo/maps/demo-world.svg';

function assertRegularTree(root) {
  assert.ok(lstatSync(root).isDirectory(), `Build root is not a directory: ${root}`);
  for (const entry of readdirSync(root, { withFileTypes: true })) {
    const path = join(root, entry.name);
    if (entry.isDirectory()) assertRegularTree(path);
    else assert.ok(entry.isFile(), `Build output is not a regular file: ${path}`);
  }
}

export function verifyBuildContract({ demo, ordinary, head }) {
  assert.match(head ?? '', /^[a-f0-9]{40}$/, 'Expected an exact Git commit');
  assert.notEqual(resolve(demo), resolve(ordinary), 'Build outputs must be distinct');
  for (const root of [demo, ordinary]) {
    assertRegularTree(root);
    const index = statSync(join(root, 'index.html'));
    assert.ok(index.isFile() && index.size > 0, `Missing app shell in ${root}`);
  }

  for (const name of [DEMO_MANIFEST_FILE, DEMO_STAMP_FILE, PUBLICATION_MANIFEST_FILE, mapAsset]) {
    assert.ok(!existsSync(join(ordinary, name)), `Ordinary output contains ${name}`);
  }
  assert.ok(!existsSync(join(demo, PUBLICATION_MANIFEST_FILE)), 'Build already carries a publication manifest');
  assert.ok(statSync(join(demo, mapAsset)).isFile(), 'Missing demo map fixture');

  const { manifest, error } = readArtifactManifest(demo);
  assert.equal(error, null);
  assert.equal(manifest?.schema, 'carbon-panel-demo-gate/v1');
  const assetDigest = hashArtifact(demo);
  const issues = validateManifest({ manifest, digest: assetDigest, buildProfiles: [demoProfile], head });
  const { stamp, issues: stampIssues } = readDemoStamp(demo, { manifest, head });
  assert.deepEqual([...issues, ...stampIssues], [], 'Demo build identity or bytes do not match');
  assert.ok(existsSync(join(ordinary, DEMO_VERSION_FILE)), 'Ordinary version stamp is missing');
  return {
    schema: 'carbon-panel-public-demo-build-contract/v1',
    sourceCommit: head,
    buildProfile: demoProfile,
    version: stamp.version,
    assetDigest
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const [demo, ordinary, head] = process.argv.slice(2);
  assert.ok(demo && ordinary && head, 'Usage: build-contract.mjs <demo-build> <build> <head>');
  console.log(JSON.stringify(verifyBuildContract({ demo, ordinary, head }), null, 2));
}
