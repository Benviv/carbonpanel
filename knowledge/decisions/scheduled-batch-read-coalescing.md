---
type: Decision
title: Scheduled batch read coalescing
description: Overlapping open-batch reads for the same current server share one GetUpdateBatch request, while a refresh after a mutation always starts a fresh authoritative read.
status: stable
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/stores/scheduled-batch.ts
sources:
  - title: Parent concept
    resource: server-configuration-batch-read-fencing.md
  - title: Staged updates
    resource: ../invariants/staged-updates.md
---

# Choice

Overlapping `loadScheduledBatch` calls for the same current server share one
registered request, so the mount-time consumers of the server overview issue one
`GetUpdateBatch` between them. The request is registered before its loading
state is published, so a synchronous store subscriber can join the same request
instead of starting another one. Reads for different servers never share.

A reset clears the view and invalidates the pending read for any server, so the
next load starts a fresh request. A server-id change also invalidates the
earlier read; rapid A-to-B-to-A invalidates both earlier reads, and their late
completions are ignored.

A failed read is removed from the registry before its error state is published,
so a normal retry starts a fresh request. `refreshScheduledBatch` never joins a
pending read: an explicit refresh after a mutation starts a fresh authoritative
read and fences any pre-mutation completion that arrives later.

# Consequences

The request count for an overlap window no longer grows with the number of
mount-time consumers. A post-mutation refresh remains authoritative because a
slower pre-mutation read cannot paint over it, and a server switch cannot paint
another server's batch. `scheduled-batch.test.ts` covers the same-server request
count, stale-read suppression, reset invalidation, the post-mutation refresh
with a pre-mutation read still pending, retry after failure, and the
synchronous-subscriber reentrancy case with synthetic RPC fixtures.
`scheduled-dashboard.dom.test.ts` mounts the server overview with synthetic data
and keeps the whole mount within three `GetUpdateBatch` reads for the current
server.
