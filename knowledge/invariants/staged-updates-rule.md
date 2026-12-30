---
type: Invariant
title: "Staged server updates — Rule"
description: "A server has one open update batch. Staging adds to that batch. It must not"
status: stable
owners: [oss-runtime]
code_refs: [internal/db/staged_config.go, internal/db/staged_content.go, internal/db/staged_runtime.go, internal/rpc/services/stage_content.go, internal/rpc/services/mod.go, internal/rpc/services/datapack.go, internal/rpc/services/update_batch.go, internal/rpc/services/server.go, internal/staging, internal/scheduler/scheduler.go, web/carbon-panel/src/lib/stores/scheduled-batch.ts, web/carbon-panel/src/lib/components/ScheduleChangesDialog.svelte, web/carbon-panel/src/lib/components/carbon/CarbonFloatingActionBar.svelte, web/carbon-panel/src/lib/components/server-ui/ScheduledChanges.svelte, web/carbon-panel/src/routes/servers]
verified: { by: agent:opencode, at: 2026-12-04 }
sources:
  - title: Parent concept
    resource: staged-updates.md
---
# Rule

A server has one open update batch. Staging adds to that batch. It must not call
Docker, change server status, write the live `ServerConfig` row, or write the mods/datapacks/world.

File bytes for a staged install or replace go through node storage under
`.carbon-panel/staged/<id>/` inside the server data root. A delete removes
nothing; discard deletes those staged bytes. A remote node whose storage is
unreachable refuses the stage and gets no controller-local copy. Client-only mod
jars and archives that are not datapacks are rejected before any staged byte is kept.

Binary staging and publication use bounded streams. Uploaded mod, plugin and
datapack bytes stream from the completed session into the staged writer; an
over-limit, failed or canceled stage removes the partial, temp and session. Before any live file
mutation, old contents and a versioned SHA-256 manifest are committed under
`.carbon-panel/undo/<batch-id>/` on the owning node. The manifest may take 1,024 bytes for each of the 500,000 files of a batch; over 8 MiB it is streamed. Rollback verifies those
copies before promoting them; a failed rollback or interruption retains recovery,
blocks a fresh apply and never lets publication overwrite its own manifest. Only a
successful rollback or finalized publication cleans that directory; staging and
direct commit also refuse targets inside it, including case and separator
aliases. See [storage recovery](../../docs/storage-streaming.md).

Publishing a due batch is journaled and first takes the server's exclusive data-path publication claim.
A next-restart commit from start, restart or scheduled restart/deep-sleep holds that claim for its whole
commit, so an export or direct write already owning the path refuses it and the batch stays staged. Both read
the version and loader to publish under the claim, because a packwiz bake can put others back until then. A
caller failure after the commit has the undo re-acquire that claim; a refusal reports the writer, rewrites
no live byte and stays recoverable for retry. Module mutations stay admitted because publication may
recreate a module. Future timestamps and unfinished idle stretches stay staged over an incidental restart;
idle needs the freeze/deep-sleep provider, stores its start time on the batch and a joining player clears it.
Deep sleep commits onto the stopped server without a JVM start; running is saved and restarted once, frozen
stops and starts for real. A failed publish restores previous files and config, leaves the batch open with
rows staged; retries reconcile rolled-back configs. A live config field that moved after staging stops the
publish before any write. The background publish and scheduled restart decide each staged module recreate on
the content they commit, before writing live files, config or module rows; the decision reads, it does not
write. A host-extension module without a matching persisted approval is refused, audited and left staged
with its batch open; StartServer and RestartServer instead require the caller's named-profile grant, not a
persisted marker. File and module-row rollback run detached; config revert and staged-row bookkeeping use the
request context.

A modpack task can join that batch. The fetched tree is copied into staging and the live pack stays
as it is until the window, which commits the pack with any staged config, mods, and datapacks. A
module config or container-spec change can join the same batch; its live row stays until the
window, which recreates the module container when the spec changed and does not start a
deep-sleeping server. A legacy cron row stays alone; it refuses shared content, config, or timed windows and other changes until applied or discarded.

The server view reads that open batch through one shared store. A compact Scheduled update card at the top of the server view, outside the collapsible runtime grid, names the window and count; it is hidden when no batch exists and leaves no empty placeholder. Resource telemetry keeps its second-row runtime-grid position beside Engine specs. Its Review schedule dialog adds no values and only removes rows or the whole batch; it also
edits the window except for legacy cron, waits for a settled read, and restores focus to the Review trigger or, when that trigger is gone or unfocusable, the always-visible runtime disclosure trigger.
