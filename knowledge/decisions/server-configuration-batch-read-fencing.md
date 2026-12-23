---
type: Decision
title: Server configuration batch-read fencing
description: The Configuration screen applies only the newest staging-window read for the displayed panel and clears a previous panel's applied window on a switch.
status: stable
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/stores/scheduled-batch.ts
  - web/carbon-panel/src/lib/components/server-configuration.svelte
  - web/carbon-panel/src/lib/components/server-ui/ScheduledChanges.svelte
  - web/carbon-panel/src/lib/components/ScheduleChangesDialog.svelte
  - web/carbon-panel/src/lib/components/carbon/CarbonFloatingActionBar.svelte
  - web/carbon-panel/src/routes/servers
sources:
  - title: Frontend resilience
    resource: https://carbonpanel.atlassian.net/browse/OSS-185
  - title: Staged updates
    resource: ../invariants/staged-updates.md
---

# Choice

`scheduled-batch.ts` is the one read of the open update batch. Each read
captures the requested server and a generation. It applies its response only
while it is both the newest read and still the displayed server; a response that
fails either check is ignored. The newest accepted read sets the batch, window,
revision, and items, so a closed batch cannot leave earlier state behind.

A server-id change resets the view to an empty batch for the new id before its
read settles. The bar offers scheduling only after a successful read reports no
open batch; a failed read renders a visible retry. Staging, immediate save,
window edit, item or batch delete, and adding unsaved edits refresh that state.
Window edits and removals carry the reviewed revision, including zero for a
legacy batch. Adds carry that revision and join only the reviewed window; a
stale revision or differently windowed add is refused and refreshed instead of
retargeting a concurrent stage. Multi-section runs continue on the identity
their own mutations acknowledged; see [Multi-section schedule stage identity](multi-section-schedule-stage-identity.md)
and [Scheduled batch read coalescing](scheduled-batch-read-coalescing.md).

The dashboard card's Review dialog returns focus to its trigger; if that trigger
is disconnected or unfocusable (the last removal hides the card, or a read error
swaps in the error branch), the visible telemetry heading takes focus. A removal
in flight blocks Escape, the backdrop and the close button. The floating bar
keeps its persistent anchor, and a refused append returns focus to its Add
action. That action stays mounted and focusable with `aria-disabled`/`aria-busy`
through its own request and the follow-up batch read; its guard rejects a second
activation, success lands on the anchor, and an unrelated save stays natively
disabled.

# Consequences

A just-saved or just-scheduled batch survives a slower pre-save read. A read for
one server cannot paint another server's state, and a closed read removes the
stale window instead of offering it again. The fence covers server changes,
retries, and concurrent edits without changing what is staged or published. First-edit, add-to-batch, edit-window, delete,
pending-state, and theme behavior is covered by
`scheduling-flow.dom.test.ts` against fake RPC; `scheduling-ui.contract.test.ts`
only pins component source and CSS wrapping, so narrow-view layout and overflow
still belong to the manual browser review harness; this is component-level
coverage, not live acceptance.
