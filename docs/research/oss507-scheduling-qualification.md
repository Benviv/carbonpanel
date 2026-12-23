# OSS-507 — Qualifying task, backup and player surfaces for scheduling

**Status:** research / qualification note. No code, proto or generated-file changes.
**Base:** `main` @ `dfc1dcf8c227531ecbcfb9d9846e4fc7764e56ea`.
**Scope:** decide which task-definition, backup-policy and Player settings mutations belong in the
staged-batch scheduler introduced by OSS-506/508/511, and which must stay immediate.
**Method:** read-only inspection of the current tree. Every claim below is anchored to a file and
line that was read; claims carried over from the OSS-504 inventory are labelled as such.

> Naming note: `docs/research/schedulable-operations-matrix.md` uses "OSS-507" for a different
> follow-up ("Attribute and audit scheduled operations"). This note uses OSS-507 as the current
> Jira title, "Qualify scheduling for eligible task, backup and player settings". Do not merge the
> two scopes.

## 1. Verdict

| Family | Schedulable through the batch? | Why |
| --- | --- | --- |
| Scheduled-task **execution** | Already is — through `ScheduledTask`, not through the batch | `internal/scheduler/scheduler.go:462` claims due rows; execution is a job, not a settings edit. |
| Task **definitions** (create/update/delete/toggle/trigger) | No | A task is the schedule. Deferring its definition creates a second ordering layer and the row has no revision to fence a delayed editor (`internal/rpc/services/task.go:407-526`). |
| Backup **policy** (`paths`/retention/min/max/stop) | No | Policy lives inside `ScheduledTask.Config` JSON and is parsed only when the backup runs (`internal/scheduler/backup.go:78-91`); the DB boundary test explicitly refuses it from the runtime batch (`internal/db/backup_policy_boundary_test.go:18-117`). |
| Backup **actions** (create now / restore / delete / lock) | No | Imperative, server-state or archive-state changes; restore is destructive and already has its own journal (`internal/rpc/services/backup.go:267-303`, `:306-399`). |
| Player **reads** | No | Read-only; a delayed read has no consumer. |
| Player **moderation** (kick/ban/pardon/op/whitelist/bulk/undo/skin) | No | Immediate RCON/moderation effects with no durable desired state; replay after restart changes semantics (`internal/rpc/services/player.go:1422-1500`, `:1658-1696`). |

**Recommendation:** do not add `task`, `backup-policy` or `player` kinds to
`ServerUpdateBatch`. The batch already covers the settings surfaces where "stage, then publish on a
window" is truthful. Qualification work should instead harden edit/execution safety (section 5),
and the exclusions in section 4 should be made explicit in code comments, tests and UI copy.

---

## 2. Existing schedule/staging capability map

### 2.1 One open batch, one window, one publisher

- A server has at most one open batch: `ServerUpdateBatch` carries `server_id`, nullable unique
  `open_key`, `window`, `apply_at`, `idle_minutes`, `status`, `revision` and timestamps
  (`internal/db/models.go:660-677`; `open_key` unique index at `:663`). Windows are
  `next_restart`, `at_time`, `idle` (`internal/db/models.go:541-547`).
- Admission is a transaction-local check after the first write: `ensureOpenBatch`
  (`internal/db/staged_content.go:459-476`) plus `requireBatchAdmission`
  (`internal/db/staged_content.go:480-491`). It refuses while an `apply-batch` or
  `discard-update-batch` operation is active on the server:
  `"the batch is being published or discarded; retry after it finishes"`.
- Rows are fenced to a batch *and* a revision: `contentStageFence{batchID, revision}`
  (`internal/rpc/services/stage_content.go:35-40`), checked in `stageContentReaderExpectingRevision`
  (`:101-147`). A changed batch means the staged bytes are discarded and the caller must re-review.
- Window selection runs before publication: `Decide` (`internal/staging/window.go:33-74`) makes a
  batch due on its `apply_at`, or after `idle_minutes` of zero players. An unknown player provider
  never starts an idle window, and a player joining clears the idle clock (`:47-73`). `PlanFor`
  (`internal/staging/window.go:77-93`) chooses save/restart/recreate/start-after from the server
  status. Per-surface window validation lives in the RPC layer: config
  (`internal/rpc/services/config.go:505-523`), runtime (`internal/rpc/services/server.go:2762-2776`)
  and routing (`internal/db/staged_routing.go:216-222`).
