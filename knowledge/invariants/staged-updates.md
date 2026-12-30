---
type: Invariant
title: Staged server updates
description: Staging a config, mod, datapack, file, modpack, or module edit records the open batch and does not restart the server or write the live tree.
status: stable
owners: [oss-runtime]
code_refs: [internal/db/staged_config.go, internal/db/staged_content.go, internal/db/staged_runtime.go, internal/rpc/services/stage_content.go, internal/rpc/services/update_batch.go, internal/rpc/services/server.go, internal/staging, internal/staging/publish.go, internal/staging/recovery.go, internal/staging/discard.go, internal/operation, internal/docker/cleanup.go, internal/scheduler/scheduler.go, internal/scheduler/staged_config.go, web/carbon-panel/src/lib/stores/scheduled-batch.ts, web/carbon-panel/src/lib/components/ScheduleChangesDialog.svelte, web/carbon-panel/src/lib/components/server-ui/ScheduledChanges.svelte, web/carbon-panel/src/lib/components/carbon/CarbonFloatingActionBar.svelte, web/carbon-panel/src/routes/servers]
sources:
  - title: Staged update research
    resource: ../../docs/research/staged-update-application.md
verified: { by: agent:opencode, at: 2026-12-04 }
review_after: 2027-01-28
---
# Parts

- [Staged server updates — Rule](staged-updates-rule.md) — A server has one open update batch. Staging adds to that batch. It must not

# Discard outcome

Discard holds the per-server operation lease and replaces its batch rows before
it deletes any staged byte: content and config rows become discarded and the
batch closes in one transaction, then the staged directories are removed. A
crash can therefore leave only unreferenced bytes, never a publishable staged
delete row. The `discard-update-batch` journal records the batch or item target;
generic container observation keeps its lock and startup reconciliation
finishes that target before releasing the lease. An unconsumed applied engine row refuses discard until a successful recreate; name-only applied rows stay discardable.

# Publisher outcome

A due batch commits each live config change and its `staged_config.apply` event in one transaction. Compensation and interrupted-publication recovery likewise commit the restored config, retryable status and `staged_config.revert` together. An audit insertion failure leaves the previous config and staged status intact. Each event links the config, batch and server. An authenticated execution supplies the actor. Background sweeps and startup recovery leave it empty.
A due batch publisher returns a typed definite or uncertain outcome. A rejected publish or a proven
pre-acceptance failure compensates files, config, module rows and the undo snapshot exactly as
before, keeps rows staged and leaves the batch open. Once any module container in the batch has been
recreated, a later definite failure is treated as uncertain: the batch-wide undo would restore an
earlier row under a runtime that already runs it, so the batch is retained. An uncertain outcome
(for example a Docker timeout after the replacement may already have been accepted) keeps the open
batch, undo snapshot and active journal lock, records the uncertainty marker, and runs no
compensation or second publish. Recovery observes the canonical container identity before either
path: the durably recorded replacement completes the batch without another container mutation, the
original journal baseline compensates the retained snapshot and leaves the batch retryable, and an
unobservable, changed or absent identity (including a replacement that was never recorded) keeps the
lock for review. A module row whose staged change needs no container recreate is safe to restore
with the other compensated state; only a staged module recreate can have replaced a runtime whose
identity is not recorded on the server row, so that case still retains the batch for review. A retry
restores a field still at the staged value, skips one already at its recorded base, and refuses any
other value. Unresolved startup recovery or failed sweep compensation arms bounded recovery
(three attempts, thirty seconds apart, before the sweep). Recovery retries never publish or release
an unverified lock. An answer counts only from the daemon the publication was sent to, and only
while the server's node binding holds: that is checked before anything is written and in the release
itself. An existing lease does not reset the budget. Startup container reconciliation leaves the
recorded identity of a server with an active staged publication unadopted so recovery compares first.

A due sweep that meets a batch retained by its own active server-operation lock
treats it as an intentional hold: no apply error, no republish and no second
compensation. Recovery still owns the decision. A next-restart commit from start,
restart or the scheduler takes that same claim too.

A typed publish error whose outcome is not the definite one is reported as uncertain, so an
unrecognised outcome never compensates under a possible replacement; a plain untyped publisher
error keeps the legacy definite behavior.
