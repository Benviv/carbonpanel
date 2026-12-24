# OSS-523 Polish Follow-up Review

**Reviewed commit:** `a673140c25469981f7b7d4f7dd2ce11d2b6c04b0` — `fix(web): keep valid restart drafts visible in mixed plans (OSS-523)`
**Branch:** `feat/oss523-visible-timing-followup`
**Parent:** `3a39935d7`
**Baseline:** `C:/carbonpanel-wt/oss523-timing-review/REVIEW-523-FOLLOWUP.md` (PASS WITH NITS at `3a39935d7`)
**Reviewer worktree:** `C:/carbonpanel-wt/oss523-polish-review`

**Verdict: PASS WITH NITS.** All four baseline findings are resolved. The per-field filter now shows a valid Memory restart beside a blank Server Name, the mixed/stop-only plans are exercised against the real mounted components, the comment and Memory validation use one source, and the restart filter excludes the union of blockers. The only remaining item is a presentation nit in adapter-unavailable builds.

## Scope and diff

`git diff 3a39935d7..HEAD` changes 4 files (`+76/−35`), all in `web/carbon-panel`:

| File | +/− | Nature |
|---|---:|---|
| `src/lib/components/carbon/CarbonFloatingActionBar.svelte` | 10/11 | drop the whole-section `scheduleReady` gate from timing; action gate unchanged |
| `src/lib/components/carbon/CarbonFloatingActionBar.a11y-dom.test.ts` | 7/9 | invert the old "no restart line" expectation |
| `src/lib/components/server-settings.svelte` | 14/15 | per-field restart filter, union invalid set, `memoryText` source, comment |
| `src/lib/components/server-settings-intent.dom.test.ts` | 45/0 | two real-plan integration tests |

No markup, role, ARIA, keyboard handler, focus call, or disabled-state change. No unrelated churn.

## Checks run

From `C:/carbonpanel-wt/oss523-polish-review/web/carbon-panel`, with the checkout's pinned `bun` (1.4.2) and `node_modules` installed offline from `C:/carbonpanel-wt/bun-cache`:

```
bun install --frozen-lockfile --offline
# 236 packages installed [48.42s], 48.9s wall

bun test --conditions=browser --isolate \
  src/lib/components/carbon/CarbonFloatingActionBar.a11y-dom.test.ts \
  src/lib/components/server-settings-intent.dom.test.ts
# 73 pass, 0 fail, 2 files, 239.16s, exit 0 (cold run)

bun test --conditions=browser --isolate \
  src/lib/components/carbon/CarbonFloatingActionBar.a11y-dom.test.ts \
  src/lib/components/server-settings-intent.dom.test.ts \
  src/routes/servers/scheduling-first-batch.dom.test.ts \
  src/routes/servers/scheduling-flow.dom.test.ts \
  src/routes/servers/scheduling-ui.contract.test.ts
# 104 pass, 0 fail, 5 files, 80.23s, exit 0

bunx svelte-check --tsconfig ./tsconfig.json
# 0 errors, 0 warnings, exit 0, 72.4s
```

The baseline suite was 102 tests; this head adds two real-plan tests (the renamed a11y test replaces one expectation rather than adding a test). The expected "refusing to save while not ready" stack traces still print to stderr; the pass counts and exit 0 confirm they are assertions.

I also ran a temporary, untracked probe test file against the same mounted components to cover the two states the committed tests do not (blank Memory with a valid name, and fully blank), then deleted it. `git status --porcelain` is empty; the reviewed worktree is clean apart from the ignored `node_modules`.

## Observed behavior

| Draft on the running server | Bar timing line | Bar schedule action | Enqueue |
|---|---|---|---|
| Name `'   '`, Memory `2045` | `Fix before saving: Server Name.` + `Restart required: Memory.` | absent; footer action present but disabled | none (probe: `stages.length === 0`) |
| Name `beta`, Memory `''` | `Saves now: Server Name.` + `Fix before saving: Memory.` | absent | none; no `Restart required:` text |
| same, then Memory `2045` | `Saves now: Server Name.` + `Restart required: Memory.` | enabled | dialog stages both `name` and `memory` (probe) |
| Memory `2045` only (existing test) | `Restart required: Memory.` | enabled | exactly `memory` |
| Name `'   '`, Memory `''` | `Fix before saving: Server Name, Memory.` | absent | none; no save/schedule action |
| Adapter unavailable, Memory `2045` | `Restart required: Memory.` | absent | none |

