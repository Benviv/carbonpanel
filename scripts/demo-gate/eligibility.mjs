// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Atomic eligibility. A target is eligible only when every check its stage
// declares has passed in the same run, against the same artifact digest, with
// a manifest that still names the commit under promotion. A partial result is
// never eligible: there is no "mostly green" promotion.

import { pendingMethods } from './inventory.mjs';
import { validateManifest } from './artifact.mjs';

export const STAGE_ORDER = Object.freeze(['baseline', 'artifact', 'public']);

export function stageIndex(stage) {
  return STAGE_ORDER.indexOf(stage);
}

function checkStages(checks) {
  return new Set(checks.map((check) => check.stage));
}

// A check without an id must still be nameable in a blocker. Blank ids are
// blockers themselves: they are never silently skipped or folded into an
// anonymous row that can pass the gate.
function checkId(check) {
  return typeof check.id === 'string' && check.id.trim() !== '' ? check.id : null;
}

function notSet(id) {
  return typeof id === 'string' && id.trim() !== '' ? id : '(unnamed check)';
}

function countStatuses(checks) {
  const counts = { passed: 0, failed: 0, skipped: 0 };
  for (const check of checks) counts[check.status] = (counts[check.status] ?? 0) + 1;
  return counts;
}

/**
 * @param {object} options
 * @param {'baseline'|'artifact'|'public'} options.target
 * @param {Array<{id:string,stage:string,status:string,detail?:string,artifactDigest?:string}>} options.checks
 * @param {{digest:string,manifest:object}|null} options.artifact
 * @param {string|null} options.head source commit the gate was invoked for
 * @param {object|null} options.matrix coverage matrix, for pending-method checks
 * @param {string[]|null} options.expectedChecks exact ids this mode must record
 */
