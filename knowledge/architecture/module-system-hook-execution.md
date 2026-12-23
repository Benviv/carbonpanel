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

If the panel exits before then, or the container start or the running write
fails, the next START hook that observes that container alive takes the server's
module lifecycle gate and replays all three steps, with the init command's full
delay. If the start is still pending once the hook holds the gate and the
container has exited meanwhile, the hook starts it again. With nothing pending it
only corrects the recorded container ID and status.

A hook does not repeat an init command that this panel is still due to run. A
later start that succeeds takes the command over, and a stop cancels it. A replay
runs the command a second time only if the panel exited after the command began,
or could not record that it had been tried. Every full start of a module,
including auto-start on each server start, already runs its init command again,
so a command has to tolerate that. An init command that cannot be tried when it
is due stays pending for the next START hook: the container is not `running`, for
example paused or with its health check still starting, or its row, its node or
the lifecycle gate is unavailable.

Only `UpdateModuleStartState`, called under the gate, sets the ID; `UpdateModule`
leaves it alone because its callers may hold an older row. Reconciliation
corrects the status but does not finish the start. A route that cannot be added
is logged, not retried. A hook that arrives before the container is up waits for
the gate and runs a full start, which repeats the setup if another start finished
meanwhile.

# Read next

- [Node resolution](node-resolution.md)
- [Known failure modes](../failures/remote-node-fallback.md)
