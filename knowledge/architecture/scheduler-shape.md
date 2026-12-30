---
type: Architecture
title: "Scheduler — Shape + Rules"
description: "The scheduler owns cron expressions and lifecycle actions such as start, stop,"
status: stable
owners: [oss-runtime]
code_refs: [internal/scheduler, internal/command, internal/events, internal/ws]
sources:
  - title: Parent concept
    resource: scheduler.md
---
# Shape

The scheduler owns cron expressions and lifecycle actions such as start, stop,
restart and backup. Long-running work is a task; task state and logs are
streamed through the WebSocket hub.

# Rules

- A scheduled action that destroys or replaces data must be explicitly
  configured and separately named. It is never implied by a cleanup rule.
- A failed task is recorded and visible; it must not be silently retried into a
  success state.
- On startup, recover or fail tasks that were interrupted by a restart. Do not
  leave them "running" forever.
- A task is not claimed when the running-execution check fails. The due run
  stays due, and a manual trigger returns that error. An unknown check is
  treated as running.
- A bare cron expression uses the task timezone; an explicit `TZ=` or `CRON_TZ=` prefix wins. An unknown task-level zone refuses scheduling with the zone name and a tzdata hint; an unknown zone in an explicit `TZ=` or `CRON_TZ=` prefix is also refused, but the cron parser reports it. A missed slot is not replayed: one due check runs the task once.
- Only invalid schedule definitions disable tasks. Transient next-run persistence failures leave tasks enabled and due; invalid-schedule disable requires the exact observed state.
- When a chain stops at a step, that execution names the step and says the
  remaining steps were not run.
- A console command runs once. A configured retry is not repeated, because
  the command may already have been delivered.
- A scheduled backup holds the server lifecycle transition until the archive
  finishes. Restore and wake wait, and a backup refuses to start while that
  transition is already held.
- A scheduled backup writes a journal row before it pauses world saves or
  creates the archive. Each run uses an empty request id, so the row belongs
  to that run. A crash leaves the row active until startup recovery observes
  the server. Recovery says the archive was not finalized and that the backup
  can be run again. When that container is still running, save-on is sent
  before the lock is released, and a failed save-on keeps the lock. A stopped
  container is not started. The backup does not start when that server already
  has an active journal row.
- A task execution left in the running state across a panel restart is marked
  failed. The recorded reason says to run the task again after the server is idle.
- While a backup restore replaces a server's data, a command, script, modpack or pre-generation attempt is refused. If the server was running, that includes its stop and restart. It counts as a failed attempt: a configured retry may still succeed, and a command is not retried.
- Boot auto-start and a scheduled start, stop, or restart refuse while a
  delete, restore, or migration journal row still owns that server.
- A scheduled stop and a live modpack file sync take that same transition.
  The sync releases it before a restart claims it again.
- A modpack task that stages into the batch reports "up to date" only for a
  commit its Git clone records as delivered by that task. A commit whose
  staging was refused or interrupted stays due without a new push. The commit of a
  clone without the mark (a Git setting that every new clone gets) or any trace of records counts as delivered by the tasks that exist at its first use. A commit whose copy into the live folder was refused or failed is recorded there for its task, whose next run copies it. A task goes by the commit of that one clone, not by its branch or folder, which leaves three stated limits (`docs/carbon-panel/src/content/docs/troubleshooting.md`): two tasks on branches or tags at different commits each deliver at every run, and the clone keeps fetching from the repository it was made from, not from the other task's address; of two copying tasks on one branch with different subfolders, the one that runs second after a commit copies nothing; a changed subfolder takes effect with the next commit. Runs of a server's modpack tasks take turns on that clone: a run waits before it looks for the clone, keeps its turn until its files are staged or copied, or to its end when it finds nothing new, which includes a restart that an earlier run of the task put off, and fails without fetching if its time ends first. A snapshot rollback after a failed restart still replaces the data folder, clone included, outside any turn. A rollback that fails is logged, and the run's error names it after the failure that led to it. A modpack task that copies outside its maintenance window records when the copy ended, in `scheduled_tasks.restart_owed_since`; an edit of the task leaves that as it is. A later run of the task that finds nothing new inside the window makes that restart when the server runs and has not started since, which it checks again once the restart holds the server. It leaves the server as it is when the server has an enabled restart task (other than one that runs once and did so before the copy), when a run of another modpack task has copied and not ended, and when something else holds the server. The restart that a run makes after its own copy also goes by the server's row as it is once the restart holds the server, and so do the boot check and a rollback after it. It leaves the server alone, and checks no boot, when that row is stopped and the row the run read when it began was not, or when that row has no container and the earlier one had. A server whose row was already stopped when the run began is still started. If the row cannot be read then, the restart goes by the row from the beginning of the run and logs that.
- Validate cron expressions before persisting them.
- Scheduled start and restart verify live host memory and node limits before
  starting, stopping or recreating a container (unknown capacity refuses). A scheduled restart that started the container and cannot save the server's status tries the save once more without its caller's context. If that fails too, it logs the error and still counts as made, with the unsaved status in its output: a retry or a rollback would stop the server again. A restart that recreates the container for a staged configuration still returns that error.
- Opt-in `mod_update` policies install `ModUpdatePlanner` before event/metrics/run-loop startup, claim due slots atomically with their execution row, fence stale edits, and emit system-attributed `activity.EventModUpdate` rows (empty `ActorID`/`ActorName`). See `decisions/mod-update-scheduling.md`.
