---
type: Architecture
title: "Module system — Convergence"
description: "Module containers are reconciled by the same level-triggered engine as server"
status: stable
owners: [oss-runtime]
code_refs: [internal/module, internal/packwiz, internal/indexers, internal/blueprint, internal/blueprint/resolve.go, internal/module/hooks.go, internal/module/reconcile.go, internal/docker/client.go, internal/reconciler, internal/rpc/services/server.go, web/carbon-panel/src/lib/features/modules/module-identity.ts, web/carbon-panel/src/routes/modules/ActiveModules.svelte, web/carbon-panel/src/lib/components/server-ui/ServerModules.svelte, web/carbon-panel/src/routes/servers/new/+page.svelte]
sources:
  - title: Parent concept
    resource: module-system.md
---
# Convergence

Module containers are reconciled by the same level-triggered engine as server
containers. A module event schedules a module pass, and the periodic sweep also
covers every module that has a container. The pass adopts a container id or
status the daemon disagrees with, records a container that disappeared as
stopped, and recreates a missing container only when both the module and its
parent server are meant to be running. A sidecar is never resurrected under a
stopped server. While the parent is still coming up (for example after a
self-heal recreate that records `starting`), a running module with no
container waits and keeps its row; marking it gone would prevent recreate
once the parent is running. An unreachable node leaves the record untouched
because a daemon that did not answer is not evidence the container is gone, and an uncertain module or parent-server database read likewise leaves the record untouched.

While a declared dependency is not running, the pass neither reports the module
in sync nor recreates it; it returns a waiting outcome and leaves the row
unchanged. Before recreate it re-checks each published host port on
`Module.Ports` using the same store and daemon reservation checks as module
create, and waits instead of recreating when another consumer holds the port.

The decision itself is a pure function in `internal/module/reconcile.go`; the
reconciler only schedules it, so templates, hooks and dependency ordering stay
with the module manager. When a pass adopts, recreates, or records a stopped
module, the reconciler also schedules any module that declared a dependency on
it, so a waiting sidecar can converge without waiting only on the periodic
sweep. The same propagation runs for the parent server: when a server pass
adopts or recreates its container, or transitions to running or stopped, every
module on that server is scheduled. The sweep still revisits every running
module row even when its container id is empty.

An external replace or reconnect is adopted from the live labeled container
(never a retained `carbon-panel-replaced-*` name, never an exited sibling).
Identity, status and recorded host ports stay on that one sidecar. A missing
container under a running parent is restored without `RemoveContainer`,
because that call always sets `RemoveVolumes`. A failed start hook retries
against the observed container and does not create a second one. A parent
row that is already gone must not leave a sidecar running: if the container
is absent the row is marked stopped, and if an orphan container still exists
it is stopped and the row is marked stopped without removing volumes. The
sidecar is never resurrected. The Modules tab renders container id and status from that reconciled
`listModules` record (`moduleIdentityFromRecord`), not from a stale inspect
helper.

Privileged host-extension templates (Docker socket, `privileged: true`) are
operator features. Builtin templates do not ship them, `CreateModuleContainer`
clears `HostConfig.Privileged`, and bind sources stay inside the server data
path and backup dir so a socket mount is not auto-broadened.