So: the valid Memory **timing line** is visible with a blank Server Name, but the **schedule button is not** and nothing can be enqueued while the name is also an invalid changed field. That is consistent with the typed intent contract (`buildServerScheduleIntent` includes the blank name, `serverScheduleIntentError` rejects it); the baseline asked only that the restart group stop being suppressed. With a valid name and only Memory changed, the existing tests confirm exactly a Memory schedule.

## Findings

### 1. Medium — section-wide restart suppression — RESOLVED

The bar no longer drops `restart` when the section is not schedule-ready:

- `web/carbon-panel/src/lib/components/carbon/CarbonFloatingActionBar.svelte:139-145`:
  `const registered: DirtySectionSaveTiming | null = entry.saveTiming?.() ?? null;` … “Sections own the per-field split. A valid restart field stays in the restart group even while a sibling field (or a missing capability) withholds the schedule action”.
- `web/carbon-panel/src/lib/components/server-settings.svelte:709-713`:
  `const invalidFields = new Set([...editPlan.invalid, ...scheduleValueInvalidFields]);` … `restart = fieldLabels(schedulableLeft.filter((field) => !invalidFields.has(field)));`

Verified by the committed `server-settings-intent.dom.test.ts:983` and by the probe: `Restart required: Memory.` renders with the name blank. Scope note: action availability is still section-gated at `CarbonFloatingActionBar.svelte:103-105` (`entry.schedule && entry.scheduleReady?.() !== false`), so the line is visible but not actionable until the name is fixed. That is the intended “gate only capability/action separately” split, not a regression.

### 2. Low/Medium — new groups never exercised end-to-end — RESOLVED

`web/carbon-panel/src/lib/components/server-settings-intent.dom.test.ts:983` mounts the real `ServerSettings` + `CarbonFloatingActionBar` with the typed scheduling fixture, types `name = '   '` and `memory = '2045'`, and asserts the exact labels plus action absence:

```
assert.match(timing.textContent ?? '', /Fix before saving: Server Name\./);
assert.match(timing.textContent ?? '', /Restart required: Memory\./);
assert.equal(button(ui.barTarget, 'Schedule for next restart'), undefined, …);
```

`:1011` does the same for the stop-only port plan (`/Needs server stopped: Port\./`, and no restart group). Together with the existing save+restart test at `:1028`, all four groups now come from a real plan, not only the synthetic fixtures in the a11y suite. This is label-level, not just counts. **Would it fail at `3a39935d7`?** Yes. At the parent, `saveTiming` set `restart` to `[]` whenever `scheduleTimingReady` was false, and the bar repeated the same gate; with a blank name the `Restart required: Memory.` assertion has nothing to match. No worktree rewrite was needed to establish this; it follows directly from the removed parent line.

### 3. Low — “same gate” comment and dual Memory source — RESOLVED

`web/carbon-panel/src/lib/components/server-settings.svelte:246-252` now describes a deliberately narrower, value-level readiness and says the bar composes the action gate:

```
* It deliberately omits the batch read state that `scheduleBlockedReason`
* adds on top; the bar's action gate composes both, while a restart field's
* own validity decides whether its timing line reads "Restart required".
```

The section's invalid-value predicate now reads the same raw source as `scheduleValueError`:

- `server-settings.svelte:268`: `if (field === 'memory') return validateServerMemoryMb(memoryText).value === null;`
- `server-settings.svelte:221`: `const memoryError = validateServerMemoryMb(memoryText).error;`

`formData.memory` remains the normalized numeric state used by the write path, but the validation/display decision is single-sourced on `memoryText`.

### 4. Nit — restart filter should exclude the blocker union — RESOLVED

