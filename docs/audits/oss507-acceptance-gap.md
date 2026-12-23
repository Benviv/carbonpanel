# OSS-507 acceptance gap — scheduling of task, backup and player settings

**Audited head:** `26c43bab9802563923470bd019e4bac05738d8aa` (`deps(web): bump monaco-editor to ^0.58.0 (#918)`)
**Checkout:** `C:/carbonpanel-wt/oss507-acceptance-gap`
**Date:** 2026-12-09
**Mode:** read-only acceptance audit. No product code or test was modified.
**Working tree before this document:** clean (`git status --porcelain` empty).

> **Supersession note (added 2026-12-09 during review, corrected 2026-12-23 against
> `c14aae5f0`):** this audit pins `26c43bab9`.
> `main` has since gained `3c8074620` (#923 restore gating and restore audit),
> `efa8ca811` (#924 task server authorization and `task.*` audit) and `83addcd46`
> (#925 task authorization tests). C3, the restore half of C4/C7 and the single next slice
> are therefore implemented on `main` in part:
>
> - **C3.** `TaskService` authorizes update, delete, toggle, trigger and cancel on the owning
>   server. The interceptor still runs first and compares a server-scoped grant with the
>   record id (section 1.5), so that grant alone does not reach the service check.
> - **C4, restore half.** `RestoreBackup` refuses when the open batch holds staged config or
>   runtime work, and when a task execution is running. The batch check covers those two
>   kinds of work only.
> - **C7, restore half.** A successful restore writes a `backup.restore` row, and a refusal
>   that `RestoreBackup` records through `auditRestore` writes a `backup.restore.refused` row
>   with a reason. Both are best-effort. Not every refusal is recorded this way: the others,
>   and failed restores, return without an audit row.
> - **Single next slice.** Beyond the limits above, the confirmation identity is not
>   implemented: `RestoreBackupRequest` still carries only the backup `id`.
>
> `task.*` audit rows now exist as well. The other gaps below still apply. Read this document
> as the state at `26c43bab9`, not as current state.

Scope audited is the post-OSS-504 remainder named by OSS-507: task definitions, backup
policies, and eligible Player settings, separated from immediate moderation, job execution
and destructive restore. This is not a re-review of the config/runtime staging delivered by
OSS-504; that path is used only as the baseline contract.

---

## 1. Inventory of scheduling classification and write paths

Classification labels used below:

- **Definition edit** — durable desired state that a person edits; may be scheduled.
- **Policy** — durable desired state consumed by a later job; belongs to the job definition.
- **Immediate** — an imperative action against a live server/record; the value acted on is
  observed, not a durable desired state.
- **Read-only** — no mutation.

### 1.1 Server settings baseline (OSS-504 contract reused by OSS-507)

| Concern | Classification | Evidence |
| --- | --- | --- |
| Staged Configuration save | Definition edit, scheduled | `internal/rpc/services/config.go:143-158` (`stageServerConfig`), `:452-490`; window parse `:505-520` |
| Immediate Configuration save | Immediate; requires a confirmed stop and may recreate | `internal/rpc/services/config.go:161-166`, gate `:234-272` |
| Batch window retarget | Definition edit (schedule only, no value) | `internal/rpc/services/config.go:418-450` |
| One open batch + revision fence | Stale-editor protection for the reviewed batch | `internal/db/staged_config.go:178-199`, `checkReviewedBatch` `:204-221` |
| Runtime patch allow-list (`name`, `mc_version`, `mod_loader`, `loader_version`, `docker_image`, `memory`) | Definition edit, scheduled; everything else refused | `internal/db/models.go:595-612`; `internal/db/staged_runtime.go:99-133` (`unknown runtime field`, `:129`) |
| Apply ordering and revalidation | Config rows then runtime rows, conflict rechecks, compensating rollback | `internal/staging/apply.go:133-152` (`StagedConfigConflict`, `stagedRuntimeConflict`), `:189-230`, `undoApply` |
| Audit linkage for staged changes | **Explicitly still missing** | `internal/db/models.go:568-574`: “Remaining work: … RBAC-gated approvals, and audit linkage.” No `activity.*` call exists in `internal/staging/*.go` |

### 1.2 Tasks — the definition is already its own schedule

| Surface | Classification | Write path / guard anchors |
| --- | --- | --- |
| `CreateTask` | Definition edit | `internal/rpc/services/task.go:284`; schedule validation in `proto/carbonpanel/v1/task.proto:209-245` |
| `UpdateTask` | Definition edit, last-write-wins | `internal/rpc/services/task.go:407-534`; loads row `:410`, overwrites supplied fields `:415-492`, recalculates `next_run` `:516-521`, saves whole row `:524`. Request has no expected revision: `proto/carbonpanel/v1/task.proto:247-267` |
| `DeleteTask` | Definition edit; no running-execution guard | `internal/rpc/services/task.go:537-551` |
| `ToggleTask` | Definition edit; recalculates next run | `internal/rpc/services/task.go:554-567` |
| `TriggerTask` | **Job execution (immediate)**, not a definition edit | service `internal/rpc/services/task.go:581-597`; scheduler `internal/scheduler/scheduler.go:581-602`; synchronous, returns only after the run finishes |
| `CancelExecution` | Immediate control of an execution | `internal/rpc/services/task.go:652-666`; scheduler `internal/scheduler/scheduler.go:906-939` |
| Scheduler dispatch, retries, chains | Immediate execution of the saved definition | `internal/scheduler/scheduler.go:668-905` (`runTaskType` `:881`), chain cap `:665-666` |
| Read paths (`ListTasks`, `GetTask`, execution lists, scheduler status) | Read-only | mapping `internal/rbac/mapping.go:251-262` |

Model, including `config`, retention-relevant backup fields, chain fields and `next_run`:
`internal/db/models.go:752-792`.

Task definition edits are deliberately **not** batch items: the row already carries cron,
interval, once or event scheduling, so a delayed restart/time/idle window would duplicate or
misrepresent the task's own schedule (`docs/plans/oss507-policy-schedule-adapters.md:84`).

### 1.3 Backups — policy belongs to the task; data operations are immediate

| Surface | Classification | Evidence |
| --- | --- | --- |
| Backup policy (`backup_name`, paths, compression, `retention_days`, `max_backups`, `min_backups`, excludes, `stop_for_backup`) | **Policy**, stored in `ScheduledTask.Config` | `internal/scheduler/backup.go:36-41`; enforced by the runner `:345`, `pruneServerBackups` `:503-613`, `pruneBackups` `:621-674` |
| Policy field smuggled into the typed runtime batch | Refused before a batch is created or joined | `internal/db/staged_runtime.go:99-133`; tests `internal/db/backup_policy_boundary_test.go:18`, `:35`, `:76` |
| `CreateBackup` | Immediate data operation (manual form of the backup runner) | `internal/rpc/services/backup.go:270-304` |
| `DeleteBackup` | **Destructive immediate**; refuses locked and `restoring` records | `internal/rpc/services/backup.go:215-247` (guards `:225-230`) |
| `SetBackupLocked` | Immediate record flag | `internal/rpc/services/backup.go:249-268` |
| `RestoreBackup` | **Destructive immediate**, journaled world swap | `internal/rpc/services/backup.go:306-403`; marks `restoring` `:405-407`; `restoreBackupNow` `:503-631` |
| Restore crash reconciliation | Startup recovery, one audit row per settled row | `internal/rpc/services/backup_restore_reconcile.go:36-101`; wired at `internal/rpc/server.go:439` |

Restore guards that do exist: per-server in-memory restore exclusion
(`internal/rpc/services/backup.go:349-358`), the server operation journal
(`operation.RunJournaled` `:369`), refusal while a World Library binding owns a level
(`:372-389`), and the `restoring` status itself. Restore does **not** consult an open staged
batch, a running task execution, or any reviewed revision; its requests carry only a record
id (`proto/carbonpanel/v1/backup.proto:53-77`).

### 1.4 Players — no panel-owned policy row; only server.properties keys are settings

- `PlayerAccessState` is an observed snapshot, explicitly not a source of truth:
  `internal/db/player.go:68-82`.
- All `PlayerService` mutations are immediate. The journal and the audit row are separate
  records, written at different times (`internal/rpc/services/player.go`):
  - **Journal, before the external call.** Kick `:1422`, ban `:1434`, pardon `:1446`,
    op/deop `:1458` and allowlist `:1488` record their intent through `runAction`
    (`:1360-1420`, journal row `:1368`), and bulk `:1658` records its own (`:1671`). Undo
    `:1778` adds no row; it claims the undo token on the original one (`:1790`). Skin
    refresh `:1185` is not journaled.
  - **Audit, after the call returns, best-effort.** `auditPlayer` (`:1299-1320`) logs a
    failed write and does not fail the action. `runAction` audits a call that succeeds or
    fails (`:1402`, `:1413`), and bulk writes one row for the whole request (`:1768`). Undo
    is audited only on success (`:1841-1846`), and skin refresh only on success and when the
    request names a server (`:1186-1198`).
  - **A journal row can exist without an audit row.** Examples are a failed audit write, a
    panel stop during the external call, and `runAction` or bulk returning before that call
    because `actionContext` (`:1323-1356`) cannot resolve the server, identity or source
    (`:1382-1385`, `:1700-1703`).
- The only eligible “Player settings” are the Configuration keys owned by `ServerConfig`
  (`ops`, `opsFile`, `enableWhitelist`, `whitelist`, `whitelistFile`,
  `enforceWhitelist`): `internal/db/models.go:282-294`. They are staged through the normal
  Config path (`config.go:452-490`) and are therefore *config* edits, not `PlayerService`
  mutations.
- Permissions for PlayerService are correctly server-scoped for every procedure
  (`internal/rbac/mapping.go:331-347`); tests `internal/rbac/mapping_players_test.go:34-95`.

### 1.5 Permission enforcement paths that matter for this ticket

- Records-by-id procedures use the record id as the RBAC object; a per-server grant cannot
  match it. This is documented in `internal/rbac/mapping_scope_test.go:67-110`.
- Backups compensate in the service layer: `authorizeServerBackup` resolves the owning
  server, fails closed without an enforcer, and falls back to subuser grants
  (`internal/rpc/services/backup.go:130-176`; tests `backup_authz_test.go`).
- Tasks do **not**: `TaskService` has no enforcer or service-layer owner check (no
  `Enforce` reference in `internal/rpc/services/task.go`), while `UpdateTask`, `DeleteTask`,
  `ToggleTask`, `TriggerTask` and `CancelExecution` all use `ObjectIDField: "id"`
  (`internal/rbac/mapping.go:254-261`). The interceptor's subuser fallback only runs for
  `server_id` (`internal/rpc/auth_interceptor.go:72-79`). A server-scoped subuser can
  `CreateTask` (`server_id` `mapping.go:253`) but cannot edit, delete, toggle, trigger or
  cancel it; only a global `*` grant passes. `mapping_scope_test.go:72-75` documents the
  fail-closed limitation and names `BackupService.authorizeServerBackup` as the
  service-layer precedent for server-scoped procedures; the gap is that `TaskService`
  was never given the same service-layer treatment.

---

## 2. Jira criterion-by-criterion result

| # | Criterion | Result | Evidence (existing test/fixture) or missing proof |
| --- | --- | --- | --- |
| C1 | Scope the remaining surfaces after OSS-504 and classify them | **PASS** (documented) | `docs/plans/oss507-policy-schedule-adapters.md:80-128` (Tasks/Backups/Players “No” batch join, with reasons); `docs/research/schedulable-operations-matrix.md:203-213` and its I/S/R legend. Code enforcement of the backup-policy boundary: `TestTypedRuntimeContractRefusesBackupPolicyFields`, `TestBackupPolicyEditStaysImmediateAndOutsideTheBatch`, `TestBackupPolicyCannotJoinAnExistingTypedRuntimeBatch` (`internal/db/backup_policy_boundary_test.go:18,35,76`). No user-facing eligibility copy exists in `server-backups.svelte` / `server-players.svelte` / `server-tasks.svelte`. |
| C2 | Distinguish edits from immediate moderation, job execution and destructive restore | **PASS** | Player: journaled/audited immediate actions with server-scoped permissions (`player.go:1360-1420`; `TestKickIsAuditedAndIdempotent`, `TestKickHasNoUndoToken`, `TestBulkReplayDoesNotReapplyMutations`). Backup policy vs manual ops: `backup_policy_boundary_test.go:35`. Task edit vs run: separate RPCs (`task.go:407` vs `:581`), though both use `tasks:update`. Restore is separated as its own destructive journaled op (`backup.go:306-403`). |
| C3 | Verify permissions | **GAP** | Backups pass: `TestBackupAuthorizationIsScopedToOwningServer` (+ own-server control), `TestBackupAuthorizationFailsClosedWithoutEnforcer`, `TestBackupAuthorizationRequiresAuthenticatedUser`. Players pass: `internal/rbac/mapping_players_test.go:34-95`. Tasks fail: record-id procedures have no service-layer authorization and the interceptor does not apply subuser fallback for `id` objects (`mapping_scope_test.go:67-110`; `auth_interceptor.go:72-79`). Missing tests: `TestUpdateTaskAllowsServerScopedSubuser`, `TestUpdateTaskDeniesOtherServerSubuser`, `TestCancelExecutionChecksOwningServer`. |
| C4 | Verify dependency ordering | **GAP** | Inside a batch it is correct: config before runtime with conflict rechecks (`internal/staging/apply.go:133-152`), compensation on failure (`:189-230`), proven by `TestApplyRollsBackWhenPublishFails`, `TestApplyStopsBeforeRestartWhenConfigMoved`, `TestStageModpackWaitsForTheWindowAndJoinsConfig`. But `RestoreBackup` ignores open staged batches and running task executions (`backup.go:306-403` has no batch/execution check), so a destructive restore can interleave with a pending config/runtime apply or a live command task. Missing tests: `TestRestoreRefusedWhileOpenBatchExists`, `TestRestoreRefusedWhileTaskExecutionRunning`. |
| C5 | Verify stale editors | **GAP** | Config has batch id + revision fencing (`staged_config.go:204-221`) plus item-level conflict checks; runtime has base-payload conflict checks (`apply.go:152`). Tasks and backups have none: `UpdateTask` overwrites from the current row with no expected revision (`task.go:407-524`; `task.proto:247-267`), and backup delete/restore/lock accept only a record id (`backup.proto:53-77`). Players use request-id idempotency, not a concurrency revision (`internal/db/player.go:484-527`). Missing tests: `TestUpdateTaskRejectsStaleEditor`, `TestRestoreRejectsStaleRecordIdentity`. |
| C6 | Verify cancellation | **GAP** | Task cancellation exists and is unit-tested: `TestScheduler_CancelExecution_OrphanedInStore`, `TestTriggerTask_AlreadyRunning`, `TestTriggerTask_RejectsWhenDatabaseRecordsRunningExecution`; it cancels in-memory or settles an orphan row (`scheduler.go:906-939`). But `TriggerTask` is synchronous and returns the execution id only after completion (`task.go:581-596`), and no web component calls `cancelExecution` (grep over `web/carbon-panel/src`), so an operator has no cancellation surface while a run is in flight. Restore has no cancel RPC at all (`backup.proto:63-65`). Missing tests: web `cancels a running task from execution history`; `TestRestoreCancelStopsBeforeWorldSwap`. |
| C7 | Verify audit | **GAP** | Player moderation is audited after the external call, best-effort (`player.go:1299-1320`, `:1393-1413`; `TestKickIsAuditedAndIdempotent`, `TestUndoAuditSurvivesClientCancellationAfterMutation`). Interrupted restore is audited (`backup_restore_reconcile.go:85-95`; `backup_restore_reconcile_test.go:181`). Everything else in scope has no event: the activity vocabulary has no `task.*` or `backup.create/delete/restore` entries (`internal/activity/activity.go:20-107`), `task.go` and `backup.go` contain no `writeAudit`/`activity.*` calls, and staged config audit is an explicit TODO (`internal/db/models.go:573-574`). Missing tests: `TestTaskDefinitionMutationsWriteAuditRows`, `TestBackupLifecycleMutationsWriteAuditRows`, `TestStagedConfigApplyWritesAuditRow`. |
| C8 | Verify restart recovery | **GAP** | Tasks: startup `FailOrphanedTaskExecutions` (`scheduler.go:340-344`; `TestScheduler_StartRecoversOrphanedExecutions`). Restore: startup reconcile (`server.go:439`; tests at `backup_restore_reconcile_test.go:29,112,152`), deliberately leaving rows whose journal still owns the world lock. Batches: staged publication recovery (`scheduler.go:345-358`). Players: no reconciliation for a journal row left `prepared`/`executing`; `BeginPlayerAction` then returns `ErrPlayerActionInProgress` forever (`internal/db/player.go:498-500`), and no startup scan exists. Missing tests: `TestStuckPreparedPlayerActionIsReconciledOnStartup`, `TestFailedPlayerActionRemainsUndoableWhenPriorValueExists`. |
| C9 | Make immediate-only and read-only exclusions explicit | **PASS** (documentation) | `docs/research/schedulable-operations-matrix.md:51-66` defines I/S/R; `:203-213` marks task mutation/trigger/cancel/read rows; `docs/plans/oss507-policy-schedule-adapters.md:80-128` states Tasks/Backups/Players cannot join the batch and why. Gap note: the exclusion is not surfaced in the product UI, and the matrix contains pre-OSS-504 statements (e.g. manual-trigger is labelled S) that should be refreshed when the contract changes. |

---

## 3. Focused tests run (local, head `26c43bab9`)

All runs used the checkout as working directory. No Docker/VM fixture was started and no
hosted CI was awaited.

| # | Command | Result |
| --- | --- | --- |
| 1 | `go test ./internal/db -run "TestBackupPolicy|TestStageServerConfigUpdateSharesOneWindow|TestStageServerConfigUpdateOverlappingKeys|TestStageServerConfigUpdateAlreadyStagedValueIsIdempotent" -count=1` | PASS, `ok ... 0.696s` |
| 2 | `go test ./internal/db -run "TestTypedRuntimeContractRefusesBackupPolicyFields" -count=1 -v` | PASS (0.06s) |
| 3 | `go test ./internal/rbac -count=1` | PASS, `ok ... 0.809s` |
| 4 | `go test ./internal/rpc/services -run "TestTaskService_|TestBackupAuthorization|TestKickIsAuditedAndIdempotent|TestKickHasNoUndoToken|TestUndoAuditSurvivesClientCancellationAfterMutation|TestBulkReplayDoesNotReapplyMutations|TestNoSelfElevation" -count=1` | PASS, `ok ... 1.294s` |
| 5 | `go test ./internal/scheduler -run "TestTriggerTask_|TestScheduler_CancelExecution_OrphanedInStore|TestScheduler_StartRecoversOrphanedExecutions|TestBackupRefusesWhileRestoreOrWakeOwnsTheServer|TestBackupRestartIsGated|TestScheduledBackupRestartPreservesRoutingClaim" -count=1` | PASS, `ok ... 4.252s` |
| 6 | `go test ./internal/staging -run "TestApplyStopsBeforeRestartWhenConfigMoved|TestStageModpackWaitsForTheWindowAndJoinsConfig|TestApplyRollsBackWhenPublishFails" -count=1 -v` | PASS, `ok ... 0.725s` |

Verbose confirmation of the named subtests: `TestBackupPolicyEditStaysImmediateAndOutsideTheBatch`,
`TestBackupPolicyCannotJoinAnExistingTypedRuntimeBatch`,
`TestBackupAuthorizationIsScopedToOwningServer` (including the three cross-server denial
subtests and the own-server positive control), `TestBackupAuthorizationFailsClosedWithoutEnforcer`,
`TestBackupAuthorizationRequiresAuthenticatedUser`, `TestTaskService_CreateTask_*`,
`TestTaskService_UpdateTask_CronValidation`, `TestTaskService_TriggerTask_MissingMapsToNotFound`,
`TestTriggerTask_MissingTask`, `TestTriggerTask_AlreadyRunning`,
`TestTriggerTask_RejectsWhenDatabaseRecordsRunningExecution`,
`TestScheduler_CancelExecution_OrphanedInStore`, `TestScheduler_StartRecoversOrphanedExecutions`,
`TestBackupRestartIsGated`, `TestBackupRefusesWhileRestoreOrWakeOwnsTheServer`.

No web test was run: the component suites that mention scheduling
(`scheduling-ui.contract.test.ts`, `scheduling-flow.dom.test.ts`,
`schedule-stage-identity.test.ts`) cover the config/batch surfaces only, and no suite covers
task, backup or player settings.

---

## 4. Minimum runtime-backed fixture matrix still needed

Ordered by risk. Costs are approximate wall-clock for one operator on the existing
Docker-capable fixture, including setup and evidence capture.

| Risk | Scenario | Surface | Expected observation | Cost |
| --- | --- | --- | --- | --- |
| 1 | Open batch exists (staged config or runtime item), then `RestoreBackup` | Backup restore vs batch | Restore is refused before any stop/swap, or is ordered after the batch; no half-applied batch and no lost staged item | 45–60 min |
| 2 | Kill the panel during the world-swap phase of a restore, restart | Restore recovery | Row becomes `failed` only when no active `restore` journal row exists; exactly one `backup.restore.interrupted` audit row; world lock retained when the journal still owns it | 45–60 min |
| 3 | Running command/backup task, then `RestoreBackup`; and task edit from a stale editor while the task runs | Restore vs execution; task stale editor | Restore refuses or the running task is settled first; stale task save is rejected (or explicitly last-write-wins) and audited | 35–45 min |
| 4 | Server-scoped subuser edits/deletes/triggers a task they own, and one owned by another server | Task permissions | Own task edit/trigger succeeds; foreign task is denied; no global grant required | 30–40 min |
| 5 | Change `retention_days`/`max_backups` through the task editor with a server active and a batch open | Backup policy | Only the task row changes; no batch/staged row, no prune and no restart; next backup run applies the new policy | 30 min |
| 6 | Start a long task run, then cancel it from the UI/history while it is in flight | Task cancellation | Execution reaches `cancelled`; no restart; polling shows the terminal state and the task is immediately runnable again | 25–35 min |
| 7 | Set `ops`/`enableWhitelist` in Configuration, stage for next restart, restart once | Eligible Player setting (config) | Values persist, regenerate the ops/whitelist files, and the batch closes with no leftover items | 30 min |
| 8 | Kill the panel during a slow player adapter call, restart, retry the same request id | Player journal recovery | Stuck `prepared`/`executing` row is reconciled or clearly surfaced; retry is not permanently blocked; audit shows one outcome per attempt | 40 min |
| 9 | Browse Activity, Players reads and task execution history | Read-only exclusions | No schedule/apply affordance is offered on read-only surfaces | 10 min |

---

## 5. Verdict

**Ready for acceptance review**

- Classification and rationale for the three surfaces, including the backup-policy refusal
  and the config-level Player settings distinction (`docs/plans/oss507-policy-schedule-adapters.md`,
  `docs/research/schedulable-operations-matrix.md`, plus the passing boundary tests).
- Player moderation contract: server-scoped permissions, journal/idempotency, audit and
  single-use undo.
- Batch dependency ordering, stale-config fencing and compensation on the config/runtime path
  that OSS-504 delivered.
- Task cancellation and orphan-execution recovery at the unit level; restore crash
  reconciliation for rows with no active journal.

**Remains unqualified**

- Task definition mutations: server-scoped subuser authorization is missing at the service
  layer, no audit rows are written, and there is no stale-editor fence. This is the largest
  cluster of unmet criteria (C3, C5, C7).
- Destructive restore: not ordered against open batches or running tasks, has no
  confirmation/revision identity, no cancellation, and only crash recovery is audited (C4, C6, C7).
- Player journal recovery: a crash between `prepared` and completion can block the request id
  permanently (C8).
- No runtime-backed evidence exists for any of the nine scenarios above; only unit/component
  tests were run.

**Single next slice**

Gate destructive restore: resolve the owning server, refuse when an open batch or a running
task execution exists, require an explicit confirmation identity on the request, and write one
audit row for refused and accepted restores (plus the two missing admission tests). This closes
the highest-risk ordering hole and the most damaging audit gap before the broader task
definition contract is addressed.

---

## 6. Explicit exclusions

- **Immediate-only, not schedulable:** task `TriggerTask`; backup `CreateBackup`,
  `DeleteBackup`, `SetBackupLocked`, `RestoreBackup`; every `PlayerService` mutation
  (kick/ban/pardon/op-deop/allowlist/bulk/undo/skin refresh).
- **Read-only, never scheduled:** task list/get/execution-history/scheduler-status; backup
  list; player lookup/list/sessions/access/history/capabilities/skin/deep data; Activity.
- **Out of batch by design:** task definition edits (the row already carries its own
  schedule), backup policy edits (they belong to the backup task definition), and Player
  access decisions (observed state, not panel-owned desired state).
- **In scope for scheduling only as Configuration:** `ops`, `opsFile`, `enableWhitelist`,
  `whitelist`, `whitelistFile`, `enforceWhitelist` in `ServerConfig`.

**Document path:** `C:/carbonpanel-wt/oss507-acceptance-gap/OSS507-ACCEPTANCE-GAP.md`
**Head at audit:** `26c43bab9802563923470bd019e4bac05738d8aa`
