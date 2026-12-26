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
- A plain untyped publisher error compensates through `undoApply` as definite;
  the batch and lock stay retained only for typed uncertain errors or an
  uncertain compensation outcome (`compensationOutcome`, `RunJournaledOutcome`).
- A crash after a config-only timed batch is applied but before publish leaves
  the journal op active; startup recovery runs before the next sweep,
  compensating config and leaving the batch retryable if it observes the
  baseline, or keeping the lock if recovery fails. Content rows avoid this
  window because they stay staged until after publish.
- Startup operation-journal recovery compares the observed canonical identity
  against the recorded replacement or baseline and retains the lock when
  unobservable, changed, or absent; it does not settle a
  `server_update_publications` phase record for timed/idle batches.

# Limit and next seam

Full phase-record compensation and resumption apply only to next-restart
(`docs/adr/0060-staged-publication-phase-record.md`). Extending that contract
to timed/idle `ApplyBatch` requires writing `prepared` once the snapshot is
durable (before live writes), `applying` before the first live write,
`dispatched` with exact applied row ids before Docker, and `verified` only
after positive runtime observation.

Retrying at `prepared` discards or reuses the unused snapshot without recopying
files or reapplying modules; at `applying` it restores the snapshot and
restages rows; at `dispatched` it verifies the recorded replacement identity
rather than rolling back or closing (leaving unrecorded/unrelated identities
sealed). Module mutations need durable module intent first. Required tests:
crashes between phases, ambiguous error leaving an uncertain outcome,
config-only crash after apply before publish, mixed content+config resume, and
startup recovery settling an unknown op against an observed container.
