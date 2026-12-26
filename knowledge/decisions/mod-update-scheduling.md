---
type: Decision
title: Mod update scheduling and activity attribution
description: Due mod_update policies claim their execution atomically, fence policy definitions, and emit system-attributed activity rows.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/scheduler/scheduler.go
  - internal/db/store.go
  - internal/db/models.go
  - internal/rpc/services/task.go
  - internal/rpc/services/mod_update_policy.go
  - cmd/carbon-panel/main.go
sources:
  - title: Parent concept
    resource: mod-update-apply.md
  - title: ADR 0053
    resource: ../../docs/adr/0053-reviewed-mod-update-application.md
---

# Choice

Scheduled mod updates are opt-in `mod_update` `ScheduledTask` rows executed
through `ModUpdatePlanner` (`ModService.StageAvailableUpdates`).
`cmd/carbon-panel/main.go` constructs the RPC server (installing the planner),
registers scheduler stop, and calls `taskScheduler.Start()` before calling
`eventBus.Subscribe(taskScheduler.HandleServerEvent)` and
`metricsCollector.Start()` (deferring `metricsCollector.Stop()` after scheduler
stop so LIFO shutdown stops metrics first).

Every execution that skips on `skip_when_running` or calls
`StageAvailableUpdates` emits `activity.EventModUpdate` with empty `ActorID` and
`ActorName` (system actor, matching `EventModuleHostExtensionProvisionDenied`),
`SubjectTyp: "server"`, `SubjectID`/`ServerID` set to the server ID, and JSON
properties `operation: "scheduled_stage_updates"`, `task_id`, `execution_id`,
`batch_id` (when staged), and `staged`/`skipped`/`refused` counts.

# Consequences

- Dispatch fences deadline, schedule, status and policy revision.
  `UpdateModUpdatePolicy` fences the full observed policy definition (including
  `config` and non-config fields like `retry_delay`) while excluding
  scheduler-owned `NextRun`/`LastRun`/status.
- Due one-shot, cron and interval claims insert their execution row in the same
  transaction as the slot claim; insert failure leaves the slot due, startup
  recovery closes interrupted claims, and one-shot claims persist `disabled`.
- `TZ=`/`CRON_TZ=` owns its cron location; task timezone applies only without
  that prefix. Expressions with no future occurrence fail creation and follow
  the guarded disable path when already persisted.
- Retries share the execution's `max_updates_per_run` budget;
  `ErrUpdateBatchConflict` is not retried.
- `skip_when_running` is rechecked under the staging journal on a fresh server
  row. Same-name `mods/` and `mods_disabled/` copies deduplicate by normalized
  target path and carry `enabled` on selections.
- Scheduled runs never impersonate an operator who previously edited the policy.
