# OSS-406 acceptance coverage matrix

**Reconciled:** 2026-12-10 against `bf61582eff5a58f69ca4b50449635e2b3835c4bd` (origin/main). This
file is the durable index OSS-406 asks for: one row per required dimension, pointing at the recurring
test or CI job that actually exercises it. It is evidence by reference, not a verification run; each
row's job/test was read at the head above. Row 2 was refreshed at `3391c1aae` (evidence read at `7b6758b9e`).

**Freshness:** `scripts/check_acceptance_matrix.py` fails CI when a backticked path in the matrix
table or the prioritized backlog no longer exists, and reports past-EOF line ranges for the citation
forms it parses (`path:12`, `path:12-34`, `path:12,34-56`). Tokens it cannot parse, and bare `:NN`
continuations of a previous citation in the same cell, are skipped, so the guard is a delete/rot
alarm, not proof that every cited range was bounds-checked; it exits non-zero if it resolves zero
citations. It runs in the release-tools job at `.github/workflows/ci.yml` (added 2026-12-10 against
`33c31f96c`), so a deleted path or a stale range fails CI instead of rotting silently.

**Rules for maintaining this table**

- A row is **Backed** only when a recurring test, CI job, or scheduled workflow exercises the surface
  at every merge (or on a fixed schedule). Source presence, unit coverage of a helper, or a one-off
  manual pass is not backing.
- A row is **Partial** when some sub-surface is exercised but a required combination is not. Every
  Partial row must name its gap in the table; the gap is the acceptance residual for this issue.
- A row is **UNPROVEN** when no recurring evidence exercises the dimension at all. The row must name
  the missing evidence rather than borrow a nearby test as if it covered the dimension.
- Never promote a row to Backed by editing this file alone: add or extend the cited job/test first,
  then update the row with its path and the refresh anchor.
- When a cited path moves or is deleted, update this table in the same change that moves it.

## Matrix