- Publication: `Sweep` (`internal/staging/apply.go:49-51`) → `sweep` (`:62-108`) →
  `applyBatch` (`:117`) → journaled `apply-batch` through `operation.RunJournaledOutcome`
  (`:128`) → content `commitFiles` (`:170`) → `ApplyStagedConfigChange` / runtime / routing
  (`:191-229`) → `PlanFor` + `publish` (`:230-255`) → `CloseUpdateBatch` (`:262`). Interrupted
  publications reconcile through `RecoverInterruptedPublications`
  (`internal/staging/recovery.go:51`), called from `Scheduler.Start`
  (`internal/scheduler/scheduler.go:349`); interrupted generic operations recover at boot in
  `cmd/carbon-panel/main.go:324` and discards at `:415`.
- Scheduled publication is a batch-window capability only: `UpdateOpenBatchWindow`
  (`internal/db/staged_content.go:645-697`) refuses to change the window while a legacy
  independently scheduled config row exists (`:672-678`), and refuses a non-`next_restart` window
  when runtime rows are pending (`:679-687`); `setBatchWindow` increments the revision
  (`:601-643`); a legacy `on_restart`/`scheduled` row normalises to `next_restart` (`:579-598`).

### 2.2 Which settings surfaces already stage

| Surface | Entry point | Staged payload | Windows accepted | Notes |
| --- | --- | --- | --- | --- |
| Runtime patch / "Server Settings" (OSS-511) | `internal/rpc/services/server.go:2664-2702`; DB write `internal/db/staged_runtime.go:987` | name, MC version, mod loader, loader pin, Docker image, memory (`internal/db/models.go:596-601`) | `next_restart` only (`server.go:2762-2776`); `at_time`/`idle` → `ErrRuntimeWindowUnsupported` | Applying claims the row (`staged_runtime.go:991-1001`), compares the live base (`:1027`) and persists only the staged columns (`:1041-1061`). Revert-to-staged at `:1241`. |
| Server config / server.properties | `internal/rpc/services/config.go:153-159` → `stageServerConfig` (`:452-489`); `internal/db/staged_config.go:154-176` | ordered diff of flat JSON (`internal/db/staged_config.go:48-107`) stored as config entries | `next_restart`, `at_time`, `idle` via `configStageWindow` (`config.go:505-523`) | Any other field is immediate: `UpdateServerConfig` confirms the server is stopped (`config.go:164-206`, `confirmStoppedForImmediateConfig` at `:239`). |
| Routing (OSS-508) | `internal/rpc/services/proxy.go:725-798`; `internal/db/staged_routing.go:199-215` | hostname, listener id (`staged_routing.go:161-197`) | `next_restart` only (`staged_routing.go:216-222`, `ErrRoutingWindowUnsupported` at `:24`) | Pre-checks listener/port/host conflicts (`:161-197`); apply claims and publishes at `:371`; stale claim → `:126`. |
| World/content (OSS-506) | `internal/rpc/services/stage_content.go:101-151`; `internal/rpc/services/datapack.go:333-341`; `internal/db/staged_content.go:40` | content rows (kind mod/datapack/file/modpack/module, `internal/db/models.go:685-700`) upserted into the open batch (`staged_content.go:256-322`) | the stage helper takes **no window**; rows join the batch's window. Window edits go through `UpdateOpenBatchWindow` (`staged_content.go:645-697`), which refuses while a legacy scheduled config row exists | Reader streams bytes into `.carbon-panel/staged`, writes the row second, and removes partial bytes on failure (`stage_content.go:116-145`). Files are copied by `commitFiles` inside `applyBatch` (`internal/staging/apply.go:170`) and the batch is closed at `:262`. |
| World bind | `internal/worldlib` binding path; note recorded in `docs/research/oss506-content-schedule-adapters.md:46-47`, `:83-97` | none | none | The binder "publishes immediately"; a delayed bind re-applies a world level and is not a truthful window. Out of the batch by design. |

**Server Settings is split, not wholesale.** Only the six runtime fields above defer to the next
restart. Ports, visibility, max players, Docker overrides and other server fields remain the
immediate stop-confirmed path in `UpdateServerConfig` (`config.go:164-206`). A player-related key in
`server.properties` is therefore a *config* surface, not a `PlayerService` mutation.

### 2.3 Where admission, claim and publication live

- Admission: store layer (`internal/db/staged_content.go:480`), re-entered by each stager.
- Review fence: `checkReviewedBatch` (`internal/db/staged_runtime.go:410`), reused by config
  (`staged_config.go:204`) and content (`staged_content.go:61-104`, with the revision fence from the
  `contentStageFence`); routing folds the check into `routingBaseStillMatches`
  (`staged_routing.go:126`).
