---
type: Decision
title: WebSocket connection lifetime
description: Socket callbacks and timers belong to one connection generation, subscriptions retain their requested tail on reconnect, and AUTH_FAIL ends in a signed-out state rather than a retry loop.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/ws/hub.go
  - internal/ws/console_node_test.go
  - pkg/logger/log_resync_test.go
  - scripts/manual-review/e2e/websocket-browser/socket.test.ts
  - web/carbon-panel/src/lib/stores/websocket.svelte.ts
  - web/carbon-panel/src/lib/stores/websocket.test.ts
  - scripts/manual-review/e2e/websocket-reconnect-check.mjs
  - web/carbon-panel/src/lib/components/server-console.svelte
  - web/carbon-panel/e2e/oss-245-diagnostics-reconnect.spec.ts
  - scripts/review/oss-245-diagnostics-reconnect-check.mjs
sources:
  - title: Frontend change workflow
    resource: ../workflows/frontend-change.md
---

# Choice

The public singleton uses a factory with injectable socket, clock and token
access. Every callback and timer checks its connection generation. Replacement
or explicit disconnect invalidates the old generation before closing it. Pending
reconnect timers cannot reopen a disconnected client. Each active subscription
retains its requested tail when the current connection authenticates again.
An `AUTH_FAIL` frame is a terminal credential rejection: the client drops the
socket and its generation, clears timers/subscriptions/pending log batches and
enters `signed-out` while clearing the local session like an RPC 401. It never
schedules a reconnect, and views must not render a reconnect spinner in that
state.
AuthStore refreshes the browser session cookie before each browser socket opens.
An unauthenticated app opening on another port leaves the shared host cookie intact.

A live console recovers from a full subscriber or socket queue using an
authoritative snapshot on the same connection. The snapshot is bounded by the
current owner's retained entries and the subscription's requested tail. The
retained append and queued delivery share a lock boundary with the snapshot
cut, so the subscriber resumes with only entries published after that cut.
The server retries against the current owner after queued socket traffic drains.
At most one automatic recovery snapshot waits in the queue while another is being written.
The browser discards only the affected server's pending pre-snapshot log batch.
When the container changes, a new owner's snapshot supersedes old queued
entries. An explicit repeat subscription replaces the prior forwarder before
sending its newly requested tail and acknowledgement.
If the initial snapshot or acknowledgement cannot enter the outgoing queue,
the socket closes so an authenticated reconnect can request its retained tail.
Only displayed console text normalizes malformed UTF-8, so the same entry is
readable both live and in a protobuf snapshot without changing Docker replay.

# Consequences

The client preserves its existing backoff, log batching and subscriber API.
Fake sockets cover late events and timer races. Chromium journeys cover an
actual loopback disconnect/reconnect with a non-default tail and the seeded
console fixture proves transport drops reconnect, re-auth, resubscribe and
continue live delivery without signing out.