| # | Dimension (issue wording) | Recurring evidence | Gap / remaining work | Status |
| - | --- | --- | --- | --- |
| 1 | OS, especially Windows runtime without UAC | `.github/workflows/ci.yml:127-154` runs `go test` for the files/config/proxy/module packages on `windows-latest` on every merge and then runs the two no-UAC guard scripts under `shell: pwsh` (PowerShell 7): `scripts/test-windows-clean-profile-ci.ps1:1-83` proves the clean-profile setup refuses execution outside a disposable hosted runner before any mutation, and `scripts/test-windows-verification-evidence.ps1:45-118` proves evidence records are accepted or rejected without elevation (line 45 needs pwsh 7 for `ConvertFrom-Json -AsHashtable`); the guard fixtures live in `scripts/testdata/windows-firewall-control/guard_test.go:1`. The Windows Compile Test job cross-compiles every package with `GOOS: windows` on ubuntu (`ci.yml:105-125`); `docs/testing/windows-verification.md:1-6` records that no UAC, firewall rule, or elevated terminal is required. | The panel binary and desktop journey are not executed automatically on Windows, and the compile job is cross-compilation, not runtime. `.github/workflows/windows-clean-profile.yml:5` is `workflow_dispatch`-only with no green run at this head, so it is a manual qualification and is not counted as recurring backing. P2 below. | Partial |
| 2 | CPU and deployment modes | The `build-and-push` Nightly job (`.github/workflows/cd.yml:100-116`) accepts scheduled runs and successful main-push CI. Its image build targets Linux amd64 and arm64 (build only; not runtime-qualified) (`.github/workflows/cd.yml:389-395`). The Dockerfile compiles the panel for the requested architecture (`docker/Dockerfile.carbon-panel:57-66`). The weekly upgrade rehearsal runs a Linux amd64 binary (`.github/workflows/upgrade-rehearsal.yml:13-14,71-84`). Separately, the release workflow runs native Linux amd64 and arm64 builds with a `--version` smoke on release tags, selected PRs and manual dispatches (release-time, not every-merge) (`.github/workflows/release.yml:15-42,231-243,262-279`). | The recurring build and amd64 rehearsal cover part of this row. The matrix still lacks recurring runtime qualification of the built panel image across both architectures and the single-node, controller-plus-node, Compose and native deployment combinations. P1 below. | Partial |
| 3 | Public contract and auth resource isolation | `internal/auth/oidc_http_test.go:184,269` cover OIDC success/rotation and refusal; `internal/rpc/stream_tenant_revocation_test.go:230` (`TestTwoTenantControllerStreamRevocationAndDelegation`) covers cross-tenant stream revocation and delegation. | None for these surfaces. New auth surfaces must add a row here when introduced. | Backed |
| 4 | Concurrency, migrations, rollback, failure | `.github/workflows/ci.yml:273-306` runs the race gate (`test-race`; `go test -race -timeout 35m` at `:305` across rpc/auth/reconciler/scheduler/docker/...); `.github/workflows/upgrade-rehearsal.yml:13-14,47-48` rehearses legacy-to-candidate upgrades weekly; `docs/adr/0044-disposable-upgrade-rehearsal-ci.md:28-69` and `scripts/test_upgrade_rehearsal_ci.py:109,185` pin the fail-closed fixtures; rollback of a partially applied mod/update install is asserted by `internal/staging/apply_test.go:130` (`TestApplyRollsBackWhenPublishFails`) and `internal/staging/recovery_module_test.go:106` (`TestRecoverInterruptedPublicationFinishesPartialModuleCompensation`). | None for the listed paths; the rollback anchors above are package tests, not a dedicated recurring rollback job, so a new rollback surface must add its own test and row. | Backed |
| 5 | UI workflows, a11y, responsive, themes, states | `.github/workflows/ci.yml:382-448` runs the Chromium accessibility journeys (`a11y-check.mjs` at `ci.yml:422-424`, native map viewport, World View scope/session recovery, the World View five-state acceptance matrix at `ci.yml:434-436` running `scripts/manual-review/e2e/worldview-five-state-matrix.mjs:1-621` over populated/loading/empty/denied/unknown states at 1440/390 in both themes, OIDC linking, diagnostics reconnect); `ci.yml:454-498` runs the Firefox/WebKit smoke; `scripts/manual-review/e2e/a11y-check.mjs:1997-2008` loops both themes and both densities at 360/1440 for the narrow-settings journey; component DOM suites such as `web/carbon-panel/src/lib/components/carbon/a11y-dom.test.ts` assert states and roles. | None for the journey matrix; newly added components still need their own DOM assertions. | Backed |
| 6 | Supported Minecraft selections | `docs/testing/modpack-compatibility-sweep.md:27-37` records the manual sequential sweep and the hand-maintained pack table; `internal/minecraft/modloader_selection_test.go:18-84` locks the loader/version selection for those nine packs through `GetAllModLoaders`, `MatchModLoader`, `FindMostRecentMinecraftVersion`, `compareVersions` and `MinecraftConstraintMatch`, without Docker or network. | The new test is selection-only and the sweep is still manual: there is no recurring runtime job that creates a server and resolves content for each supported loader/version selection. P1 below. | Partial |
| 7 | Packaging and upgrades | `.github/workflows/upgrade-rehearsal.yml:13-14,47-48` rehearses upgrades weekly; `.github/workflows/cd.yml:35-37` schedules the Nightly build, whose `build-and-push` job (`cd.yml:99-101`) builds and stages the image digest and whose `channel-transaction` job (`cd.yml:447-448`) publishes both registries and docs; automatic publication is gated on `vars.NIGHTLY_SCHEDULE_PUBLISH` in that job's condition (`cd.yml:451-456`, specifically `:453`). | None for the scheduled paths. `compose-release-qualification.yml` and `runtime-artifacts.yml` are dispatch/conditional-only, so they are additional manual gates rather than recurring backing; artifact boot qualification stays a separate OSS-380 gate. | Backed |
| 8 | Registry and documentation parity | `.github/workflows/dockerhub-description.yml:26-27` syncs the Hub description daily; `scripts/test_dockerhub_description.py:549` (`:557` asserts the schedule trigger) pins the workflow wiring and runs at `.github/workflows/ci.yml:38`; `scripts/test_docs_publication_gate.py` covers the docs-only publication workflow; `.github/workflows/ci.yml:512-536` (`knowledge:`) runs knowledge lint and the MCP smoke. | None for the registry/docs surfaces covered by those jobs. | Backed |
| 9 | Deterministic scale, resource budgets, cancellation | `docs/testing/oss499-race-budget.md:15-22` records the race-detector budget and `docs/testing/oss499-race-budget.md:24-29` the 30-minute sharding trigger; `internal/rpc/services/upload_staging_stream_test.go:229` (`TestStageContentReaderCancellationRemovesPartial`) asserts upload cancellation. | No published per-journey scale/resource budget table and no recurring budget job; cancellation is asserted only inside feature suites. P2 below. | Partial |

