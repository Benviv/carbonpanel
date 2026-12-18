// SPDX-License-Identifier: MPL-2.0
// Stamp the public-demo artifact with the identity the browser gate reads.
// The digest deliberately excludes this manifest so the build command can
// write the file after every other asset is final.
import { writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { DEMO_MANIFEST_SCHEMA, hashArtifact, readDemoStamp } from './artifact.mjs';

const [artifact, sourceCommit, buildProfile = 'public-demo', mode] = process.argv.slice(2);
const COMMIT = /^[0-9a-f]{40}$/;

if (!artifact || (mode && mode !== '--stamp')) {
  console.error('usage: node scripts/demo-gate/write-manifest.mjs <artifact-dir> <40-hex-source> [profile] [--stamp]');
  process.exit(2);
}
if (!COMMIT.test(sourceCommit ?? '')) {
  console.error('source commit must be a full 40-character lowercase git SHA');
  process.exit(2);
}

// Only a fresh build may create the stamps. Repackaging must verify them.
if (mode === '--stamp') {
  const version = process.env.APP_VERSION;
  if (process.env.CARBONPANEL_DEMO_SOURCE !== sourceCommit || !version?.trim()) {
    console.error('missing or inconsistent demo build identity');
    process.exit(2);
  }
  const stamp = { profile: buildProfile, sourceRevision: sourceCommit, version, fixtureVersion: 1 };
  writeFileSync(join(artifact, 'demo.json'), JSON.stringify(stamp) + '\n', { flag: 'wx' });
  writeFileSync(join(artifact, 'version.json'), JSON.stringify({ version }) + '\n', { flag: 'wx' });
}

const manifest = {
  schema: DEMO_MANIFEST_SCHEMA,
  sourceCommit,
  buildProfile,
  assetDigest: hashArtifact(artifact),
};
const { issues } = readDemoStamp(artifact, { manifest, head: sourceCommit });
if (issues.length) {
  console.error(issues.join('\n'));
  process.exit(2);
}
writeFileSync(join(artifact, 'demo-manifest.json'), `${JSON.stringify(manifest, null, 2)}\n`);
console.log(JSON.stringify(manifest));