- Claim / apply: `ApplyStagedConfigChange` (`staged_config.go:644`),
  `ApplyStagedRuntimeChange` (`staged_runtime.go:987`), `ApplyStagedRoutingChange`
  (`staged_routing.go:371`), and the generic `applyBatch`.
- Publication window and recovery: `internal/staging/window.go`, `internal/staging/apply.go`,
  `internal/staging/recovery.go:51`, driven by `Scheduler.Start`
  (`internal/scheduler/scheduler.go:349`).
- UI surfaces agree with this model: `ScheduleChangesDialog.svelte:72` defaults to
  `next_restart` and `:133` records that a runtime batch can only start on next restart;
  `staged-config-view.svelte:133-134` distinguishes cron rollout from next-restart; the shared
  batch store loads via `GetUpdateBatch` (`stores/scheduled-batch.ts:24-37`, `:79`).

### 2.4 What has no batch today

Tasks (`internal/rpc/services/task.go`), backups (`internal/rpc/services/backup.go`) and players
(`internal/rpc/services/player.go`) never call `ensureOpenBatch`, `requireBatchAdmission` or
`applyBatch`. Nothing in those files references `ServerUpdateBatch`; their writes go straight to
`ScheduledTask` / `BackupRecord` / RCON + `PlayerAction`. That is the gap this ticket qualifies — and
the finding is that it should stay a gap.

---

## 3. Qualification matrix

Legend — **Kind:** `edit` (configuration), `mod` (immediate moderation), `job` (execution),
`dest` (destructive). **Eligible:** can this surface be deferred by `ServerUpdateBatch`?
**Restart/live:** does the effect require a restart or act on the live server?

### 3.1 (a) Task definitions and scheduled execution

| Surface | Kind | Scheduler-eligible? | Current gate | Required preflight | Restart or live | Stale-editor / revision | Audit | Cancellation | Recovery | Exclusion reason |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `CreateTask` (any type) | edit | No | `tasks/create` on `server_id` (`internal/rbac/mapping.go:251-257`); schedule validation `internal/rpc/services/task.go:298-323` | One schedule type (cron/interval/once/event) with its required field; valid cron; event triggers; webhook/modpack payload; chain parent exists on same server (`task.go:670-720`); `RequireOnline` forced true for `command` (`:359`) | Live (row becomes due) | None — creation is the first write; no revision exists | `ScheduledTask` row only; no activity event (OSS-504 inventory) | n/a (nothing running) | Startup fails orphaned executions (`internal/scheduler/scheduler.go:339-340`) | A task definition *is* the schedule; deferring it nests schedules and has no publish target. |
| `UpdateTask` | edit | No | `tasks/update` on task id (`mapping.go:254`) | Load current row, validate schedule/chain, recompute next run (`task.go:407-524`) | Live — next run uses the new row | **None.** Read-modify-write of every supplied field, then saves the whole row with no expected-version/updated-at check (`task.go:410-524`); last writer wins | `ScheduledTask` row; next-run change is visible | n/a | Same as create | A delayed edit would silently overwrite a newer edit and recompute `next_run` from stale data. |
| `DeleteTask` / `ToggleTask` | edit | No | `tasks/delete` / `tasks/update` (`mapping.go:255-256`) | Row exists; toggle flips `Status` (`task.go:537-579`) | Live | No revision; delete/toggle does not fence a running execution | Row removal/flip only | Separate `CancelExecution` (`task.go:652`) | Orphaned executions failed at startup | A delayed delete leaves a job that may run before the deferred delete lands; no revision to detect the change. |
| `TriggerTask` (manual) | job | No (immediate) | `tasks/update` on task id + `ErrTaskAlreadyRunning` on a live claim (`internal/scheduler/scheduler.go:589-594`, `:47`) | Server exists (`:676-680`); executor checks online/status (`:690-726`) | Live | Claimed row is the snapshot; manual run does not alter `next_run` | `TaskExecution` row; no actor | Caller context is threaded into the run (`scheduler.go:598-610`); `CancelExecution` at `:907` | Interrupted run is failed by `Scheduler.Start` (`:339-340`) | "Run it later" is just a task schedule; the manual trigger means now, and its caller owns cancellation. |
| Scheduled execution (due / chained) | job | **Yes — already** | Scheduler only; no per-run RBAC (`scheduler.go:462-530`) | Server exists; `RequireOnline` and status rules (`scheduler.go:676-726`); chain depth ≤ 4 (`:666`) | Live, except restart/start/stop (below) | Claim writes running state (`tryClaimTask` `:553-579`); update cannot cancel a claimed run | `TaskExecution` rows; no actor/activity event (OSS-504 inventory) | `CancelExecution` (`:907-936`) | Orphaned running rows are failed by `Scheduler.Start` (`:339-340`) | This is the scheduling mechanism. Everything else in this table is a definition or a manual action. |
| … type `command` | job | Yes | as execution | `RequireOnline` forced true even if the row says otherwise (`task.go:359-375`); RCON only | Live | as execution | as execution | as execution | as execution | Eligible; no settings mutation. |
| … type `backup` | job | Yes | as execution | Backup dir + server data path must be configured (`internal/scheduler/backup.go:107-121`); policy JSON parsed at run (`:78-91`) | Live (hot by default; `stop_for_backup` stops first) | as execution; policy is part of the claimed row | Backup record + execution row | as execution | as execution | Eligible as a job; the *policy* is not a schedulable edit (3.2). |
| … type `restart` / `start` / `stop` | job | Yes | as execution; dispatch in `runTaskType` (`internal/scheduler/scheduler.go:885-890`) | Server status/lifecycle; the restart task is independent of the staged batch (OSS-504 inventory) | Restart | as execution | Execution rows; no activity event | as execution | as execution | Eligible; this is a separate lifecycle job, not a batch publisher. |
| … type `script` / `webhook` / `modpack_update` | job | Yes | as execution; MCP's family allowlist excludes these three (`internal/mcp/family_server_descriptors.go:422-431`) | Script path/webhook URL/modpack payload validated at create (`task.go:326-341`); webhook needs no online server | Live (webhook may be offline) | as execution | as execution | as execution | as execution | Eligible as host/integration jobs; not settings surfaces. |
| … type `chunky_pregen` | job | Yes | as execution; MCP allows it (`family_server_descriptors.go:425`), web UI parity is an OSS-504 open item | Server online; generated RCON commands | Live | as execution | as execution | as execution | as execution | Eligible job; long-running, but resumability belongs to the executor, not the batch. |

