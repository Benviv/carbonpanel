---
type: Architecture
title: Server lifecycle policy
description: Starts share node admission behind an in-process node gate, and config recreation records canonical container recovery identities.
status: stable
owners: [oss-runtime]
code_refs: [internal/serverruntime, internal/rpc/services/server.go, internal/rpc/services/config.go, internal/scheduler/scheduler.go, internal/scheduler/staged_config.go, cmd/carbon-panel/main.go]
sources:
  - title: Shared server admission
    resource: ../../docs/adr/0011-server-runtime-admission.md
  - title: In-process start admission gate
    resource: ../../docs/adr/0014-in-process-admission.md
---

# Migration source state

Migration takes the server transition before reading its source binding and
observing Docker. Unavailable or unrecognized source state refuses the copy
before the migration journal claims the world. A confirmed missing source
container has no writer or source container to remove. A running container
with an unhealthy health check still needs to stop before the copy.

Migration rechecks runtime state. A running source stops and disconnects
players. The world is copied and verified before the target starts. A stopped
server moves its world and ownership without creating a target container.

Migration writes the server's runtime ownership and port leases in one
transaction. Rollback uses a bounded recovery context after a caller cancels.
It restarts the source after confirming target cleanup and restoring any
ownership write, including the original start timestamp. An unconfirmed stop,
cleanup, ownership restoration or restart keeps the migration journal locked
for an operator to reconcile the world location.

# Parts

- [Server lifecycle policy — Policy](server-lifecycle-policy.md) — Start admission uses the smaller of the daemon memory and positive operator cap,
- [Server lifecycle policy — Policy (part 2)](server-lifecycle-policy-2.md) — scheduled staged publication retain the AutoCurseForge name-derived slug
