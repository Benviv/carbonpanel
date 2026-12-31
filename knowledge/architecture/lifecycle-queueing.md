---
type: Architecture
title: Lifecycle queueing and version gate
description: Rapid start/stop queueing, the interactive stop window, transition-end convergence and the version-change compatibility gate.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/rpc/services/server.go
  - internal/docker/stop.go
  - internal/docker/transition.go
  - internal/reconciler
  - internal/rpc/services/server_version_compat.go
  - internal/minecraft/modcompat.go
sources:
  - title: Server lifecycle policy
    resource: server-lifecycle-policy.md
  - title: ADR 0055
    resource: ../../docs/adr/0055-version-change-compatibility-gate.md
---

# Queueing instead of failing

- An explicit start during an in-flight stop waits bounded by the stop window
  plus margin, then proceeds; timeout is a typed Aborted error naming the stop.
- User-initiated stops use a shorter interactive stop window than internal
  paths, keeping the per-server transition lock short.
- A failed start on a dying container waits bounded for disappearance before
  recreating; it never runs a second full stop window inside the lock.
- `docker.SetTransitionEndNotifier(reconciler.NotifyTransitionEnded)` makes
  status converge on transition release. Only `Release` notifies; converged or
  deliberate no-op passes use `ReleaseQuiet`. A transient failure releases
  normally on the first episode failure and quietly afterwards; the sweep covers
  persistent faults.
- A retained lifecycle journal prevents missing-container self-heal even after
  the transition releases. An unreadable journal also defers repair while
  preserving the current status and container ID. The sweep retries after the
  journal clears.

# Version-change gate

Before mutation, a version change scans installed content for target
compatibility (fabric/quilt depends, plugin api-version, datapack pack format).
If the loader also changes, the scan uses the destination loader without
mutating the stored server. Incompatible files refuse the change with a per-file
list. Unknown/unparseable content fails open for a readable location, except
uninspectable storage (`nodestorage.ErrUnavailable`: no adapter, no
controller-visible root, or transport-only storage), which fails closed. Unknown
mod loaders also fail closed: `ScanContentCompatibility` probes conventional
`mods` and `plugins` roots and reports jars there as incompatible because
compatibility cannot be verified. ADR 0055.

Fabric bare versions are exact; Quilt bare versions are caret ranges unless an
explicit Quilt `=` pin makes them exact. Quilt dependency entries decode
independently; if no alternative matches, any unknown alternative keeps the
result unknown, while a known matching alternative still succeeds.

# Read next

- [Server lifecycle policy](server-lifecycle-policy.md)
- [ADR 0055](../../docs/adr/0055-version-change-compatibility-gate.md)
