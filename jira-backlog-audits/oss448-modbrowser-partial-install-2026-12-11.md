# OSS-448 slice 4 — mod browser partial-install reporting

Date: 2026-12-11
Base head: `7b6758b9e` (clean isolated worktree at `D:/carbonpanel-wt/oss448-modbrowser`)
Implementation head: `5cd8806617ea32844dff7ac6fb780f0892319aab`

## Defect

A failed or partially successful online mod install produced one error toast that only joined the
server's raw `errors[]` strings. The dialog already received per-item `installOutcomes` from the
store, but the toast ignored them, so an operator could see that "something" failed without being
able to tell which item failed or why. This was worst for multi-item installs (root mod plus
dependencies), where the joined text was an undifferentiated blob.

## Root cause

`web/carbon-panel/src/lib/components/mod-browser-dialog.svelte` handled the non-success result of
`store.installServerItems(...)` by joining `response.errors` into one string and calling
`toast.error` with it. `web/carbon-panel/src/lib/mods/mods-browser-store.svelte.ts` already builds
one `InstallOutcomeRow` per requested item (`green` when the response's `installed` files contain
the item, `red` with the matching error detail otherwise), but the dialog did not derive anything
from those rows for the toast.

## Change

- Added `failureSummary(rows: InstallOutcomeRow[])` beside the install flow. It selects `red`
  rows, names at most three failures as `name (reason)`, collapses the rest into `+N more`, trims
  whitespace and caps each reason at 80 characters. It returns an empty string when there is no
  per-item failure data.
- The non-success branch now computes the existing base text exactly as before and appends the
  structured summary only when it is non-empty:
  `toast.error(summary ? `${base} ${summary}` : base)`.
- The full-success branch is untouched: one `toast.success`, same installed flags, same counts.
- No store contract or RPC change; the summary is derived from `installOutcomes` and `errors`
  already available to the dialog. Per-item outcome rows remain rendered.

## Tests

Extended `web/carbon-panel/src/lib/components/mod-browser-dialog.dom.test.ts` (real-DOM suite):

- `a fully successful install keeps one success toast and no failure summary` — one success
  toast, no error toast, no `Failed:` block, unchanged `1 added` count.
- `a partial install names each failed item with its reason` — keeps the server message and joined
  error text, adds `Failed: dep-one (…)` with the HTTP 404 reason, and keeps the
  `Last install result` row visible.
- `more failures than the cap collapse into a remaining count` — four failures list three names
  plus `+1 more`, do not name the fourth in the summary, and still render all four outcome rows.

## Commands and results

From `D:/carbonpanel-wt/oss448-modbrowser/web/carbon-panel`:

- `bun run check` → `svelte-check found 0 errors and 0 warnings` (for app and demo configs). Only
  the pre-existing SvelteKit `config.alias` deprecation and `tsconfig` paths warnings remain.
- `bun test --conditions=browser --isolate src/lib/components/mod-browser-dialog.dom.test.ts src/lib/components/mod-browser-dialog.test.ts`
  → `37 pass`, `0 fail` (17 DOM tests including the three new ones; 20 source-contract tests).
- `bunx prettier --write src/lib/components/mod-browser-dialog.svelte src/lib/components/mod-browser-dialog.dom.test.ts`
  → svelte file unchanged; test file formatted.

The browser conditions are required: plain `bun test` resolves the Svelte server build and the DOM
tests fail with `lifecycle_outside_component` / `mount(...) is not available on the server`.

## Residual

- The summary only covers failures the store can attribute to an item (`tone === 'red'`). If a
  response fails without any per-item failure row, the prior joined-error toast is preserved and
  no structured section is added.
- Named failures are capped at three and reasons at 80 characters by constants in the dialog.
- No local server was needed; no network, Docker, GitHub, Jira, or service action was performed.
- The audit note itself is committed immediately after the implementation commit; the exact final
  worktree head is the child of `5cd8806617ea32844dff7ac6fb780f0892319aab`.

Verdict: pass
Verdict reasons: `mod-browser-dialog.svelte` now appends a capped per-failed-item summary to partial-install error toasts while leaving the success path unchanged; `mod-browser-dialog.dom.test.ts` covers full success, partial failure naming/reasons, and the three-item cap; `bun run check` reported 0 errors/0 warnings and the focused bun test run reported 37 pass/0 fail; implementation head `5cd8806617ea32844dff7ac6fb780f0892319aab` is committed on base `7b6758b9e`.