### 3.2 (b) Backup policies and backup actions

Backup policy is **not** a table. `ScheduledTask.Config` is opaque JSON
(`internal/db/models.go:752-797`, `Config` at `:770`), parsed inside `executeBackupTask`
(`internal/scheduler/backup.go:78-91`). `CreateBackup` does not read a policy at all — it hardcodes
`Compress: true, RetentionDays: 7, MinBackups: 1` (`internal/rpc/services/backup.go:286-292`), so a
manual backup can produce a different retention outcome than a scheduled one. That is a correctness
question for the owner (section 6), not a scheduling feature.

MCP exposes create, delete and lock, but no restore (`internal/mcp/integration_tools.go:40-46`);
every exposed backup and player mutation is `ClassReview` with `confirm=true` (`:104-115`). The
confirm gate is a transport safety check, not a schedule/approval mechanism.

| Surface | Kind | Scheduler-eligible? | Current gate | Required preflight | Restart or live | Stale-editor / revision | Audit | Cancellation | Recovery | Exclusion reason |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Backup policy edit (retention days, min/max, `stop_for_backup`, `paths`) | edit | No | `tasks/update` on the owning task id (`mapping.go:254`) | None at edit time: JSON is opaque and only parsed at execution (`backup.go:78-91`). There is no semantic check of `retention_days`/min/max/`max_backups`: the pruner simply returns when both `retention_days <= 0` and `max_backups <= 0` (`backup.go:506-509`), and `min_backups` only floors the retention guard (`:545-554`) | Live (next run) | No revision on `ScheduledTask`; same last-write-wins as 3.1 | Task row only | n/a | Malformed JSON fails that run with `invalid backup config` (`backup.go:78-84`); impossible counts do not fail, they change pruning | `internal/db/backup_policy_boundary_test.go:18-117` pins the boundary: runtime contract rejects `retention_days`, no batch/staged row is created, and an existing runtime batch does not adopt the policy. A policy edit is a task edit. |
| Retention prune (part of a backup run) | job side effect | Yes, as part of task execution | Executor only | Parsed policy values (`backup.go:78-91`); backup records present | Live | Runs against the claimed row | Backup records + execution row | Stops with the task context / `CancelExecution` | Re-run is idempotent at the archive level | Not a separate surface; it is a step inside the backup job. Deferring it separately would split one job's semantics. |
| `CreateBackup` (manual "back up now") | job | No (immediate) | `backups/create` on server (`mapping.go:290`); runner configured (`backup.go:279-281`) | Server exists (`:272-275`), ownership (`:276`), data path/backup dir (`scheduler/backup.go:107-121`) | Live hot, or stop-first with `StopForBackup` (`backup.go:267-269`, `:291`) | n/a — no stored definition | Backup record + journaled pipeline | Request context; no `CancelBackup` RPC | Journal; failed run returns an error and can be retried | It is the manual form of a backup task. To schedule it, create a `backup` task; a one-shot staged batch would duplicate the runner. |
| `RestoreBackup` | **destructive** | No | `backups/update` (`mapping.go:288`) + owner check (`backup.go:142-152`, `:309-314`) | Server/storage reachable (`:315-346`); per-server lifecycle transition (`:347-351`); one restore per server (`:353-365`); inside the operation lock: no world binding (`:368-389`), no other active operation (`:390-403`); archive exists, checksum/decrypt/zip verify (`:430-475`); stop and confirm stopped (`:496-538`) | Restart if it was running (`:513-525`, `:600-606`); live world replacement otherwise | Backup id + `restoring` status + the one-restore map are the concurrency guard (`:353-365`); no revision | Operation journal (`:367`) + backup status update (`:406-412`); no activity event observed | No cancel RPC; request cancellation can abort before the swap, and the service holds the transition until it returns | A failed extract leaves the current world in place (atomic swap, `:589-597`); after a successful swap there is no automatic rollback to the pre-restore world — the operator restores the previous archive | Scheduling changes the meaning twice: "restore at 3am" can overwrite gameplay that happened after the edit, and the editor cannot see the world state that will be destroyed. Restore must stay explicit and immediate. |
| `DeleteBackup` | **destructive** | No | `backups/delete` (`mapping.go:287`); owner (`backup.go:222-224`) | Not locked (`:225-227`); not `restoring` (`:228-230`); remote delete first, row/archive only after success (`:231-245`) | Live | No revision; locked/restoring flags are the guards | None observed in the service (no player-style audit) | n/a | Retry is safe while the row remains; a missing object is treated as success (`:232-236`) | Final removal of the recovery artifact; a delayed delete can remove the backup an operator needed during an incident. |
| `SetBackupLocked` | edit | No | `backups/update` (`mapping.go:289`) | Backup exists (`backup.go:250-253`); lock flag write (`:257-259`) | Live | No revision; idempotent boolean | None observed | n/a | Re-read row (`:260-264`) | Reversible but meaningless to schedule; lock is an immediate retention decision. |
| `ListBackups` | read | No | `backups/read` (`mapping.go:286`) | Ownership scoping | n/a | n/a | n/a | n/a | n/a | Read-only; no effect to defer. |

