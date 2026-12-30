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

Migration takes the server transition before refreshing the source binding
and observing Docker. If the node or configured memory changed during
admission, retry the migration. Unavailable or unrecognized source state
refuses the copy before the journal claims the world. The source daemon
checks the server ownership labels and deterministic name, including when
the recorded ID still exists but is stopped. The retained-name lookup also
checks legacy containers without an installation label. An unrecorded
container refuses the transfer unless Docker confirms it is an exited or
dead retained container. A running container with an unhealthy health check
still needs to stop before the copy. Resume or stop a paused source before
migrating so its in-memory world can be saved.

Migration rechecks runtime state. A running source stops and disconnects
players. The world is copied and verified before the target starts. A stopped
server moves its world and ownership without creating a target container.
A target daemon identity mismatch refuses migration even with force enabled.

Migration request keys bind the destination and effective force setting as
well as the journal's source identity. A changed request or an older key
without comparable inputs conflicts. Destination directory creation occurs
only after journal admission.

Migration updates runtime ownership and port leases in one transaction and
preserves changes to other settings. Rollback uses a bounded recovery context
after a caller cancels. It quiesces the target before transferring ownership
back, and retains its container until the row no longer names it. If the
source was deleted after cutover, the committed target remains. A target
quiesced during that race restarts only if its ownership is confirmed.
A confirmed rollback restores the original start timestamp and restarts the
source after target cleanup. An unconfirmed stop, cleanup, ownership
restoration or restart keeps the journal locked for operator reconciliation.

# Parts

- [Server lifecycle policy — Policy](server-lifecycle-policy.md) — Start admission uses the smaller of the daemon memory and positive operator cap,
- [Server lifecycle policy — Policy (part 2)](server-lifecycle-policy-2.md) — scheduled staged publication retain the AutoCurseForge name-derived slug
