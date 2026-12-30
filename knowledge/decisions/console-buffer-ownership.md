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

The console owns its viewed log buffer with two independent request sequences:
one for RPC log listings and one for live subscription generations. Every
producer captures the owner and a sequence before it starts and must prove both
are still current after it resolves. Navigation and container recreation rotate
the owner and re-register the WebSocket handlers, so a delayed full snapshot or
listing for a previous server cannot render or persist into a newer view. A
same-server round trip is also fenced: identity alone is insufficient because
the earlier and later requests may carry the same server ID.

Fail-closed authentication is part of the same boundary. A terminal
`signed-out` websocket state stops fallback log polling, hides the reconnect
spinner and manual reconnect affordance, and exposes a distinct signed-out
label rather than presenting a rejected token as a transport outage.

Docker follow retries on the owning node with the same buffer and subscribers.
The inclusive cursor counts complete records, including oversized ones.
The first interrupted timestamp can anchor replay with zero consumed records.
Without a usable timestamp the retry still asks for the latest 100 entries.
Placement lookup failures retry on the owning node. Availability is separate
from history. Stop cancels follow. A start during finite replay requests a fresh
inspection. Watchers wake when a stopped stream returns.

# Verification

A deferred-response Chromium fixture drives the real console component: a
stale A listing cannot paint B, a superseded same-server listing cannot
overwrite newer lines, a real `AUTH_FAIL` frame drops the production socket and
shows signed-out without retry, a failed non-idempotent command is dispatched
once, the log subscription is re-established and keeps delivering after
container recreation, and a full WebSocket snapshot fences a slower in-flight
listing. The fake-socket suite covers the websocket generation and terminal
auth transition without a browser.
