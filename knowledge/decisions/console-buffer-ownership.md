---
type: Decision
title: Console log buffer ownership
description: A delayed log listing or WebSocket snapshot can only write the viewed buffer while it still owns the displayed server and the latest request.
status: stable
owners: [oss-runtime]
code_refs:
  - pkg/logger/log_streamer.go
  - pkg/logger/docker_log_records.go
  - internal/ws/hub.go
  - internal/ws/console_node_test.go
  - internal/docker/log_resolver.go
  - web/carbon-panel/src/lib/components/server-console.svelte
  - web/carbon-panel/src/lib/utils/request-sequence.ts
  - web/carbon-panel/src/lib/components/server-console.test.ts
  - web/carbon-panel/e2e/oss-245-diagnostics-reconnect.spec.ts
  - scripts/review/oss-245-diagnostics-reconnect-check.mjs
sources:
  - title: Console overhaul remote-node acceptance
    resource: https://carbonpanel.atlassian.net/browse/OSS-318
  - title: Frontend resilience
    resource: https://carbonpanel.atlassian.net/browse/OSS-185
  - title: Diagnostics and recovery
    resource: https://carbonpanel.atlassian.net/browse/OSS-245
---

# Choice

Separate RPC listing and live subscription sequences protect the viewed buffer.
Each producer checks its owner and sequence before writing. Navigation and
container recreation rotate the owner and re-register WebSocket handlers.
Even a same-server round trip invalidates older requests.

Fail-closed authentication is part of the same boundary. A terminal
`signed-out` websocket state stops fallback log polling, hides the reconnect
spinner and manual reconnect affordance, and exposes a distinct signed-out
label rather than presenting a rejected token as a transport outage.

Docker follows its owning node. A finite `Since` read keeps 100 records and
counts the prefix from the first highest timestamp, including later older ones.
The numeric tail can omit Docker's inclusive gate opener. A bootstrap timeout
or three failures without a cursor can switch to `Tail=100`. Degraded reconnects
match fingerprint overlap. A bounded tail can miss displaced records, and
identical repetitions can be indistinguishable. Incomplete records can anchor
replay. Empty history follows from the beginning. A matching predecessor window
or unique retained suffix can place one previously attested stopped partial. The
request may start earlier than its skip cursor. Availability is separate from
history. Stop cancels follow. A start during replay requests a fresh inspection.
Watchers wake when a stopped stream returns.

# Verification

A deferred-response Chromium fixture drives the real console component: a
stale A listing cannot paint B, a superseded same-server listing cannot
overwrite newer lines, a real `AUTH_FAIL` frame drops the production socket and
shows signed-out without retry, a failed non-idempotent command is dispatched
once, the log subscription is re-established and keeps delivering after
container recreation, and a full WebSocket snapshot fences a slower in-flight
listing. The fake-socket suite covers the websocket generation and terminal
auth transition without a browser.