`web/carbon-panel/src/lib/components/server-settings.svelte:709-712` builds one `invalidFields` set from `editPlan.invalid` plus `scheduleValueInvalidFields` and uses it for both `invalid` and `restart`. A future schedulable metadata field with a non-blank validation rule can no longer appear in both `Fix before saving` and `Restart required`. Today the mixed plan renders `Server Name` once in the fix group and `Memory` once in the restart group.

## Answers to the review questions

1. **Blank name + valid Memory.** The Memory restart **line** is visible and no schedule action is offered, so nothing is enqueued (probe observed `stages.length === 0` and a disabled footer action). The now-visible line is the fix; “enqueue exactly a memory restart” is not possible in this state because the blank name is part of the same intent and would be rejected.
2. **Blank Memory + valid name.** Typing `''` after a valid name shows `Saves now: Server Name.` and `Fix before saving: Memory.`, with no restart group and no action. Typing `2045` moves Memory into `Restart required:` and enables the schedule dialog, which stages both changed fields (`name`, `memory`) because the name is also dirty. Fully blank shows only `Fix before saving: Server Name, Memory.` and both save/schedule actions are absent.
3. **Would the new test fail at the parent?** Yes, for the reason in Finding 2. The new test drives the real plan and asserts labels, not counts.
4. **A11y adjustments.** They remain meaningful: the renamed test now asserts the restart line exists while `scheduleReady = false` and that the schedule action is still absent, which is exactly the new contract. This repo has no `axe-core`/`vitest-axe` dependency and the file contains no `axe.run`; “a11y-dom” here means DOM/ARIA behavior. The diff changes no markup, role, `aria-*`, label, or live region, so roles/ARIA are substantively unchanged and the diff cannot introduce a new axe violation. The timing text is still ordinary visible text in `p[data-change-timing]` (`CarbonFloatingActionBar.svelte:716-732`), not a live region; the existing live announcement remains the section count.
5. **Regression check.** No keyboard, focus, or disabled-semantics change: only text membership and pure `$derived` computation changed; the action gate at `CarbonFloatingActionBar.svelte:103-105` and `169-171` is untouched. `saveTiming` is an arrow re-read on each bar query, so the per-field filter cannot capture a stale `editPlan`/`memoryText`.

## Falsification note

I actively tried to falsify the “Memory restart is actionable while Server Name is blank” reading: I typed a valid Memory value with a whitespace-only name, looked for a bar action, clicked nothing (none exists), and confirmed the footer action is disabled and the stage fixture receives zero calls. The visible line is real; a Memory-only enqueue in that state is not. I also confirmed the opposite direction: with the name valid and only Memory dirty, the schedule dialog stages exactly one `memory` change (existing test `server-settings-intent.dom.test.ts:504-560`), while a dirty name plus Memory stages both.

## New findings

**Nit (non-blocking) — an unactionable “Restart required” line in adapter-unavailable builds.**
With `scheduleCapability.available === false`, `saveTiming` still emits the valid restart group (`server-settings.svelte:709-713`) and the bar renders `Restart required: Memory.` (`CarbonFloatingActionBar.svelte:721-723`) while no schedule action exists (`:103-105`). The label is truthful about the change, and the section footer still carries the disabled action/title, but the bar gives no reason for the missing action. This is the deliberate consequence of the Finding 1 fix, not a data-safety issue.

No other new product defects found. The fully blank and blank-Memory states behave consistently and are worth a future committed test (the probe covered them only transiently).

## Smallest remaining fix

Either accept the adapter-unavailable presentation as-is, or add one short bar hint beside the restart line when a restart group is present but the section is not schedule-ready solely because the typed contract is unavailable (reuse the existing `data-timing-schedule="unavailable"` style). Do not re-couple visibility to `scheduleReady`; that would reintroduce Finding 1.

## Coordinator handoff

Worktree: `C:/carbonpanel-wt/oss523-polish-review` (branch `feat/oss523-visible-timing-followup`).
Publish: `REVIEW-523-POLISH.md` only (report commit, no product/test changes). Reviewed head `a673140c25469981f7b7d4f7dd2ce11d2b6c04b0`; parent `3a39935d7`. GitHub/Jira/push remain with the orchestrator.