### 3.3 (c) Player settings / PlayerService

Every mutation flows through `actionContext` (server + identity + source + display name,
`internal/rpc/services/player.go:1323-1358`), then `runAction`, which opens a
`PlayerAction` journal row (`BeginPlayerAction`, `:1360-1419`) and audits through `auditPlayer`
(`:1299-1320`). The journal gives a per-request idempotency key and an undo token where the action
supports undo; it does not give a durable desired state.

| Surface | Kind | Scheduler-eligible? | Current gate | Required preflight | Restart or live | Stale-editor / revision | Audit | Cancellation | Recovery | Exclusion reason |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `KickPlayer` | mod | No | `players/moderate` (`mapping.go:331-347`); MCP also requires `confirm=true` (`internal/mcp/integration_tools.go:59-60`, `:104-115`) | `actionContext` identity/source (`player.go:1323-1358`); online player resolution | Live (RCON/command) | No revision; the player identity is the target, the request id is the idempotency key | `auditPlayer` + `PlayerAction` row | None after dispatch; kick is instantaneous | Journal records the attempt; no retry/replay | Kick is a transient effect on a current session. A delayed kick hits a different session, or nobody, and has no undo. |
| `BanPlayer` | mod | No | `players/moderate`; MCP confirm | Identity preflight; duration/reason validation | Live + durable ban list | No revision on the ban decision; re-ban is a new decision | Audit + journal (+ undo token) | None after dispatch | Journal; failed command recorded, operator retries | A ban applied hours later punishes a different behavior window; the banning actor must be the person making the judgment now. |
| `PardonPlayer` | mod | No | `players/moderate`; MCP confirm | Identity preflight; ban exists | Live | No revision | Audit + journal | None | Journal | Pardon is a review decision tied to the ban context; deferring it extends an unjust ban and hides who approved it. |
| `SetOperator` | mod | No | `players/moderate:op` (`mapping.go:331-347`); MCP confirm | Identity preflight; level/`op` payload | Live + ops file | No revision; ops file is the current state | Audit + journal | None | Journal | Privilege grant is a security decision; it must be attributable to a human actor at the moment of grant, not replayed by a scheduler with no identity. |
| `SetWhitelistEntry` (add/remove) | mod | No | `players/access:write`; MCP confirm | Identity preflight; entry payload; server edition/capability (OSS-504 notes a Bedrock gap) | Live + allowlist file | No revision; add/remove are imperative | Audit + journal | None | Journal | The allowlist is durable, but the *decision* is "let this person in now"; a delayed add admits someone after the event it was meant for. If desired-state membership is wanted, model it explicitly, not as a batch diff. |
| `BulkPlayerAction` | mod | No | `players/bulk`; MCP confirm | `actionContext` per target; `BeginPlayerAction(..., "bulk_"+kind, ...)` (`player.go:1658-1696`) | Live | No revision; each target is a separate journal entry | Audit + journal per target | None | Journal | Same as single actions, multiplied: a delayed bulk action has no shared context and no all-or-nothing semantics. |
| `UndoPlayerAction` | mod | No | `players/moderate`; MCP confirm | `ClaimPlayerActionUndo` single-use claim (`player.go:1778-1800`) | Live | The undo token is the revision: single-use | Audit + journal | n/a | Claim prevents double-undo | An undo is meaningful only relative to the action just taken. A scheduled undo is a different policy (temporary ban), which should be expressed as such. |
| `RefreshPlayerSkin` | edit (external) | No | `players/skin:refresh` (`mapping.go:337-347`); MCP confirm | Player identity; skin service availability | Live, no server restart | No revision | Audit + journal | n/a | Re-fetch is idempotent | Touches the skin service, not server settings; scheduling adds cache-staleness with no benefit. |
| Reads: `LookupPlayer`, `ListPlayerSessions`, `ListPlayerAccess`, `ListPlayerHistory`, `ListPlayerCapabilities`, `GetPlayerSkin`, `GetPlayerDeepData` | read | No | `players/read`, `presence`, `access:read`, `history:read`, `inventory` (`mapping.go:331-347`) | Ownership/scoping only | n/a | n/a | Read audit only where implemented | n/a | n/a | Read-only; a deferred read has no effect to publish. |

