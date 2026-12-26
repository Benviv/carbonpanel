---
type: Failure Mode
title: "Timed/idle staged publication — missing batch phase record"
description: "Timed/idle ApplyBatch retains uncertain outcomes through RunJournaledOutcome, but lacks server_update_publications phase records, treats plain untyped errors as definite, and keeps a config-only crash window before publish."
status: stable
owners: [oss-runtime]
code_refs: [internal/staging/apply.go, internal/operation/journal.go, internal/scheduler/scheduler.go, internal/scheduler/staged_config.go]
sources:
  - title: Staged server updates
    resource: ../invariants/staged-updates.md
  - title: Publication phase record ADR
    resource: ../../docs/adr/0060-staged-publication-phase-record.md
verified: { by: agent:opencode, at: 2026-12-26 }
---
# Current behavior and gap

Timed and idle `ApplyBatch` runs through `operation.RunJournaledOutcome`
(`internal/staging/apply.go`). When the publisher returns an error matching
`IsUncertainPublish(pubErr)` (as `internal/scheduler/staged_config.go` produces
via `staging.UncertainPublishError(...)`), `ApplyBatch` returns `true, pubErr`
without running `undoApply`, and `internal/operation/journal.go` keeps the
active server lock with `UncertainOutcomeMarker`.

What remains unclosed is the batch-bound phase record itself:

- `ApplyBatch` does not write `server_update_publications` rows
  (`preparing`, `prepared`, `applying`, `dispatched`, `identity_unresolved`,
  `verified`, `cleaned`, `abandoned`), so it cannot resume or acknowledge a
  timed/idle attempt using the next-restart contract.
- A plain untyped publisher error still compensates through `undoApply` as a
  definite failure; only typed uncertain errors retain the batch and lock.
- A crash after a config-only timed batch is applied but before its publish is
  indistinguishable from a completed publish: on retry no staged row remains,
  so finalization can close the batch without repeating the container mutation.
  Content rows avoid this window because they stay staged until after publish.
- Startup operation-journal recovery compares the observed canonical container
  identity against the recorded replacement or baseline and retains the lock
  when identity is unobservable, changed, or absent; it does not populate or
  settle a `server_update_publications` phase record for timed/idle batches.

# Limit and next seam

Full phase-record compensation and resumption apply only to the next-restart
path (`docs/adr/0060-staged-publication-phase-record.md`). Extending that
contract to timed/idle `ApplyBatch` requires writing `prepared` once the
recovery snapshot is durable and before any live write starts, `applying`
before the first live write, `dispatched` with the exact applied row ids
immediately before the Docker call, and `verified` only after a positive
runtime observation.

A retry at `prepared` may discard or reuse the unused snapshot without
recopying files or reapplying modules; a retry at `applying` must restore the
recorded snapshot and restage restored rows; a retry at `dispatched` must
verify the recorded replacement identity instead of rolling back or closing
the batch (leaving unrecorded or unrelated identities sealed). Module mutations
require durable module intent first. Required tests before claiming parity:
crashes between each phase transition, an ambiguous error leaving the batch
retained with an uncertain outcome, a config-only crash after apply before
publish, a mixed content-plus-config resume, and startup recovery settling an
unknown operation against an observed container.
