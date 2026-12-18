// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Artifact identity for the demo gate: a deterministic digest over the
// compiled static output and a manifest the promotion step can compare.
// The digest deliberately excludes only the named metadata manifests, so each
// manifest can carry the digest it describes. Any other added, removed or
// changed file still changes the digest.

import { createHash } from 'node:crypto';
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative, sep } from 'node:path';

export const DEMO_MANIFEST_FILE = 'demo-manifest.json';
export const DEMO_MANIFEST_SCHEMA = 'carbon-panel-demo-gate/v2';
export const PUBLICATION_MANIFEST_FILE = 'public-demo-manifest.json';
export const DEMO_STAMP_FILE = 'demo.json';
export const DEMO_VERSION_FILE = 'version.json';

// The build stamps demo-manifest.json; packaging adds public-demo-manifest.json
// beside the same compiled bytes. Both carry identity, neither is content.
export const ARTIFACT_METADATA_FILES = Object.freeze([
  DEMO_MANIFEST_FILE,
  PUBLICATION_MANIFEST_FILE,
]);

/**
 * Validate a matrix-supplied metadata exclusion list against the one explicit
 * contract above. The list is never inferred from the artifact directory, so a
 * matrix edit that drops, adds, reorders or duplicates an entry fails closed
 * instead of silently changing what the digest covers.
 */
export function validateManifestFiles(manifestFiles) {
  const expected = ARTIFACT_METADATA_FILES;
  if (!Array.isArray(manifestFiles)) {
    return [`artifact.manifestFiles must be exactly ${JSON.stringify(expected)}`];
  }
  const issues = [];
  const seen = new Set();
  const duplicates = new Set();
  for (const entry of manifestFiles) {
    if (typeof entry !== 'string') {
      issues.push(`artifact.manifestFiles has a non-string entry: ${JSON.stringify(entry)}`);
      continue;
    }
    if (seen.has(entry)) duplicates.add(entry);
    else seen.add(entry);
  }
  if (duplicates.size > 0) {
    issues.push(`artifact.manifestFiles has duplicate entries: ${[...duplicates].join(', ')}`);
  }
  const missing = expected.filter((name) => !seen.has(name));
  const extra = [...seen].filter((name) => !expected.includes(name));
  if (missing.length > 0) {
    issues.push(`artifact.manifestFiles is missing: ${missing.join(', ')}`);
  }
  if (extra.length > 0) {
    issues.push(`artifact.manifestFiles has unexpected entries: ${extra.join(', ')}`);
  }
  if (
    issues.length === 0 &&
    (manifestFiles.length !== expected.length ||
      manifestFiles.some((name, index) => name !== expected[index]))
  ) {
    issues.push(
      `artifact.manifestFiles must be exactly ${JSON.stringify(expected)} in that order`,
    );
  }
  if (issues.length > 0) {
    issues.push(`expected explicit metadata files ${JSON.stringify(expected)}`);
  }
  return issues;
}

export function artifactFiles(root) {
  const files = [];
  const walk = (directory) => {
    for (const entry of readdirSync(directory).sort()) {
      const absolute = join(directory, entry);
      const stat = statSync(absolute);
      if (stat.isDirectory()) walk(absolute);
      else if (stat.isFile()) files.push(absolute);
    }
  };
  walk(root);
  return files
    .map((absolute) => ({ absolute, relative: relative(root, absolute).split(sep).join('/') }))
    .sort((a, b) => (a.relative < b.relative ? -1 : a.relative > b.relative ? 1 : 0));
}

/**
 * SHA-256 over the schema and sorted JSON records of path, size and file SHA-256.
 *
 * Hashing excludes the explicit `manifestFiles` metadata list plus
 * `manifestFile`. The list is never inferred and never matches arbitrary JSON:
 * adding a file outside it fails validation. `manifestFiles` defaults to the
 * two known identity files, so a raw demo build (demo-manifest.json only) and a
 * packaged root (both identity files) recompute the same digest.
 */
export function hashArtifact(
  root,
  { manifestFile = DEMO_MANIFEST_FILE, manifestFiles = ARTIFACT_METADATA_FILES } = {},
) {
  const excluded = new Set(manifestFiles);
  excluded.add(manifestFile);
  const hash = createHash('sha256').update(DEMO_MANIFEST_SCHEMA + '\n');
  for (const file of artifactFiles(root)) {
    if (excluded.has(file.relative)) continue;
    const bytes = readFileSync(file.absolute);
    const fileDigest = createHash('sha256').update(bytes).digest('hex');
    hash.update(JSON.stringify([file.relative, bytes.length, fileDigest]) + '\n');
  }
  return hash.digest('hex');
}

export function readArtifactManifest(root, { manifestFile = DEMO_MANIFEST_FILE } = {}) {
  const path = join(root, manifestFile);
  if (!existsSync(path)) return { path, manifest: null, error: `manifest not found: ${path}` };
  try {
    return { path, manifest: JSON.parse(readFileSync(path, 'utf8')), error: null };
  } catch (error) {
    return { path, manifest: null, error: `manifest is not valid JSON: ${error.message}` };
  }
}

const COMMIT = /^[0-9a-f]{40}$/;
const DIGEST = /^[0-9a-f]{64}$/;

function readIdentityJson(root, name) {
  const path = join(root, name);
  if (!existsSync(path)) return { path, value: null, error: `${name} not found: ${path}` };
  try {
    const value = JSON.parse(readFileSync(path, 'utf8'));
    if (!value || typeof value !== 'object' || Array.isArray(value)) {
      return { path, value: null, error: `${name} is not an object` };
    }
    return { path, value, error: null };
  } catch (error) {
    return { path, value: null, error: `${name} is not valid JSON: ${error.message}` };
  }
}

