---
type: Decision
title: Staged discard journal target and row-first ordering
description: A staged discard records its batch or item target and replaces rows before deleting bytes; startup finishes that target and sweeps a discarded row's recorded stage_path after discard reconciliation, holding no server lock.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/operation/discard.go
  - internal/staging/discard.go
  - internal/staging/sweep_discarded.go
  - internal/db/staged_content.go
  - internal/rpc/services/update_batch.go
  - cmd/carbon-panel/operations.go
sources:
  - title: Staged server updates
    resource: ../invariants/staged-updates.md
  - title: Operation journal
    resource: ../architecture/operation-journal.md
---

# Decision

- A staged discard replaces the batch rows in one transaction (content and
  config discarded, batch closed) before it deletes any staged byte. Bytes first
  let a crash leave a staged DELETE row that a later apply ran on live data.
- The discard runs under the per-server operation journal as
  `discard-update-batch`. The target is recorded in the journal row's payload
  hash as `batch:<id>` or `item:<id>` instead of adding a column: the journal
  already persists one payload identity per row, and recovery only needs the
  target to repeat an idempotent discard.
- Generic container recovery keeps this kind's lock. Startup reconciliation
  reviews the batch, not the container, and advances the row only after the rows
  are discarded and leftover staged bytes are removed. What it could not read or
  reach is tried again every 15 seconds while the panel runs. The rows change in
  one transaction that first holds the operation's own row, so work staged after
  a forced release is kept.
- A journal row written before the target existed is reconciled only when the
  server has no staged content or config left; recovery never guesses that a
  still-staged row was meant to vanish. The operation stays locked and goes to
  review while any staged work remains.
- A recorded batch target is checked against the operation's server before any
  row or byte is discarded, so a corrupt payload cannot touch another server's
  batch. An item target can be content, config, runtime or routing, and its
  batch closes only when no item of any kind is left, as in the request itself.
- `-operations resolve` refuses an active `discard-update-batch` operation
  unless `-force` is given. Resolve only clears the lock, so releasing a discard
  without `-force` could leave staged rows or bytes that startup reconciliation
  never finishes. The refusal names the operation and server and directs the
  operator to restart the panel so startup reconciliation runs, or to pass
  `-force` to release without reconciling.
- A discarded content row with a `stage_path` is the durable marker for a byte
  removal that failed. Startup sweeps such rows of all servers, bounded per run, and
  removes only `.carbon-panel/staged/<row>` through the row server's accessor. A
  missing directory is success; a failure is logged and left for the next
  startup. After a removal the row clears `stage_path` and stays discarded.

# Read next

- [Staged server updates](../invariants/staged-updates.md)
- [Operation journal](../architecture/operation-journal.md)
