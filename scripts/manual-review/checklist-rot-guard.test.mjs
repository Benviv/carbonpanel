// SPDX-License-Identifier: MPL-2.0
// Rot guard for the manual-review checklist (OSS-384; OSS-318 residual #3).
//
// CHECKLIST.md is prose a human follows long after the code moved. These
// assertions are deliberately narrow: they stop the specific closed claims we
// removed from coming back without a fresh walk, and they keep every path the
// checklist names pointing at something real. They are not a style rule and do
// not stop a verified gap from being documented again.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { existsSync, readFileSync, statSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '../..');
const checklist = readFileSync(join(root, 'scripts/manual-review/CHECKLIST.md'), 'utf8').replace(
  /\r\n/g,
  '\n'
);

// One pattern per closed section-E claim. Re-adding any of these means a
// reviewer could re-report fixed work, so fail instead of letting the checklist
// drift back to its pre-fix state. Update this list only with a fresh code walk.
const CLOSED_CLAIMS = [
  ['the red pip for non-error states', /\bred pip for non[- ]error states\b/i],
  // The header has been "Carbon Panel" with a brand mark and profile menu for
  // some time; the legacy badge is not a current surface.
  ['the "CARBON UI" header badge', /CARBON UI/i],
  // Changelog renders through marked.parse, never as literal markdown text.
  ['raw changelog markdown', /raw markdown|raw `#` text/i],
  // The Studio cards wrap from 390px upward; the ~880px clipping gap is gone.
  ['the ~880px Studio clipping claim', /(?:880\s*px[^\n]*(?:clip|cut|truncat)|(?:clip|cut|truncat)[^\n]*880\s*px)/i],
  // The tab indicator now animates transform, not width; the old jank is gone.
  ['the choppy tab-transition claim', /choppy[^\n]*(?:tab|transition|indicator)|(?:tab|transition|indicator)[^\n]*choppy/i]
];

test('the checklist does not re-acquire claims for gaps that are fixed', () => {
  for (const [claim, pattern] of CLOSED_CLAIMS) {
    assert.doesNotMatch(
      checklist,
      pattern,
      `stale checklist claim returned: ${claim}. Verify it against the code before documenting it again.`
    );
  }
});

test('the checklist records the head and date it was validated against', () => {
  assert.match(
    checklist,
    /^\*\*Reviewed code head:\*\* `[0-9a-f]{40}` \(main\)\. \*\*Validated:\*\* \d{4}-\d{2}-\d{2} \(UTC\)\.$/m,
    'add "**Reviewed code head:** `<sha>` (main). **Validated:** YYYY-MM-DD (UTC)." when re-walking the checklist'
  );
});

// What each section is anchored to in the tree. A missing heading means the
// document was rewritten rather than refreshed; a missing artifact means the
// surface moved and the section needs a new walk. Update both deliberately.
const SECTION_ANCHORS = [
  ['A. Shell and auth', 'scripts/manual-review/review.sh'],
  ['B. UI fixes in PR #229', 'web/carbon-panel/src/lib/components/additional-ports-editor.svelte'],
  ['C. Ownership and quarantine (PR #230)', 'internal/docker/installation.go'],
  ['D. Durable intent and recovery (PR #233)', 'internal/operation/operation.go'],
  ['F. Docs (PR #226)', 'CHANGELOG.md'],
  ['G. Windows firewall (outside the harness)', 'internal/rpc/services'],
  ['Teardown', 'scripts/manual-review/review.sh']
];
test('every checklist section maps to a real artifact', () => {
  const headings = [...checklist.matchAll(/^## (.+)$/gm)].map((match) => match[1]);
  assert.deepEqual(
    headings,
    SECTION_ANCHORS.map(([section]) => section),
    'checklist sections changed: add or remove an anchor here after walking the new section'
  );
  for (const [section, artifact] of SECTION_ANCHORS) {
    assert.ok(
      resolveReference(artifact),
      `checklist section ${section} maps to a missing path: ${artifact}`
    );
  }
});

// Pull file-ish tokens out of inline code, `go test` package arguments and
// the fenced Teardown command.
// Commands, credentials and prose spans are ignored because they contain spaces
// or have no path shape. Resolution also tries the web app and this directory so
// a checklist can use the path a reviewer would type.
const codeSpans = [...checklist.matchAll(/`([^`\n]+)`/g)].map((match) => match[1]);
const goTestPackages = [...checklist.matchAll(/go test (\.\/[^\s`]+)/g)].map((match) => match[1]);
const teardownScript = checklist.match(
  /^## Teardown\n\n```sh\nbash[ \t]+((?:\.\/)?scripts\/manual-review\/[^\s`]+\.sh)[ \t]+down[ \t]*\n```$/m
)?.[1];
const looksLikePath = (token) =>
  !/\s/.test(token) &&
  (token.startsWith('./') ||
    token.includes('/') ||
    /\.(?:md|go|ts|js|mjs|svelte|json|ya?ml|sh)$/.test(token));
const references = new Set(
  [...codeSpans.filter(looksLikePath), ...goTestPackages, teardownScript].filter(Boolean)
);
const resolutionRoots = [root, join(root, 'web/carbon-panel'), join(root, 'scripts/manual-review')];

function resolveReference(reference) {
  const clean = reference.replace(/^\.\//, '').replace(/[.,;:]$/, '');
  for (const base of resolutionRoots) {
    const candidate = join(base, clean);
    if (existsSync(candidate)) return candidate;
  }
  return null;
}

test('every path referenced by the checklist exists', () => {
  assert.ok(teardownScript, 'the fenced Teardown command must name a repository-relative script');
  const missing = [...references].filter((reference) => resolveReference(reference) === null);
  assert.deepEqual(
    missing,
    [],
    `checklist references paths that do not exist: ${missing.join(', ')}. Update the checklist or restore the artifact.`
  );
});

test('every test file referenced by the checklist exists', () => {
  const testReferences = [...references].filter((reference) =>
    /\.test\.(?:ts|js|mjs)$/.test(reference)
  );
  assert.ok(
    testReferences.length > 0,
    'checklist should name at least the rot-guard test so reviewers can run it'
  );
  for (const reference of testReferences) {
    const resolved = resolveReference(reference);
    assert.ok(resolved, `checklist references a missing test file: ${reference}`);
    assert.ok(statSync(resolved).isFile(), `checklist test reference is not a file: ${reference}`);
  }
});