Player-facing **server.properties** keys (max players, whitelist enforcement, etc.) are not in this
table: they travel through `UpdateServerConfig`, which is immediate except for the staged config
rows in 2.2 (`internal/rpc/services/config.go:128-206`).

---

## 4. Explicit exclusions

### 4.1 Immediate-only (scheduling changes semantics)

1. **Task definitions** — create, update, delete, toggle. The task is the schedule; deferring it
   nests schedules and there is no revision to detect a delayed editor (`task.go:284-579`).
2. **`TriggerTask` and `CancelExecution`** — "now" and "stop now" are the whole meaning
   (`scheduler.go:581-628`, `:907-936`). A delayed trigger is a task schedule; a delayed cancel is
   useless.
3. **Backup create / restore / delete / lock** — imperative archive and server-state operations.
   Restore is destructive and must be re-checked against the world as it exists at that moment
   (world-bind and active-operation refusals inside the operation lock, `backup.go:368-403`). A
   delayed delete can destroy the artifact needed for recovery.
4. **All PlayerService mutations** — kick, ban, pardon, op, whitelist, bulk, undo, skin refresh.
   They are RCON/moderation effects on a live session with no durable desired state; the journal is
   an execution log, not a reconcilable spec (`player.go:1360-1419`). Scheduling them also removes
   the human actor the audit row is meant to name.
5. **Server start/stop/restart via RPC** — immediate operational control; the schedulable form is a
   `ScheduledTask` of type `restart`/`start`/`stop`, which is already supported
   (`internal/db/models.go:721-729`).
6. **Restore/import/delete of worlds or content** — already excluded by the staging design: the
   binder publishes immediately and content batches stage additive/replacement files, not a
   destructive world restore (`docs/research/oss506-content-schedule-adapters.md:46-47`, `:83-97`).

### 4.2 Read-only (nothing to publish)

7. Task list/get/scheduler status, backup list, all player lookups/history/capabilities/deep data
   and staged-batch reads. A schedule for a read has no consumer and no side effect.
8. Backup policy *preview* (if added later) is also read-only; it must not create a batch revision.

### 4.3 Adjacent decisions to keep out of this ticket

- World bind and world-level changes stay immediate (2.2).
- Direct `UpdateServerRouting` stays immediate; only `StageServerRouting` uses a window
  (`internal/rpc/services/proxy.go:478`, `:725`).
- Direct content apply/discard stays immediate; only the staged rows and the batch publisher are
  windowed.
