---
type: Decision
title: Resolve an unpersisted replacement identity through an explicit marker
description: A created replacement whose identity write fails is retried, then recorded as identity_unresolved; a retry may adopt that dispatch's canonical container and verify it, never the baseline or an unrelated discovery.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/db/staged_publication.go
  - internal/staging/apply.go
  - internal/staging/restart_outcome.go
sources:
  - title: Staged server updates
    resource: ../invariants/staged-updates.md
  - title: Publication phase record ADR
    resource: ../../docs/adr/0060-staged-publication-phase-record.md
---

# Choice

The replacement identity returned at creation is written with a bounded context
detached from caller cancellation and a short idempotent retry: repeating the
same identity cannot duplicate a mutation. Permanent refusals
(`ErrPublicationTransition` and `ErrPublicationStaleAttempt`) mean the record
already holds different evidence or belongs to another attempt; they stop
retrying and do not overwrite the record with `identity_unresolved`. If a
transient write error persists, the record moves from `dispatched` to
`identity_unresolved` instead of staying dispatched with an empty expected
identity.

A retry at `identity_unresolved` may adopt the canonical container the dispatch
created as the expected identity, then verify it exactly like a recorded
dispatch. Adoption requires the durable marker, a non-empty observed container
and a container different from the recorded baseline. It never turns ordinary
container discovery or the baseline into publication evidence, and an in-place
dispatch with no replacement remains sealed.

If even the marker cannot be written, the returned error names the batch and
requires operator inspection. The runtime may already contain the batch, so
nothing is compensated or acknowledged while the identity is unknown.

# Consequences

- A transient identity write failure no longer leaves an unrecoverable
  dispatched record that refuses every retry.
- A durable marker is required before an unpersisted identity can be adopted;
  adoption requires the `identity_unresolved` phase marker, a non-empty
  canonical container identity, and a container different from the recorded
  baseline (it does not separately prove that the container came from this
  dispatch rather than another container labelled for the same server).
- Generic compensation (`AbandonUpdatePublication`) cannot erase a dispatch.
  Only `AbandonPreflightDispatch` may release a `dispatched` or
  `identity_unresolved` attempt, and only when every attempt proved no
  container mutation began and `COALESCE(expected_container_id, '') = ''`.
