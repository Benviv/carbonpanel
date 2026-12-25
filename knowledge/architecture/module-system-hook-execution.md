---
type: Architecture
title: "Module system — Hook execution + Read next"
description: "EXEC hooks resolve the module's NodeID through the Docker Locator with the"
status: stable
owners: [oss-runtime]
code_refs: [internal/module, internal/packwiz, internal/indexers, internal/blueprint, internal/blueprint/resolve.go, internal/module/hooks.go, internal/module/reconcile.go, internal/docker/client.go, internal/reconciler, internal/rpc/services/server.go, web/carbon-panel/src/lib/features/modules/module-identity.ts, web/carbon-panel/src/routes/modules/ActiveModules.svelte, web/carbon-panel/src/lib/components/server-ui/ServerModules.svelte, web/carbon-panel/src/routes/servers/new/+page.svelte]
sources:
  - title: Parent concept
    resource: module-system.md
---
# Hook execution

EXEC hooks resolve the module's `NodeID` through the Docker Locator with the
operation context before executing on its recorded container. An unresolved or
unavailable assigned node returns an error without executing locally. A remote
pool client works even when no controller-local client is configured.

The command remains one exec argument; routing adds no shell or command splitting.
An absent container remains a no-op. Cancellation already present on entry stops
the hook before lookup, and the operation context reaches the Docker exec calls.
The event dispatcher retains its bounded hook slots and existing event-context
lifetime policy. Tests use two loopback fake daemons to prove remote execution,
local non-interference, command/exit behavior and cancellation.

A START hook that observes a live container does not start it again. A start
records the container ID in `PendingStartContainerID` before it starts the
container. It then owes three steps, in this order: the running status and start
time, the proxy route, and the init command. The ID is cleared:

- after the route was tried, if the module has no init command;
- otherwise after the init command, and the restart that may follow it, were
  tried once, whether or not they succeeded;
- when the panel stops the container.

While the ID is set, the next START hook that observes that container alive takes
the server's module lifecycle gate and replays all three steps, with the init
command's full delay; if the container exited meanwhile, it starts it again. The
hook does nothing if this panel is still due to run that start's init command.
With nothing pending it only corrects the recorded container ID and status.

An init command that cannot be tried when due, for example in a container that is
paused or still in its health check, stays pending. Stopping the container cancels
it, and a later start that succeeds takes it over. If a later start of the same
container fails after it set the ID, the earlier command runs but the ID stays.

A replay runs the command again if an earlier start's command already ran, the
panel exited after it began, or its result was not recorded. A command has to
tolerate that: every full start, such as auto-start, already runs it again.

Only `UpdateModuleStartState`, called under the gate, sets the ID; it writes no
setting. `UpdateModule` leaves the ID alone, as its callers may hold an older row.
`RecordModuleStopped` saves a stop whose caller has left. Reconciliation corrects
the status but does not finish the start. A failed route is logged, not retried. A
hook that finds the container down runs a full start, even if another just did.

# Read next

- [Node resolution](node-resolution.md)
- [Known failure modes](../failures/remote-node-fallback.md)
