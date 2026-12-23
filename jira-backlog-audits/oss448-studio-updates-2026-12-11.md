# OSS-448 studio: stale update badges + mod version choice (slices 1–2)

- Date: 2026-12-11
- Checkout: `C:/carbonpanel-wt/oss448-studio`
- Base: exact main `7b6758b9edbdc6640b40b81ef5de510880bfa208`
- Implementation commit: `c6a8cdc7ac105a18ab16777fccb11a61c64e6017`

## Defect

Both slices were in `web/carbon-panel/src/routes/modpacks/studio/[id]/+page.svelte`.

1. **Stale "Update Ready" badges.** `updatesMap` was only written by
   `checkUpdates()`. `loadPack()` and the `mcChanged` branch of `saveMetadata()`
   replaced `pack`/`loadedMCVersion` but left the previous update results in
   place, so Mods-table badges and the `Updates (n)` filter count kept
   describing the pre-reload or pre-MC-change pack.
2. **No version choice when adding a mod.** `addModToPack()` resolved the
   compatible versions, then installed `versions[0]` unconditionally, so a
   beta or older build could be installed even when a stable/newer compatible
   release existed.

## Root cause

- `updatesMap` had no invalidation path outside `checkUpdates`; the two state
  transitions that make prior results meaningless (pack reload, saved MC
  version change) did not touch it.
- `addModToPack()` had no UI step between `findModVersions()` and
  `modFromSearch()`, so the first catalog entry was the only possible choice.
  `mapModVersion()` also dropped the catalog release channel
  (`versionType`), so a "prefer release" default was not derivable.

## Change (all in the checkout; no other lane's files touched)

`web/carbon-panel/src/routes/modpacks/studio/[id]/+page.svelte`

- `invalidateUpdateResults()` at :157 sets `updatesMap = {}`. Called from
  `loadPack()` :300 and from the `mcChanged` branch of `saveMetadata()` :321.
  `checkUpdates()` remains the only writer of fresh availability results.
- `addModToPack()` now resolves versions and opens a picker instead of
  installing; new `confirmAddMod()` :577 installs the selected version through
  the existing `modFromSearch()` → `postMod()` → dependency resolution →
  `loadPack()` path, guarded by `addingVersion`.
- `defaultVersionId()` :542 picks the first version whose `version_type` is
  `release` (case-insensitive), falling back to `versions[0]`.
- Version-picker `CarbonModal` (after the Add Mods modal) uses the page's
  existing `CarbonSelect` pattern with `data-testid="studio-add-version"` and
  lists `version_number || name || id` plus the release channel. It cannot be
  dismissed while the install request is in flight.
  `mod-browser-dialog.svelte` and its store were not modified.

`web/carbon-panel/src/lib/features/modpacks/studio/mod-actions.ts`

- `ModVersionChoice.version_type?: string` added and populated in
  `mapModVersion()` from `version.versionType`, so the picker can label and
  default by release channel.

Tests

- New `web/carbon-panel/src/routes/modpacks/studio/[id]/studio-updates.dom.test.ts`
  (happy-dom DOM test, same harness as neighbouring `*.dom.test.ts`):
  - Check updates → badge + `Updates (1)`; Run Refresh → badges gone and
    `Updates (0)` until Check updates runs again.
  - Saved MC-version change → stale badge/count cleared; Check updates
    restores them.
  - Add mod whose catalog order is beta-first → picker defaults to the release
    version; selecting the beta and confirming POSTs `version_id: 'v-beta'`,
    `file_name: 'beta-mod-2.0.0-beta.jar'`, `side: 'client'`.
- `web/carbon-panel/src/lib/features/modpacks/studio/mod-actions.test.ts`
  expectation updated for the new `version_type: 'release'` field.

## Commands and results

Run in `C:/carbonpanel-wt/oss448-studio/web/carbon-panel`:

- `bun install --frozen-lockfile` — restored missing dev deps
  (`happy-dom`, `@happy-dom/global-registrator`); lockfile unchanged.
- `bun test --conditions=browser --isolate "src/routes/modpacks/studio/[id]/studio-updates.dom.test.ts"`
  → `3 pass, 0 fail`.
- `bun test --conditions=browser --isolate src/routes/modpacks src/lib/features/modpacks src/lib/components/mod-browser-dialog.dom.test.ts`
  → `109 pass, 0 fail` across 13 files (new test plus existing studio,
  mod-actions and mod-browser coverage).
- `bun run check` → `svelte-check found 0 errors and 0 warnings` for both
  `tsconfig.json` and `demo/tsconfig.json`.
- `prettier --check` on the four touched source/test files → "All matched
  files use Prettier code style!".

No server, network calls, Jira/GitHub actions, pushes, or other checkouts.

## Residual

- Update results are invalidated on pack reload and on a saved MC-version
  change; a pack mutated by another surface still needs a reload or Check
  updates to refresh badges.
- The picker shows version number and release channel only (no size,
  downloads, or per-version dependency list).
- `version_type` is optional in catalog data; when absent the default is the
  first resolved version, matching previous behaviour.
- The post-MC-change migration simulation does not populate update results;
  Check updates is still required.

## Exact head

`c6a8cdc7ac105a18ab16777fccb11a61c64e6017` (implementation commit, parent
`7b6758b9edbdc6640b40b81ef5de510880bfa208`). The audit-note commit added on top
of it is the final branch head.

Verdict: PASS — slices 1 and 2 fixed in the studio route with focused DOM coverage; `bun run check` clean, targeted suites 109/109, Prettier clean at `c6a8cdc7a`.

Verdict reasons: `+page.svelte` :157/:300/:321 invalidate `updatesMap` on reload and MC-version change; :542/:577 and the `studio-add-version` picker route the operator's version choice through `modFromSearch()`; `studio-updates.dom.test.ts` passes 3/3 and `modpacks` + `mod-browser-dialog.dom.test.ts` pass 109/109; `bun run check` reports 0 errors/0 warnings.