- `at_time` remains unavailable for runtime and routing; only server config supports it
  (`server.go:2762-2776`, `staged_routing.go:216-222`, `config.go:505-523`). Content does not take
  a window at the stage call; it inherits the batch window. Do not "fix" any of this as part of
  OSS-507.

---

## 5. Proposed adapter slices (ordered, one writer / one PR each)

The theme is **do not adapt these surfaces to the batch**. The slices harden the paths that
scheduling *does* touch and make the exclusions executable.

### S1 — Optimistic fence for task definitions

- **Seam:** `TaskService.UpdateTask`/`DeleteTask`/`ToggleTask`
  (`internal/rpc/services/task.go:407-579`) and the store's `UpdateScheduledTask`
  (`internal/db/store.go:1601`). Reuse the "moved" pattern already proven by
  `stagedConfigStillMatches` → `ErrStagedConfigMoved`
  (`internal/db/staged_config.go:61-79`, `:139`) rather than inventing a lock.
- **Change:** carry the row's `updated_at` (or a monotonic revision) in the update/delete/toggle
  request; return a typed conflict when it no longer matches. Recompute `next_run` only after the
  fence passes.
- **Why:** the matrix shows the only stale-editor hole in the task path is last-write-wins; a
  two-admin edit can silently move a job's next run. This is independent of the batch.
- **Not doing:** no `ServerUpdateBatch` kind, no staging table.
- **Tests:** concurrent update/update and update/delete; stale token returns conflict and leaves
  `next_run` unchanged; fresh token still recomputes.

### S2 — Validate backup policy at edit time

- **Seam:** `executeBackupTask` (`internal/scheduler/backup.go:78-91`), the path checks in
  `runBackupArchive` (`:420`, `:454`), and the per-type payload switch in
  `CreateTask`/`UpdateTask` (`internal/rpc/services/task.go:301-341`, `:416-524`).
- **Change:** extract one `parseBackupTaskConfig` that unmarshals (an empty config still means
  defaults), and add a check of semantic bounds (`retention_days >= 0`, `max_backups >= 0`,
  `min_backups >= 0`, `paths` entries relative and inside the data dir). Run both when a backup task
  is created, and when an update sets `config` on a backup task or changes a task's type to `backup`,
  so new invalid values are rejected. Any other update, and a toggle, leaves a stored config
  unchecked. Execution uses only the parser and its existing path checks, so stored rows behave as
  they do today: a negative value acts as 0 and the backup runs, while malformed JSON and invalid
  paths fail the run. The task editor sends `config` on every save, so saving a legacy row there
  means correcting its negative values first; the error should name the field.
- **Why:** today only JSON syntax and path relativity are checked; a negative retention value is
  silently treated as 0 rather than failing, and the error surfaces (if at all) hours
  later. This is the main reliability risk in "scheduled backup policies", and it is fixable
  without scheduling the policy.
- **Not doing:** no rejection of `min_backups > max_backups`. That policy is supported: a
  positive `max_backups` takes precedence over `min_backups` and 0 means unlimited
  (`proto/carbonpanel/v1/task.proto:157`). Both pruners apply it as a cap on unlocked backups
  (`internal/scheduler/backup.go:540-544`, `:666-670`). Also no rejection of stored negative values
  at execution: scheduled backups that run today would stop after an upgrade. They already act as 0,
  so no migration is needed either.
- **Tests:** malformed JSON and negative retention/min/max rejected on create/update; `min > max`
  accepted, with a positive `max_backups` still winning when pruning; a legacy row with negative
  values still produces a backup after the upgrade and prunes as if they were 0; that row
  can still be renamed without `config`, and toggled; changing a task's type to `backup` without
  `config` checks the stored one; stored malformed JSON and invalid paths still fail at execution; a
  valid policy archives and prunes as before.

### S3 — Make restore and the staged batch explicitly ordered

- **Seam:** `restoreBackup`'s operation lock (`internal/rpc/services/backup.go:367`) and the batch
  admission check (`internal/db/staged_content.go:480-491`). The store can already answer "is a
  batch open for this server" (`ListOpenUpdateBatches`, `:415`).
- **Change:** while holding the restore operation lock, refuse if the server has an open
  `ServerUpdateBatch`, returning the existing `ErrUpdateBatchConflict` shape with "publish or
  discard the staged batch before restoring". Extend `requireBatchAdmission` to also refuse while
  a `restore` operation is active, so a stager cannot add rows mid-restore.
- **Why:** restore replaces the world tree; a batch staged before the restore will publish into the
  restored world afterwards, and a batch staged during the restore silently claims the new world as
  its base. Neither direction is currently stated. Publication and restore already serialize on
  the operation journal; this closes the write-only gap.