/**
 * Bind the build stamp `demo.json` to the other identity surfaces. The manifest
 * records the commit and profile of the compiled bytes. Require agreement
 * with the supplied head and version.json before accepting that identity.
 */
export function readDemoStamp(root, { manifest = null, head = null } = {}) {
  const stampRead = readIdentityJson(root, DEMO_STAMP_FILE);
  const versionRead = readIdentityJson(root, DEMO_VERSION_FILE);
  const issues = [];
  if (stampRead.error) issues.push(stampRead.error);
  if (versionRead.error) issues.push(versionRead.error);

  const stamp = stampRead.value;
  const version = versionRead.value;
  if (stamp) {
    const revision = stamp.sourceRevision ?? '';
    if (typeof revision !== 'string' || !COMMIT.test(revision)) {
      issues.push(
        `demo.json.sourceRevision ${JSON.stringify(revision)} is not a 40-character lowercase git SHA`,
      );
    } else if (typeof head !== 'string' || !COMMIT.test(head)) {
      issues.push(
        `demo.json.sourceRevision ${revision} cannot be compared: --head is missing or not a 40-character lowercase git SHA`,
      );
    } else if (revision !== head) {
      issues.push(`demo.json.sourceRevision ${revision} does not match --head ${head}`);
    }
    if (manifest?.sourceCommit !== revision) {
      issues.push(
        `demo.json.sourceRevision ${revision} does not match demo-manifest.json sourceCommit ${manifest?.sourceCommit}`,
      );
    }

    const profile = stamp.profile ?? '';
    const manifestProfile = manifest?.buildProfile;
    if (typeof manifestProfile !== 'string' || manifestProfile === '') {
      issues.push(
        `demo.json.profile ${JSON.stringify(profile)} cannot be compared: demo-manifest.json buildProfile is missing`,
      );
    } else if (profile !== manifestProfile) {
      issues.push(
        `demo.json.profile ${JSON.stringify(profile)} does not match demo-manifest.json buildProfile ${JSON.stringify(manifestProfile)}`,
      );
    }
  }

  // Version binding is non-vacuous: both surfaces must carry a non-empty
  // version string, must agree with each other, and must agree with
  // demo-manifest.json when that manifest records a version. A missing version
  // is an explicit failure, never a silently skipped comparison.
  const stampVersion = stamp?.version;
  const versionVersion = version?.version;
  if (stamp && !isNonEmptyString(stampVersion)) {
    issues.push(
      `demo.json.version ${JSON.stringify(stampVersion ?? null)} is missing or not a non-empty string`,
    );
  }
  if (version && !isNonEmptyString(versionVersion)) {
    issues.push(
      `version.json.version ${JSON.stringify(versionVersion ?? null)} is missing or not a non-empty string`,
    );
  }
  if (
    isNonEmptyString(stampVersion) &&
    isNonEmptyString(versionVersion) &&
    stampVersion !== versionVersion
  ) {
    issues.push(
      `demo.json.version ${JSON.stringify(stampVersion)} does not match version.json.version ${JSON.stringify(versionVersion)}`,
    );
  }
  if (manifest && Object.prototype.hasOwnProperty.call(manifest, 'version')) {
    const manifestVersion = manifest.version;
    if (!isNonEmptyString(manifestVersion)) {
      issues.push(
        `demo-manifest.json version ${JSON.stringify(manifestVersion ?? null)} is present but is not a non-empty string`,
      );
    } else {
      for (const [surface, value] of [
        ['demo.json.version', stampVersion],
        ['version.json.version', versionVersion],
      ]) {
        if (isNonEmptyString(value) && value !== manifestVersion) {
          issues.push(
            `${surface} ${JSON.stringify(value)} does not match demo-manifest.json version ${JSON.stringify(manifestVersion)}`,
          );
        }
      }
    }
  }

  return { stamp, version, issues };
}

function isNonEmptyString(value) {
  return typeof value === 'string' && value.trim() !== '';
}

/**
 * Validate the fields the gate needs. It intentionally ignores extra fields a
 * publishing workflow may add to the manifest.
 */
export function validateManifest({ manifest, digest, buildProfiles, head }) {
  const issues = [];
  if (!manifest || typeof manifest !== 'object') return ['manifest is missing or not an object'];
  if (manifest.schema !== DEMO_MANIFEST_SCHEMA) {
    issues.push(`manifest schema must be ${DEMO_MANIFEST_SCHEMA}`);
  }
  if (typeof manifest.sourceCommit !== 'string' || !COMMIT.test(manifest.sourceCommit)) {
    issues.push('sourceCommit must be a 40-character lowercase git SHA');
  } else if (head !== undefined && manifest.sourceCommit !== head) {
    issues.push(`sourceCommit ${manifest.sourceCommit} does not match --head ${head}`);
  }
  if (!buildProfiles.includes(manifest.buildProfile)) {
    issues.push(`buildProfile must be one of ${buildProfiles.join(', ')}`);
  }
  if (!DIGEST.test(manifest.assetDigest ?? '')) {
    issues.push('assetDigest must be a 64-character lowercase SHA-256');
  } else if (digest && manifest.assetDigest !== digest) {
    issues.push(`assetDigest ${manifest.assetDigest} does not match artifact ${digest}`);
  }
  return issues;
}