export function evaluateEligibility({
  target = 'baseline',
  checks = [],
  artifact = null,
  head = null,
  matrix = null,
  expectedChecks = null,
} = {}) {
  const blockers = [];
  const targetIndex = stageIndex(target);
  if (targetIndex < 0) {
    return {
      eligible: false,
      target,
      blockers: [`unknown stage ${target}`],
      counts: {},
      considered: { total: 0, passed: 0, failed: 0, skipped: 0 },
      excluded: { total: 0, passed: 0, failed: 0, skipped: 0, ids: [] },
      expectedChecks: [],
    };
  }

  const indexes = checks.map((check) => stageIndex(check.stage));
  const consideredChecks = checks.filter(
    (check, index) => indexes[index] >= 0 && indexes[index] <= targetIndex,
  );
  const excludedChecks = checks.filter((check, index) => indexes[index] > targetIndex);

  const present = checkStages(checks);
  const requiredStages = STAGE_ORDER.slice(0, targetIndex + 1);
  for (const stage of requiredStages) {
    if (!present.has(stage)) blockers.push(`no ${stage} checks were recorded`);
  }

  // Identity is mandatory. A stage row with no id cannot prove which check it
  // satisfied, so it blocks instead of disappearing from duplicate detection.
  checks.forEach((check, index) => {
    if (checkId(check) === null) {
      blockers.push(`check ${index + 1} has no id (stage ${check.stage ?? '(missing)'})`);
    }
  });

  // A stage outside STAGE_ORDER is never silently skipped: an evidence file
  // must not be able to hide a check behind a typo.
  for (const check of checks) {
    if (stageIndex(check.stage) < 0) {
      blockers.push(`${notSet(check.id)}: unknown stage ${check.stage}`);
    }
  }

  const idCounts = new Map();
  for (const check of checks) {
    const id = checkId(check);
    if (id === null) continue;
    idCounts.set(id, (idCounts.get(id) ?? 0) + 1);
  }
  for (const [id, occurrences] of idCounts) {
    if (occurrences > 1) blockers.push(`check id ${id} was recorded more than once`);
  }

  // Artifact and public eligibility must be judged against an explicit set of
  // required ids, not whatever the run happened to record. A mode that
  // legitimately records fewer checks passes its own exact set.
  const expected = [];
  if (expectedChecks === null || expectedChecks === undefined) {
    if (targetIndex >= stageIndex('artifact')) {
      blockers.push(`no expected check set was supplied for ${target} eligibility`);
    }
  } else if (!Array.isArray(expectedChecks)) {
    blockers.push('expectedChecks must be an array of check ids');
  } else {
    if (expectedChecks.length === 0 && targetIndex >= stageIndex('artifact')) {
      blockers.push(`no expected check set was supplied for ${target} eligibility`);
    }
    const consideredIds = new Set(consideredChecks.map(checkId).filter(Boolean));
    const presentIds = new Set(checks.map(checkId).filter(Boolean));
    const seen = new Set();
    for (const rawId of expectedChecks) {
      if (typeof rawId !== 'string' || rawId.trim() === '') {
        blockers.push('expectedChecks must contain only non-empty strings');
        continue;
      }
      if (seen.has(rawId)) continue;
      seen.add(rawId);
      expected.push(rawId);
      if (!consideredIds.has(rawId)) {
        blockers.push(
          presentIds.has(rawId)
            ? `expected check ${rawId} was recorded outside the ${target} target`
            : `missing expected check ${rawId}`,
        );
      }
    }
  }

  for (const check of consideredChecks) {
    if (check.status !== 'passed') {
      blockers.push(
        `${notSet(check.id)} is ${check.status}${check.detail ? `: ${check.detail}` : ''}`,
      );
    }
  }

  if (targetIndex >= stageIndex('artifact')) {
    // Every artifact-stage and public-stage row must carry the digest of the
    // artifact this run evaluated. A missing digest is a blocker, never a
    // silently skipped comparison.
    for (const check of consideredChecks) {
      if (check.stage === 'baseline') continue;
      if (typeof check.artifactDigest !== 'string' || check.artifactDigest.trim() === '') {
        blockers.push(`${notSet(check.id)} has no artifact digest`);
      } else if (artifact?.digest && check.artifactDigest !== artifact.digest) {
        blockers.push(`${notSet(check.id)} was recorded against a different artifact digest`);
      }
    }

    if (!artifact?.digest) {
      blockers.push('no artifact digest was computed');
    }
    if (!artifact?.manifest) {
      blockers.push('no demo manifest was read');
    } else {
      blockers.push(
        ...validateManifest({
          manifest: artifact.manifest,
          digest: artifact.digest,
          buildProfiles: artifact.buildProfiles ?? ['demo', 'public-demo', 'nightly-demo'],
        }).map((issue) => `manifest: ${issue}`),
      );
    }
  }

  if (targetIndex >= stageIndex('public')) {
    if (!head) blockers.push('no head commit was supplied for public eligibility');
    else if (artifact?.manifest?.sourceCommit !== head) {
      blockers.push(
        `manifest sourceCommit ${artifact?.manifest?.sourceCommit ?? '(missing)'} does not match head ${head}`,
      );
    }
    if (!matrix) blockers.push('no coverage matrix was supplied');
    else {
      const pending = pendingMethods(matrix);
      if (pending.length > 0) {
        blockers.push(
          `${pending.length} generated methods still have a pending disposition (first: ${pending[0].key})`,
        );
      }
    }
  }

  // Count only the checks this target actually considers. A baseline verdict
  // must never sit above failed or skipped artifact-stage rows: those rows were
  // not part of the decision and are reported separately as excluded.
  const counts = countStatuses(consideredChecks);
  const considered = { total: consideredChecks.length, ...counts };
  const excluded = {
    total: excludedChecks.length,
    ...countStatuses(excludedChecks),
    ids: excludedChecks.map((check) => notSet(check.id)),
  };
  return { eligible: blockers.length === 0, target, blockers, counts, considered, excluded, expectedChecks: expected };
}

export function formatEligibility(result) {
  const verdict = result.eligible ? 'ELIGIBLE' : 'INELIGIBLE';
  const counts = result.counts ?? {};
  const considered = result.considered ?? {};
  const passed = counts.passed ?? 0;
  const failed = counts.failed ?? 0;
  const skipped = counts.skipped ?? 0;
  const total = considered.total ?? passed + failed + skipped;
  const summary =
    failed + skipped === 0
      ? `${passed} passed of ${total} considered`
      : `${passed} passed, ${failed} failed, ${skipped} skipped of ${total} considered`;
  let checksLine = `Checks: ${summary}`;
  const excluded = result.excluded ?? {};
  if ((excluded.total ?? 0) > 0) {
    const rows = excluded.total === 1 ? 'row' : 'rows';
    checksLine += `; ${excluded.total} ${rows} outside ${result.target} target`;
    if ((excluded.ids ?? []).length > 0) checksLine += ` (${excluded.ids.join(', ')})`;
  }
  const lines = [`${verdict} for stage ${result.target}`, checksLine];
  for (const blocker of result.blockers) lines.push(`- ${blocker}`);
  if (result.blockers.length === 0) lines.push('- every required check passed in this run');
  return lines.join('\n');
}