- **Not doing:** no scheduled restore, no new batch kind, no change to what a batch may contain.
- **Tests:** restore with an open batch → conflicts without stopping the server; discard then
  restore → succeeds; stageContent during an active restore → `ErrUpdateBatchConflict`, no new row.
- **Owner decision:** whether the desired order is publish-then-restore or discard-then-restore.
  The guard makes the choice explicit; section 6 asks it.

### S4 — Executable boundary tests for non-settings fields

- **Seam:** `ValidateRuntimePatch` (`internal/db/staged_runtime.go:101-136`) and the staged-content
  kind/action allowlist (`internal/db/staged_content.go:44-60`), following the existing
  `internal/db/backup_policy_boundary_test.go:18-117`.
- **Change:** table tests that feed a task-definition key, a player-action payload and
  `retention_days` through `StageServerRuntimeUpdateExpectingRevision`, plus an unknown content
  kind through `AddStagedContent`; assert a typed invalid-field error, no batch revision, and no
  staged rows. Add one comment per refusal naming the exclusion reason from section 4.
- **Why:** makes "immediate-only" a regression-tested contract instead of a convention. Config
  staging is deliberately excluded from this slice: it accepts arbitrary `server.properties` keys,
  so "unknown key" is not an error there.
- **Tests:** the new table; existing boundary tests unchanged.

### S5 — UI eligibility truth

- **Seam:** `ScheduleChangesDialog.svelte:72-140` (already restricts runtime to `next_restart`) and
  the task/backup/player panels that currently offer no schedule control. Reuse the existing
  capability/read RPCs; no new endpoint.
- **Change:** one shared eligibility helper (surface → `{schedulable, reason}`) used to hide the
  schedule affordance and render the reason ("runs as a task", "immediate moderation", "destructive
  restore"). Keep `at_time` hidden where the backend refuses it.
- **Why:** users otherwise infer that any settings form can be scheduled; the backend refusals are
  correct but late.
- **Tests:** component tests for one eligible and one excluded surface; no snapshot of entire pages.

**Sequencing:** S1 → S2 → S3 → S4 → S5. S1–S3 are independent and can land in parallel if needed;
S5 depends on the wording settled by S4. Only S1 might need a request field (and therefore proto
work); if the owner answers Q2 with "keep last-write-wins", drop S1 and start at S2.

---

## 6. Open questions for the owner

1. **Does "backup policy scheduling" mean anything beyond the existing backup task cadence?** The
   runner already executes the policy on the task's schedule; a delayed *policy edit* would only change
   the next run. If the requirement is "policy v2 takes effect at the next window", that is a
   versioned policy (desired state), not a batch item — and it needs a decision on what happens to
   the in-flight run.
2. **Is last-write-wins acceptable for task/backup editors?** S1 fixes it, but it adds a proto field
   and a conflict UI. If two admins editing the same schedule is considered out of scope, say so and
   drop S1.
3. **What is the audit actor for scheduled work?** Execution rows have no user identity (OSS-504
   inventory). Should a scheduled run inherit the task creator, or a system principal? This affects
   task, backup and any future player desired-state audit.
4. **Are "player settings" only PlayerService, or also player-related `server.properties` keys?**
   The latter already follow the config surface (immediate except staged config rows). If the
   ticket means max-players/whitelist-enforcement, the work belongs to OSS-511's config slice, not
   to PlayerService.
5. **What is the intended order between a restore and an open staged batch?** S3 assumes the safe
   answer is "no coexistence" (publish or discard first). Alternatives are publish-then-restore or
   letting restore supersede the batch. Separately, should a one-click owner restore require a typed
   server name or approval token? There is no approval check today — only RBAC owner plus the
   preflight refusals.
6. **Do op/whitelist need a durable "declared membership" model** separate from immediate
   moderation? If yes, that is a reconciler with drift detection, not a scheduled RPC, and should be
   its own ticket.

---

## 7. Verification and limits

- Read-only inspection at `dfc1dcf8c227531ecbcfb9d9846e4fc7764e56ea`; no server, Docker, database
  or hosted CI was run.
- Focused tests executed for this note are listed in the hand-off receipt; they cover the backup
  policy boundary, scheduler claim/cancel/recovery and the task/backup service gates.
- Deliberately not claimed: exact behaviour of an interrupted restore's operator recovery, whether
  `CancelExecution` terminates an in-flight backup subprocess, and content mod-upload edge cases.
  Those need a follow-up read or a test, not an assumption.