**Current result:** five of nine dimensions are backed by recurring evidence. The four partial
rows cover Windows full-panel runtime, CPU and deployment modes, supported Minecraft selections,
and deterministic scale and resource budgets. Sub-surfaces still unproven: native arm64 panel runtime, controller-plus-node/Compose/native deployment combinations.

## Prioritized recurring-test backlog

1. **P1 — Multi-architecture panel runtime.** Exercise the amd64 and arm64 images produced by
   the existing build. Run the `TestRuntimeQualificationMatrix` profiles against those images
   and cover single-node and controller-plus-node deployments.
2. **P1 — Supported Minecraft selection sweep as a job.** Turn the manual
   `docs/testing/modpack-compatibility-sweep.md` table into a scheduled matrix job over the supported
   loader/version pairs, at minimum proving server-create plus content-resolution for each selection.
3. **P2 — Windows full-panel runtime smoke.** Run the packaged panel on `windows-latest` without an
   elevated profile (create a server fixture, open its World tab), so the Windows dimension does not
   rest on package tests plus a compile-only job.
4. **P2 — Per-journey scale and resource budgets.** Publish thresholds for upload, browser listing,
   and native map tile loading, and add a recurring job that fails on budget regressions and asserts
   cancellation paths outside the feature suites.
5. **P2 — Upgrade rehearsal deployment modes.** Add the compose controller+node profile to the weekly
   upgrade rehearsal so packaging and deployment modes are exercised together.
6. **P3 — Matrix freshness check (implemented 2026-12-10).** `scripts/check_acceptance_matrix.py`
   fails when a cited workflow/test path in this file no longer exists and reports cited line
   ranges past EOF; `scripts/test_acceptance_matrix.py` covers the real matrix plus a missing-path
   fixture. Evidence: the release-tools job in `.github/workflows/ci.yml` runs
   `python3 -m unittest scripts.test_acceptance_matrix`.

## Refresh log

| Date | Head | Change |
| --- | --- | --- |
| 2026-12-09 | `d7a8d8b8d` | Initial matrix; six backed, three partial, prioritized backlog added. |
| 2026-12-10 | `33c31f96c` | Added the matrix freshness lint (`scripts/check_acceptance_matrix.py`) and fixture tests (`scripts/test_acceptance_matrix.py`), wired into the release-tools CI job; backlog item 6 marked implemented. Dimension rows and statuses unchanged. |
| 2026-12-10 | `bf61582e` | Re-read every citation at this head. Corrected the Chromium, denial-step, a11y-loop and knowledge line anchors; named the `build-and-push`/`channel-transaction` jobs and the real publication gate; named the rollback tests; reclassified CPU/deployment/node-VM as design-target/UNPROVEN; added the OSS-441 World View five-state harness and the no-UAC pwsh guards as evidence; kept the Windows clean-profile workflow marked dispatch-only. |
| 2026-12-10 | `3391c1aae` | Row 2 credits the two-architecture Nightly image build, native release builds with a `--version` smoke and the weekly amd64 upgrade rehearsal. This reverses the parity pass reclassification to UNPROVEN because recurring builds were found to exist at `bf61582e`; recurring image execution across architecture and deployment combinations remains open. |
