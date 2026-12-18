// SPDX-License-Identifier: MPL-2.0
// Stamp the public-demo artifact with the identity the browser gate reads.
// The digest deliberately excludes this manifest so the build command can
// write the file after every other asset is final.
import { writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { hashArtifact } from './artifact.mjs';

const [artifact, sourceCommit, buildProfile = 'public-demo'] = process.argv.slice(2);
const COMMIT = /^[0-9a-f]{40}$/;

if (!artifact) {
  console.error('usage: node scripts/demo-gate/write-manifest.mjs <artifact-dir> <40-hex-source> [profile]');
  process.exit(2);
}
if (!COMMIT.test(sourceCommit ?? '')) {
  console.error('source commit must be a full 40-character lowercase git SHA');
  process.exit(2);
}

const manifest = {
  schema: 'carbon-panel-demo-gate/v1',
  sourceCommit,
  buildProfile,
  assetDigest: hashArtifact(artifact),
};
writeFileSync(join(artifact, 'demo-manifest.json'), `${JSON.stringify(manifest, null, 2)}\n`);
console.log(JSON.stringify(manifest));
